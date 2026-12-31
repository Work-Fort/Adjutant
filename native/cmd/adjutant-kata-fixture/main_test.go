// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Work-Fort/Adjutant/native/internal/config"
	"github.com/Work-Fort/Adjutant/native/internal/llm"
	"github.com/Work-Fort/Adjutant/native/internal/loop"
	"github.com/Work-Fort/Adjutant/native/internal/network"
)

// TestMain lets the test binary stand in for adjutant-native. The launcher
// gives its child a clean environment, so the name it is started under
// (a symlink) selects the behaviour.
func TestMain(m *testing.M) {
	if name, ok := strings.CutPrefix(filepath.Base(os.Args[0]), "fake-native-"); ok {
		os.Exit(fakeNative(name))
	}
	os.Exit(m.Run())
}

// fakeNative checks its real environment with the real guard and config
// loader, records it in the workspace and then behaves as name says.
func fakeNative(name string) int {
	if len(os.Args) != 3 || os.Args[1] != "--prompt-file" {
		return 90
	}
	if !config.UsesVsock(os.Environ()) || config.CheckVsockRun(os.Environ(), true) != nil {
		return 91
	}
	cfg, err := config.Load()
	if err != nil {
		return 92
	}
	prompt, err := os.ReadFile(os.Args[2])
	if err != nil {
		return 93
	}
	seen, _ := json.Marshal(childRun{Env: os.Environ(), Prompt: string(prompt), BaseURL: cfg.OpenAIBaseURL,
		Model: cfg.OpenAIModel, Harness: cfg.Harness, Cap: cfg.MaxOutputTokens, MaxTurns: cfg.MaxTurns, Retries: cfg.LLMMaxRetries})
	if os.WriteFile("child.json", seen, 0o600) != nil { // the working directory is the workspace
		return 94
	}
	switch name {
	case "ok":
		fmt.Println(expectedReply)
	case "wrong":
		fmt.Println("Sure! " + expectedReply)
	case "empty":
	case "flood":
		fmt.Println(expectedReply + strings.Repeat(" ", 2*maxReplyBytes))
	case "fail":
		fmt.Println(expectedReply)
		return 1
	case "hang":
		time.Sleep(time.Minute)
	}
	return 0
}

type childRun struct {
	Env               []string
	Prompt            string
	BaseURL           string
	Model             string
	Harness           string
	Cap               int
	MaxTurns, Retries int
}

const testPort = 5000

func handoff(extra ...string) []string {
	return append([]string{envHostCID + "=2", envPort + "=5000"}, extra...)
}

// newTestFixture is a fixture in temporary directories whose adjutant-native
// is fakeNative(native). Any vsock request fails the test.
func newTestFixture(t *testing.T, native string) fixture {
	t.Helper()
	dir := t.TempDir()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	f := fixture{
		nativeBin: filepath.Join(dir, "fake-native-"+native), promptFile: filepath.Join(dir, "prompt.txt"),
		outDir: filepath.Join(dir, "out"), workspace: filepath.Join(dir, "ws"), home: dir, tmpDir: dir,
		client: func(uint32) *http.Client {
			t.Error("the launcher opened its own vsock client")
			return http.DefaultClient
		},
	}
	for _, err := range []error{
		os.Symlink(self, f.nativeBin), os.WriteFile(f.promptFile, []byte(bakedPrompt), 0o444),
		os.Mkdir(f.outDir, 0o700), os.Mkdir(f.workspace, 0o700),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	return f
}

// serve sends the fixture's vsock requests to handler.
func (f *fixture) serve(t *testing.T, handler http.HandlerFunc) {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	f.client = func(port uint32) *http.Client {
		return network.VsockClientDialer(port, 0, func(ctx context.Context, cid, port uint32) (net.Conn, error) {
			if cid != 2 || port != testPort {
				t.Errorf("dialled %d:%d", cid, port)
			}
			return (&net.Dialer{}).DialContext(ctx, "tcp", srv.Listener.Addr().String())
		})
	}
}

func (f fixture) args(mode string, more ...string) []string {
	return append([]string{"--mode", mode, "--model", "org/model-1", "--max-output-tokens", "256",
		"--harness", "openai-loop", "--out", f.outDir + "/marker.json"}, more...)
}

// exec runs the fixture and returns its exit code and stderr.
func (f fixture) exec(args, environ []string) (int, string) {
	var stderr bytes.Buffer
	code := f.main(context.Background(), args, environ, &stderr)
	return code, stderr.String()
}

func wantEmptyOut(t *testing.T, f fixture) {
	t.Helper()
	entries, err := os.ReadDir(f.outDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Errorf("the output directory holds %v", entries)
	}
}

func readMarker(t *testing.T, f fixture) string {
	t.Helper()
	entries, _ := os.ReadDir(f.outDir)
	if len(entries) != 1 {
		t.Fatalf("the output directory holds %v, want only the marker", entries)
	}
	data, err := os.ReadFile(f.outDir + "/marker.json")
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestAllowWritesMarker(t *testing.T) {
	const want = `{"schema":"adjutant-kata-fixture/v1","mode":"allow","result":"pass","harness":"openai-loop","model":"org/model-1","max_output_tokens":256,"vsock_host_cid":2,"vsock_port":5000,"response":"validated"}` + "\n"
	for range 2 { // the same bytes on every run
		f := newTestFixture(t, "ok")
		args := f.args(modeAllow)[2:] // allow is the default mode
		if code, stderr := f.exec(args, handoff()); code != exitOK {
			t.Fatalf("exit %d: %s", code, stderr)
		}
		if got := readMarker(t, f); got != want {
			t.Fatalf("marker\n%swant\n%s", got, want)
		}
	}
}

// TestChildEnvironment starts a real child from an environment full of
// secrets, proxies and NEXUS_* and checks the exact environment it got.
func TestChildEnvironment(t *testing.T) {
	for _, harness := range []string{config.HarnessOpenAILoop, config.HarnessResponsesLoop} {
		t.Run(harness, func(t *testing.T) {
			f := newTestFixture(t, "ok")
			hostile := []string{"NEXUS_GATE_TOKEN=leak", "NEXUS_DEVICE_ADB=leak", "OPENAI_API_KEY=leak", "ADJUTANT_NATIVE_API_KEY=leak",
				"HTTPS_PROXY=http://leak", "https_proxy=http://leak", "HIVE_URL=https://leak", "GITHUB_TOKEN=leak", "LD_PRELOAD=leak",
				"ADJUTANT_OPENAI_BASE_URL=https://leak/v1", "ADJUTANT_EXTRA_BODY={}", "PATH=/leak", "HOME=/leak"}
			for _, kv := range hostile { // also in the process itself, which exec could inherit
				k, v, _ := strings.Cut(kv, "=")
				t.Setenv(k, v)
			}
			if code, stderr := f.exec(f.args(modeAllow, "--harness", harness), handoff(hostile...)); code != exitOK {
				t.Fatalf("exit %d: %s", code, stderr)
			}
			data, err := os.ReadFile(filepath.Join(f.workspace, "child.json"))
			if err != nil {
				t.Fatal(err)
			}
			var got childRun
			if err := json.Unmarshal(data, &got); err != nil {
				t.Fatal(err)
			}
			want := []string{
				"PATH=/usr/local/bin:/usr/bin:/bin", "HOME=" + f.home, "TMPDIR=" + f.tmpDir, "ADJUTANT_WORKSPACE=" + f.workspace,
				"ADJUTANT_NATIVE_BASE_URL=vsock://2:5000/v1", "ADJUTANT_NATIVE_MODEL=org/model-1",
				"ADJUTANT_MAX_OUTPUT_TOKENS=256", "ADJUTANT_REASONING_BUDGET_TOKENS=0", "ADJUTANT_HARNESS=" + harness,
				"ADJUTANT_MAX_TURNS=1", "ADJUTANT_LLM_MAX_RETRIES=0",
			}
			// os/exec adds PWD for cmd.Dir.
			env := slices.DeleteFunc(got.Env, func(kv string) bool { return kv == "PWD="+f.workspace })
			if !slices.Equal(env, want) {
				t.Errorf("child environment\n%q\nwant\n%q", env, want)
			}
			if strings.Contains(string(data), "leak") || strings.Contains(string(data), "NEXUS_") {
				t.Errorf("the child saw the launcher's environment: %s", data)
			}
			// What adjutant-native's own config loader makes of it.
			if got.BaseURL != "vsock://2:5000/v1" || got.Model != "org/model-1" || got.Harness != harness ||
				got.Cap != 256 || got.MaxTurns != 1 || got.Retries != 0 {
				t.Errorf("effective config %+v", got)
			}
			if got.Prompt != bakedPrompt {
				t.Errorf("prompt %q", got.Prompt)
			}
		})
	}
}

// TestKataFixtureNativeEnvOmitsReasoningBudget checks that the environment of
// adjutant-native turns the reasoning budget off, passes the vsock guard, and
// makes a request with no token field above the grant's cap.
func TestKataFixtureNativeEnvOmitsReasoningBudget(t *testing.T) {
	for harness, want := range map[string]struct{ path, limit, reply string }{
		config.HarnessOpenAILoop: {"/v1/chat/completions", "max_tokens",
			`{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"done"}}]}`},
		config.HarnessResponsesLoop: {"/v1/responses", "max_output_tokens",
			`{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"done"}]}]}`},
	} {
		t.Run(harness, func(t *testing.T) {
			f := newTestFixture(t, "ok")
			env := f.nativeEnv(options{model: "org/model-1", maxOutputTokens: 256, harness: harness}, testPort)
			if !slices.Contains(env, "ADJUTANT_REASONING_BUDGET_TOKENS=0") {
				t.Errorf("the reasoning budget is not turned off in %q", env)
			}
			if err := config.CheckVsockRun(env, true); err != nil {
				t.Fatal(err)
			}
			cfg, err := config.LoadFromLookup(func(name string) (string, bool) {
				for _, kv := range env {
					if k, v, _ := strings.Cut(kv, "="); k == name {
						return v, true
					}
				}
				return "", false
			})
			if err != nil {
				t.Fatal(err)
			}

			var path string
			var body map[string]any
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				path = r.URL.Path
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, want.reply)
			}))
			defer srv.Close()
			var client loop.Completer
			if harness == config.HarnessResponsesLoop {
				client, err = llm.NewResponsesClient(llm.ResponsesOptions{BaseURL: srv.URL + "/v1"})
			} else {
				client, err = llm.NewClient(srv.URL+"/v1", "", config.TLSConfig{})
			}
			if err != nil {
				t.Fatal(err)
			}
			if out, err := loop.NewRunner(client, cfg.OpenAIModel, "sys", cfg, nil, nil).HandleBurst(context.Background(), bakedPrompt); err != nil || out != "done" {
				t.Fatalf("out=%q err=%v", out, err)
			}
			if path != want.path || body[want.limit] != 256.0 {
				t.Errorf("%s got %s=%v, want 256", path, want.limit, body[want.limit])
			}
			for k, v := range body {
				if n, ok := v.(float64); ok && n > 256 || strings.Contains(k, "reasoning") {
					t.Errorf("%s = %v in a request capped at 256", k, v)
				}
			}
		})
	}
}

func TestAllowFailuresWriteNothing(t *testing.T) {
	for native, want := range map[string]int{"fail": exitNative, "wrong": exitResponse, "empty": exitResponse, "flood": exitResponse} {
		t.Run(native, func(t *testing.T) {
			f := newTestFixture(t, native)
			code, stderr := f.exec(f.args(modeAllow), handoff())
			if code != want {
				t.Errorf("exit %d, want %d: %s", code, want, stderr)
			}
			if strings.Contains(stderr, expectedReply) {
				t.Errorf("stderr shows the reply: %s", stderr)
			}
			wantEmptyOut(t, f)
		})
	}
	t.Run("missing binary", func(t *testing.T) {
		f := newTestFixture(t, "ok")
		f.nativeBin += "-gone"
		if code, _ := f.exec(f.args(modeAllow), handoff()); code != exitNative {
			t.Errorf("exit %d", code)
		}
		wantEmptyOut(t, f)
	})
	t.Run("stopped", func(t *testing.T) {
		f := newTestFixture(t, "hang")
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		start := time.Now()
		if code := f.main(ctx, f.args(modeAllow), handoff(), io.Discard); code != exitNative {
			t.Errorf("exit %d", code)
		}
		if d := time.Since(start); d > 20*time.Second {
			t.Errorf("took %v to stop", d)
		}
		wantEmptyOut(t, f)
	})
	t.Run("changed prompt", func(t *testing.T) {
		f := newTestFixture(t, "ok")
		f.promptFile += ".other"
		if err := os.WriteFile(f.promptFile, []byte("other"), 0o444); err != nil {
			t.Fatal(err)
		}
		if code, _ := f.exec(f.args(modeAllow), handoff()); code != exitRefused {
			t.Errorf("exit %d", code)
		}
		wantEmptyOut(t, f)
	})
}

func TestHandoffPort(t *testing.T) {
	for raw, want := range map[string]uint32{"1025": 1025, "5000": 5000, "65536": 65536, "4294967294": 4294967294} {
		if got, err := handoffPort([]string{envHostCID + "=2", envPort + "=" + raw}); err != nil || got != want {
			t.Errorf("port %s: %d, %v", raw, got, err)
		}
	}
	for _, raw := range []string{"", "0", "1", "1023", "1024", "4294967295", "4294967296", "99999999999", "-1", "+1025", "01025", " 1025", "1025 ", "0x401", "1e4", "1025/v1", "any"} {
		if _, err := handoffPort([]string{envHostCID + "=2", envPort + "=" + raw}); err == nil {
			t.Errorf("port %q was accepted", raw)
		}
	}
	for _, cid := range []string{"", "0", "1", "3", "02", "+2", " 2", "2 ", "4294967295", "host"} {
		if _, err := handoffPort([]string{envHostCID + "=" + cid, envPort + "=1025"}); err == nil {
			t.Errorf("CID %q was accepted", cid)
		}
	}
	for name, env := range map[string][]string{
		"nothing": nil, "no port": {envHostCID + "=2"}, "no CID": {envPort + "=1025"},
		"two ports": handoff(envPort + "=5001"), "two CIDs": handoff(envHostCID + "=2"),
	} {
		if _, err := handoffPort(env); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}

// TestRefusedBeforeAnyRun checks that nothing is started or sent on bad input.
func TestRefusedBeforeAnyRun(t *testing.T) {
	refused := func(t *testing.T, f fixture, args, environ []string) {
		t.Helper()
		if code, _ := f.exec(args, environ); code != exitRefused {
			t.Errorf("exit %d for %q, want %d", code, args, exitRefused)
		}
		if _, err := os.Stat(filepath.Join(f.workspace, "child.json")); err == nil {
			t.Error("adjutant-native was started")
		}
	}
	for _, mode := range []string{modeAllow, modeOffRoute, modeCancelStream} {
		f := newTestFixture(t, "ok")
		refused(t, f, f.args(mode), []string{envHostCID + "=2", envPort + "=1024"})
		refused(t, f, f.args(mode), []string{envHostCID + "=3", envPort + "=5000"})
		for _, more := range [][]string{
			{"--mode", "other"}, {"--model", ""}, {"--model", "a b"}, {"--model", "a\nB=c"}, {"--model", strings.Repeat("m", 257)},
			{"--max-output-tokens", "0"}, {"--max-output-tokens", "-1"}, {"--max-output-tokens", "0x10"}, {"--max-output-tokens", "2147483648"},
			{"--harness", ""}, {"--harness", "anthropic-loop"}, {"--prompt", "x"}, {"extra"},
		} {
			refused(t, f, f.args(mode, more...), handoff())
		}
		wantEmptyOut(t, f)
	}
	f := newTestFixture(t, "ok")
	refused(t, f, f.args(modeAllow, "--out", ""), handoff())
}

func TestOutPathRefused(t *testing.T) {
	f := newTestFixture(t, "ok")
	outside := filepath.Join(filepath.Dir(f.outDir), "outside")
	if err := os.Mkdir(outside, 0o700); err != nil {
		t.Fatal(err)
	}
	for link, target := range map[string]string{"dir": outside, "dangling.json": outside + "/new.json"} {
		if err := os.Symlink(target, filepath.Join(f.outDir, link)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(f.outDir+"/existing.json", []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{
		"marker.json", outside + "/marker.json", f.outDir, f.outDir + "/", f.outDir + "/.", f.outDir + "/..",
		f.outDir + "/../outside/marker.json", f.outDir + "/./marker.json", f.outDir + "//marker.json", f.outDir + "2/marker.json",
		f.outDir + "/dir/marker.json", f.outDir + "/sub/marker.json", f.outDir + "/dangling.json", f.outDir + "/dir",
		f.outDir + "/existing.json", f.outDir + "/.hidden", f.outDir + "/a b",
	} {
		if code, _ := f.exec(f.args(modeAllow, "--out", path), handoff()); code != exitRefused {
			t.Errorf("--out %s: exit %d", path, code)
		}
	}
	if entries, _ := os.ReadDir(outside); len(entries) != 0 {
		t.Errorf("written outside: %v", entries)
	}
	if data, _ := os.ReadFile(f.outDir + "/existing.json"); string(data) != "keep" {
		t.Errorf("existing file changed: %q", data)
	}

	t.Run("symlinked directory", func(t *testing.T) {
		f := newTestFixture(t, "ok")
		if err := os.Rename(f.outDir, f.outDir+"-real"); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(f.outDir+"-real", f.outDir); err != nil {
			t.Fatal(err)
		}
		if code, _ := f.exec(f.args(modeAllow), handoff()); code != exitRefused {
			t.Errorf("exit %d", code)
		}
	})
	t.Run("missing directory", func(t *testing.T) {
		f := newTestFixture(t, "ok")
		if err := os.Remove(f.outDir); err != nil {
			t.Fatal(err)
		}
		if code, _ := f.exec(f.args(modeAllow), handoff()); code != exitRefused {
			t.Errorf("exit %d", code)
		}
	})
	t.Run("not writable", func(t *testing.T) {
		if os.Getuid() == 0 {
			t.Skip("root can write anywhere")
		}
		f := newTestFixture(t, "ok")
		if err := os.Chmod(f.outDir, 0o500); err != nil {
			t.Fatal(err)
		}
		code, stderr := f.exec(f.args(modeAllow), handoff())
		if code != exitRefused || !strings.Contains(stderr, "not writable") {
			t.Errorf("exit %d: %s", code, stderr)
		}
	})
}

// TestMarkerUnreadableOutAndUmask writes the marker with only write and search
// permission on the output directory, as on a host mount with mode 0733, and
// under a umask that would hide the marker from the host.
func TestMarkerUnreadableOutAndUmask(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root can read anywhere")
	}
	f := newTestFixture(t, "ok")
	if err := os.Chmod(f.outDir, 0o300); err != nil {
		t.Fatal(err)
	}
	old := syscall.Umask(0o077)
	t.Cleanup(func() { syscall.Umask(old) })
	if _, err := os.ReadDir(f.outDir); err == nil {
		t.Fatal("the output directory is readable")
	}
	if code, stderr := f.exec(f.args(modeAllow), handoff()); code != exitOK {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	info, err := os.Lstat(f.outDir + "/marker.json")
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode() != 0o644 {
		t.Errorf("marker mode %v, want a regular file with 0644", info.Mode())
	}
	// A second run must not replace the marker.
	if code, stderr := f.exec(f.args(modeAllow), handoff()); code != exitRefused || !strings.Contains(stderr, "already exists") {
		t.Errorf("second run: exit %d: %s", code, stderr)
	}
	if err := os.Chmod(f.outDir, 0o700); err != nil {
		t.Fatal(err)
	}
	readMarker(t, f) // and nothing else
}

// TestMarkerWriteFailure swaps a symlink in after the check: the write fails
// and follows nothing.
func TestMarkerWriteFailure(t *testing.T) {
	f := newTestFixture(t, "ok")
	out, err := openOut(f.outDir, f.outDir+"/marker.json")
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	target := filepath.Join(filepath.Dir(f.outDir), "target")
	if err := os.Symlink(target, f.outDir+"/.marker.json.tmp"); err != nil {
		t.Fatal(err)
	}
	if err := out.write(marker{}); err == nil {
		t.Error("written through a symlink")
	}
	if _, err := os.Lstat(target); err == nil {
		t.Error("the symlink target was created")
	}
	if _, err := os.Lstat(f.outDir + "/marker.json"); err == nil {
		t.Error("a marker was left behind")
	}
}

func TestOffRoute(t *testing.T) {
	f := newTestFixture(t, "ok")
	f.serve(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.RequestURI != "/v1/embeddings" || r.Host != "vsock.local" || r.Header.Get("Authorization") != "" {
			t.Errorf("request %s %s, host %s", r.Method, r.RequestURI, r.Host)
		}
		http.Error(w, "route not allowed", http.StatusForbidden) // as Nexus's deny()
	})
	if code, stderr := f.exec(f.args(modeOffRoute), handoff()); code != exitOK {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	const want = `{"schema":"adjutant-kata-fixture/v1","mode":"off-route","result":"pass","harness":"openai-loop","model":"org/model-1","max_output_tokens":256,"vsock_host_cid":2,"vsock_port":5000,"denied_route":"/v1/embeddings","denied_status":403}` + "\n"
	if got := readMarker(t, f); got != want {
		t.Errorf("marker\n%swant\n%s", got, want)
	}

	for name, handler := range map[string]http.HandlerFunc{
		"allowed":      func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, "route not allowed") },
		"other denial": func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "channel revoked", http.StatusForbidden) },
		"not found":    func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "route not allowed", http.StatusNotFound) },
		"bad gateway":  func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "upstream", http.StatusBadGateway) },
		"redirect":     func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/v1/responses", http.StatusFound) },
		"no response":  func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) },
		"denial prefix": func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "route not allowed: x", http.StatusForbidden)
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newTestFixture(t, "ok")
			f.serve(t, handler)
			if code, _ := f.exec(f.args(modeOffRoute), handoff()); code != exitNotDenied {
				t.Errorf("exit %d, want %d", code, exitNotDenied)
			}
			wantEmptyOut(t, f)
		})
	}
}

func TestCancelStream(t *testing.T) {
	const (
		chatDelta      = `data: {"choices":[{"delta":{"content":"one"},"finish_reason":null}]}` + "\n\n"
		responsesDelta = "event: x\n" + `data: {"type":"response.output_text.delta","delta":"one"}` + "\n\n"
	)
	send := func(w http.ResponseWriter, s string) {
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		_, _ = io.WriteString(w, s)
		_ = http.NewResponseController(w).Flush()
	}
	cut := func(s string) http.HandlerFunc { // send s, then drop the connection as Revoke does
		return func(w http.ResponseWriter, _ *http.Request) { send(w, s); panic(http.ErrAbortHandler) }
	}
	full := func(s string) http.HandlerFunc { return func(w http.ResponseWriter, _ *http.Request) { send(w, s) } }
	for name, tc := range map[string]struct {
		harness string
		handler http.HandlerFunc
		want    int
	}{
		"chat cut":             {"openai-loop", cut(chatDelta), exitStreamCut},
		"responses cut":        {"responses-loop", cut(responsesDelta), exitStreamCut},
		"cut before any event": {"openai-loop", cut(": ping\n\n"), exitStream},
		"chat done":            {"openai-loop", full(chatDelta + "data: [DONE]\n\n"), exitStream},
		"chat length":          {"openai-loop", cut(chatDelta + `data: {"choices":[{"finish_reason":"length"}]}` + "\n\n"), exitStream},
		"responses incomplete": {"responses-loop", cut(responsesDelta + `data: {"type":"response.incomplete"}` + "\n\n"), exitStream},
		"error event":          {"openai-loop", cut(chatDelta + `data: {"error":{"message":"x"}}` + "\n\n"), exitStream},
		"oversized event":      {"openai-loop", cut(chatDelta + "data: " + strings.Repeat("x", 2<<20)), exitStream},
		"denied":               {"openai-loop", func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "model not allowed", http.StatusForbidden) }, exitStream},
		"not a stream":         {"openai-loop", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, chatDelta) }, exitStream},
	} {
		t.Run(name, func(t *testing.T) {
			f := newTestFixture(t, "ok")
			f.serve(t, func(w http.ResponseWriter, r *http.Request) {
				var body map[string]any
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
				}
				path, limit := "/v1/chat/completions", "max_tokens"
				if tc.harness == "responses-loop" {
					path, limit = "/v1/responses", "max_output_tokens"
					if body["store"] != false {
						t.Error("store is not false")
					}
				}
				if r.RequestURI != path || body["model"] != "org/model-1" || body["stream"] != true || body[limit] != 256.0 {
					t.Errorf("%s got %v", r.RequestURI, body)
				}
				tc.handler(w, r)
			})
			if code, stderr := f.exec(f.args(modeCancelStream, "--harness", tc.harness), handoff()); code != tc.want {
				t.Errorf("exit %d, want %d: %s", code, tc.want, stderr)
			}
			wantEmptyOut(t, f) // this mode never writes a marker
		})
	}

	t.Run("holds until cut", func(t *testing.T) {
		f := newTestFixture(t, "ok")
		release := make(chan struct{})
		f.serve(t, func(w http.ResponseWriter, _ *http.Request) {
			send(w, chatDelta)
			<-release
			panic(http.ErrAbortHandler)
		})
		done := make(chan int, 1)
		go func() {
			code, _ := f.exec([]string{"--mode", modeCancelStream, "--model", "m", "--max-output-tokens", "9", "--harness", "openai-loop"}, handoff())
			done <- code
		}()
		select {
		case code := <-done:
			t.Errorf("exit %d while the stream was open", code)
		case <-time.After(300 * time.Millisecond):
		}
		close(release)
		if code := <-done; code != exitStreamCut {
			t.Errorf("exit %d", code)
		}
	})
}
