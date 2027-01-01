// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	nexusv1 "github.com/Work-Fort/Proto/gen/go/workfort/nexus/v1"
	scopev1 "github.com/Work-Fort/Proto/gen/go/workfort/scope/v1"
	"github.com/Work-Fort/Proto/wire"
	"google.golang.org/protobuf/proto"

	"github.com/Work-Fort/Adjutant/acp/internal/device"
)

// requireScopeBrowser makes a missing scope-browser of the bundled release a
// failure instead of a skipped test. CI sets the variable. It is read here because
// TestMain clears the ADJUTANT_* variables.
var requireScopeBrowser = os.Getenv("ADJUTANT_REQUIRE_PACKAGED_SCOPE_BROWSER") != ""

// packagedScopeBrowser returns the scope-browser on PATH. It must be the release
// that the image bundles, not a build from source or an older one.
func packagedScopeBrowser(t *testing.T) string {
	t.Helper()
	unusable := t.Skipf
	if requireScopeBrowser {
		unusable = t.Fatalf
	}
	dockerfile, err := os.ReadFile(filepath.Join("..", "..", "Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	pin := regexp.MustCompile(`(?m)^ARG SCOPE_BROWSER_VERSION=(\S+)$`).FindSubmatch(dockerfile)
	if pin == nil {
		t.Fatal("the Dockerfile does not pin scope-browser")
	}
	bin, err := exec.LookPath("scope-browser")
	if err != nil {
		unusable("the packaged scope-browser is not installed: %v", err)
	}
	if bin, err = filepath.Abs(bin); err != nil {
		t.Fatal(err)
	}
	want := "scope-browser v" + string(pin[1])
	out, err := exec.Command(bin, "--version").Output()
	if got := strings.TrimSpace(string(out)); err != nil || got != want {
		unusable("%s is %q (%v), want the bundled release %q", bin, got, err, want)
	}
	return bin
}

// fakeBrowser is Scope's end of a lent browser tab (workfort.scope.v1).
type fakeBrowser struct {
	addr, page string
	conns      atomic.Int32
}

func startFakeBrowser(t *testing.T, page string) *fakeBrowser {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	b := &fakeBrowser{addr: ln.Addr().String(), page: page}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			generation := uint64(b.conns.Add(1))
			go func() {
				defer conn.Close()
				_ = conn.SetDeadline(time.Now().Add(30 * time.Second))
				b.serve(conn, generation)
			}()
		}
	}()
	return b
}

func (b *fakeBrowser) serve(conn net.Conn, generation uint64) {
	const origin = "https://shop.example"
	caps := &scopev1.BrowserCapabilities{Capabilities: []scopev1.BrowserCapability{scopev1.BrowserCapability_BROWSER_CAPABILITY_SNAPSHOT}}
	if writeFrame(conn, &scopev1.BrowserBridgeHello{
		ProtocolVersion: 1, SessionGeneration: generation, Capabilities: caps,
		MaxFrameBytes: 1 << 20, MaxScreenshotChunkBytes: 1 << 19, TargetOrigin: origin,
	}) != nil {
		return
	}
	for {
		var req scopev1.BrowserBridgeRequest
		if readFrame(conn, &req) != nil {
			return
		}
		res := &scopev1.BrowserBridgeResponse{RequestId: req.GetRequestId(), SessionGeneration: generation}
		switch req.GetAction().(type) {
		case *scopev1.BrowserBridgeRequest_GetCapabilities:
			res.Result = &scopev1.BrowserBridgeResponse_Capabilities{Capabilities: caps}
		case *scopev1.BrowserBridgeRequest_Snapshot:
			res.Result = &scopev1.BrowserBridgeResponse_Snapshot{Snapshot: &scopev1.BrowserSnapshot{
				TargetOrigin: origin, Title: b.page,
				Nodes: []*scopev1.BrowserSnapshotNode{{ElementRef: "e1", Role: "heading", Name: b.page}},
			}}
		default:
			res.Result = &scopev1.BrowserBridgeResponse_Error{Error: &scopev1.BrowserBridgeError{
				Code: scopev1.BrowserErrorCode_BROWSER_ERROR_CODE_CAPABILITY_DENIED, NotExecuted: true,
			}}
		}
		if writeFrame(conn, res) != nil {
			return
		}
	}
}

// A frame is the length of the message (4 bytes, big-endian) and the message.
func writeFrame(w io.Writer, m proto.Message) error {
	data, err := proto.Marshal(m)
	if err != nil {
		return err
	}
	_, err = w.Write(append(binary.BigEndian.AppendUint32(nil, uint32(len(data))), data...))
	return err
}

func readFrame(r io.Reader, m proto.Message) error {
	var size [4]byte
	if _, err := io.ReadFull(r, size[:]); err != nil {
		return err
	}
	n := binary.BigEndian.Uint32(size[:])
	if n == 0 || n > 256<<10 {
		return fmt.Errorf("a frame of %d bytes", n)
	}
	data := make([]byte, n)
	if _, err := io.ReadFull(r, data); err != nil {
		return err
	}
	return proto.Unmarshal(data, m)
}

// browserTool is one program that the runner starts for the agent and that lives
// through the whole test, as an agent or a server does. It inherits its
// environment once. For each file <n>.args it runs scope-browser with one argument
// per line.
const browserTool = `#!/usr/bin/env bash
dir=$1 bin=$2
env | grep '^NEXUS_' > "$dir/env"
echo $$ >> "$dir/starts"
n=1
until [ -e "$dir/end" ]; do
  if [ ! -e "$dir/$n.args" ]; then sleep 0.02; continue; fi
  mapfile -t args < "$dir/$n.args"
  "$bin" "${args[@]}" > "$dir/$n.out" 2> "$dir/$n.err"
  echo $? > "$dir/$n.tmp"
  mv "$dir/$n.tmp" "$dir/$n.code"
  n=$((n + 1))
done
`

// browserLab is a VM whose browsers Nexus lends and takes back.
type browserLab struct {
	dir, file string // of browserTool; the snapshot
	command   string // starts browserTool
	stale     *fakeBrowser
	a, b, c   *fakeBrowser
	revision  uint64
	runs      int
}

// newBrowserLab prepares the environment of a runner that follows a custom
// snapshot without any browser, and that inherited the address of a browser from
// its own start.
func newBrowserLab(t *testing.T) *browserLab {
	t.Helper()
	bin := packagedScopeBrowser(t)
	dir := t.TempDir()
	l := &browserLab{
		dir: dir, file: filepath.Join(dir, "endpoints.json"),
		stale: startFakeBrowser(t, "Stale page"),
		a:     startFakeBrowser(t, "Page A"), b: startFakeBrowser(t, "Page B"), c: startFakeBrowser(t, "Page C"),
	}
	script := filepath.Join(dir, "tool")
	if err := os.WriteFile(script, []byte(browserTool), 0o755); err != nil {
		t.Fatal(err)
	}
	l.command = fmt.Sprintf("'%s' '%s' '%s'", script, dir, bin)
	if err := l.lend(); err != nil {
		t.Fatal(err)
	}
	// The runner changes these; t.Setenv puts them back afterwards.
	for _, k := range []string{device.AddrEnv, device.SerialEnv, device.SerialAddrEnv, device.ToolSnapshotFileEnv} {
		t.Setenv(k, "")
		_ = os.Unsetenv(k)
	}
	t.Setenv(device.BrowserAddrEnv, l.stale.addr)
	t.Setenv(device.SnapshotFileEnv, l.file)

	start := startDevices
	t.Cleanup(func() { startDevices = start })
	home := t.TempDir()
	startDevices = func(ctx context.Context, o device.Options) deviceController {
		o.ServerPort, o.ADBHome = -1, home // not the adb of the host
		return device.StartController(ctx, o)
	}
	return l
}

func lease(b *fakeBrowser) string { return "lease-" + b.addr }

// lend replaces the snapshot the way Nexus does: temporary file and rename.
func (l *browserLab) lend(browsers ...*fakeBrowser) error {
	l.revision++
	snap := &nexusv1.RemoteDeviceEndpointSnapshot{Revision: l.revision}
	for _, b := range browsers {
		snap.Endpoints = append(snap.Endpoints, &nexusv1.RemoteDeviceEndpoint{LeaseId: lease(b), Kind: "browser", Endpoint: b.addr, UntilRevoked: true})
	}
	data, err := wire.Marshal(snap)
	if err != nil {
		return err
	}
	if err := os.WriteFile(l.file+".tmp", data, 0o644); err != nil {
		return err
	}
	return os.Rename(l.file+".tmp", l.file)
}

type browserResult struct {
	OK       bool `json:"ok"`
	Browsers []struct {
		LeaseID  string `json:"lease_id"`
		Endpoint string `json:"endpoint"`
	} `json:"browsers"`
}

// run has the running tool call scope-browser and checks its exit code.
func (l *browserLab) run(code string, args ...string) (res browserResult, out string, err error) {
	l.runs++
	file := func(ext string) string { return filepath.Join(l.dir, fmt.Sprintf("%d.%s", l.runs, ext)) }
	if err := os.WriteFile(file("tmp"), []byte(strings.Join(args, "\n")+"\n"), 0o600); err != nil {
		return res, "", err
	}
	if err := os.Rename(file("tmp"), file("args")); err != nil {
		return res, "", err
	}
	var got []byte
	for end := time.Now().Add(20 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if got, err = os.ReadFile(file("code")); err == nil {
			break
		}
		if time.Now().After(end) {
			return res, "", fmt.Errorf("scope-browser %q did not end", args)
		}
	}
	stdout, _ := os.ReadFile(file("out"))
	stderr, _ := os.ReadFile(file("err"))
	if strings.TrimSpace(string(got)) != code {
		return res, "", fmt.Errorf("scope-browser %q exited with %s, want %s: %s%s", args, strings.TrimSpace(string(got)), code, stdout, stderr)
	}
	if err := json.Unmarshal(stdout, &res); err != nil {
		return res, "", fmt.Errorf("scope-browser %q printed %q: %w", args, stdout, err)
	}
	return res, string(stdout), nil
}

// reads checks that scope-browser reads the page of b.
func (l *browserLab) reads(b *fakeBrowser, args ...string) error {
	before := b.conns.Load()
	res, out, err := l.run("0", append(args, "snapshot")...)
	if err != nil {
		return err
	}
	if !res.OK || !strings.Contains(out, b.page) {
		return fmt.Errorf("the snapshot is %s, want %q", out, b.page)
	}
	if b.conns.Load() == before {
		return fmt.Errorf("%q was read without a connection to it", b.page)
	}
	return nil
}

// conns are the connections so far to the stale browser, A, B and C.
func (l *browserLab) conns() [4]int32 {
	return [4]int32{l.stale.conns.Load(), l.a.conns.Load(), l.b.conns.Load(), l.c.conns.Load()}
}

// lifecycle lends and revokes browsers under the one running tool.
func (l *browserLab) lifecycle() error {
	// Nothing is lent.
	if _, _, err := l.run("3", "snapshot"); err != nil {
		return fmt.Errorf("empty: %w", err)
	}
	if got := l.conns(); got != [4]int32{} {
		return fmt.Errorf("empty: connections %v, want none", got)
	}

	// Lent after the tool started.
	if err := l.lend(l.a); err != nil {
		return err
	}
	if err := l.reads(l.a); err != nil {
		return fmt.Errorf("lend: %w", err)
	}

	// Taken back.
	before := l.conns()
	if err := l.lend(); err != nil {
		return err
	}
	if _, _, err := l.run("3", "snapshot"); err != nil {
		return fmt.Errorf("revoke: %w", err)
	}
	if got := l.conns(); got != before {
		return fmt.Errorf("revoke: connections %v, want %v", got, before)
	}

	// Lent again, on another port.
	if err := l.lend(l.b); err != nil {
		return err
	}
	if err := l.reads(l.b); err != nil {
		return fmt.Errorf("new port: %w", err)
	}
	if got := l.a.conns.Load(); got != before[1] {
		return fmt.Errorf("new port: %d new connections to the old one", got-before[1])
	}

	// Two at once: scope-browser connects to neither until one is named.
	before = l.conns()
	if err := l.lend(l.b, l.c); err != nil {
		return err
	}
	res, out, err := l.run("2", "snapshot")
	if err != nil {
		return fmt.Errorf("two tabs: %w", err)
	}
	var listed []string
	for _, b := range res.Browsers {
		listed = append(listed, b.LeaseID+" "+b.Endpoint)
	}
	want := []string{lease(l.b) + " " + l.b.addr, lease(l.c) + " " + l.c.addr}
	slices.Sort(listed)
	slices.Sort(want)
	if !slices.Equal(listed, want) {
		return fmt.Errorf("two tabs: listed %q, want %q: %s", listed, want, out)
	}
	if got := l.conns(); got != before {
		return fmt.Errorf("two tabs: connections %v, want %v", got, before)
	}
	if err := l.reads(l.c, "--endpoint", l.c.addr); err != nil {
		return fmt.Errorf("two tabs, one named: %w", err)
	}
	if got := l.conns(); got[0] != 0 || got[1] != before[1] || got[2] != before[2] {
		return fmt.Errorf("two tabs, one named: connections %v, before %v", got, before)
	}
	return l.checkTool()
}

// checkTool checks that one process ran everything, and what it inherited.
func (l *browserLab) checkTool() error {
	starts, err := os.ReadFile(filepath.Join(l.dir, "starts"))
	if err != nil {
		return err
	}
	if n := strings.Count(string(starts), "\n"); n != 1 {
		return fmt.Errorf("the tool was started %d times, want 1", n)
	}
	env, err := os.ReadFile(filepath.Join(l.dir, "env"))
	if err != nil {
		return err
	}
	lines := strings.Split(string(env), "\n")
	if slices.ContainsFunc(lines, func(s string) bool { return strings.HasPrefix(s, device.BrowserAddrEnv+"=") }) {
		return fmt.Errorf("the tool inherited %s", device.BrowserAddrEnv)
	}
	if want := device.ToolSnapshotFileEnv + "=" + l.file; !slices.Contains(lines, want) {
		return fmt.Errorf("the tool did not inherit %s", want)
	}
	if v, ok := os.LookupEnv(device.BrowserAddrEnv); ok {
		return fmt.Errorf("the runner has %s=%s for later tools", device.BrowserAddrEnv, v)
	}
	return nil
}

// end stops the tool.
func (l *browserLab) end() error { return os.WriteFile(filepath.Join(l.dir, "end"), nil, 0o600) }

// useAsAgent makes the tool a child of the ACP agent bin, started with it.
func (l *browserLab) useAsAgent(t *testing.T, bin string) {
	t.Helper()
	agent := filepath.Join(l.dir, "agent")
	body := "#!/usr/bin/env bash\n" + l.command + " </dev/null >/dev/null 2>&1 &\nexec " + shellQuote(bin) + " \"$@\"\n"
	if err := os.WriteFile(agent, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ADJUTANT_ACP_BIN", agent)
}

// The scope-browser that the image bundles follows the lent browsers from one
// long-lived child of the real runner, which never restarts it.
func TestBrowserClientFromPackagedRuntime(t *testing.T) {
	t.Run("persistent agent", func(t *testing.T) {
		l := newBrowserLab(t)
		h := newDaemon(t, map[string]string{"ADJUTANT_ACP_MODE": "claude", "ANTHROPIC_API_KEY": "test"})
		l.useAsAgent(t, filepath.Join(h.root, "fake-acp"))
		h.start()
		h.deliver("1.msg", "use the browser") // starts the agent, if it is not up yet
		h.waitPrompts(1)
		if err := l.lifecycle(); err != nil {
			t.Error(err)
		}
		if err := l.end(); err != nil {
			t.Error(err)
		}
		h.sigterm(5 * time.Second)
	})
	t.Run("Flow worker", func(t *testing.T) {
		l := newBrowserLab(t)
		w := newWorkerHarness(t, "waitfile", map[string]string{
			"FAKE_WAIT_FILE":             filepath.Join(l.dir, "end"),
			"ADJUTANT_IDLE_TURN_TIMEOUT": "90s",
			"ADJUTANT_WORKER_TIMEOUT":    "2m",
		})
		l.useAsAgent(t, filepath.Join(w.root, "fake-acp"))
		exit := make(chan int, 1)
		go func() { exit <- runWithArgs(t, "--work-item", "wi_e2e") }()
		if err := l.lifecycle(); err != nil {
			t.Error(err)
		}
		if err := l.end(); err != nil { // the turn hands the item in and ends
			t.Error(err)
		}
		if code := <-exit; code != 0 {
			t.Errorf("the worker exited with %d, want 0", code)
		}
	})
}
