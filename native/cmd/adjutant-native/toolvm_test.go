// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	flowv1 "github.com/Work-Fort/Proto/gen/go/workfort/flow/v1"
	nexusv1 "github.com/Work-Fort/Proto/gen/go/workfort/nexus/v1"
	"github.com/Work-Fort/Proto/wire"
	"github.com/coder/websocket"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/Work-Fort/Adjutant/native/internal/hold"
)

const toolVMToken = "nxe_fake-exec-token"

// toolVMFixture is a fake Flow and Nexus, the origin of the repository, and a
// directory that is /workspace of the tool VM. Commands really run there.
type toolVMFixture struct {
	t         *testing.T
	origin    string
	workspace string
	home      string
	env       map[string]string
	// exit, if set, changes the exit of a command.
	exit func(cmd []string, e *nexusv1.ExecStreamExit)

	mu       sync.Mutex
	starts   []*nexusv1.ExecStreamStart
	attempts []string
	cancels  int
	running  chan string // gets the command of each stream that has "sleep"
}

func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=T", "-c", "user.email=t@example.com"}, args...)...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func newToolVMFixture(t *testing.T) *toolVMFixture {
	t.Helper()
	dir := t.TempDir()
	f := &toolVMFixture{t: t, origin: filepath.Join(dir, "origin.git"), workspace: filepath.Join(dir, "vm"), home: filepath.Join(dir, "home"), running: make(chan string, 10)}
	seed, bin := filepath.Join(dir, "seed"), filepath.Join(dir, "bin")
	for _, d := range []string{seed, bin, f.home, f.workspace} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	gitIn(t, seed, "init", "-q", "-b", "master")
	gitIn(t, seed, "commit", "-q", "--allow-empty", "-m", "base")
	gitIn(t, dir, "clone", "-q", "--bare", seed, f.origin)

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		"flow":     "#!/bin/sh\necho \"$*\" >> \"$FAKE_DIR/agent-flow.log\"\n[ \"$2\" != transition ] || echo stp_df_local_review > \"$FAKE_DIR/step\"\necho runner-side-flow\n",
		"adjutant": "#!/usr/bin/env bash\n" + runMainEnv + "=1 exec -a adjutant '" + exe + "' \"$@\"\n",
	} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	srv := httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(srv.Close)
	// The names of the tests make the paths of sockets too long.
	socks, err := os.MkdirTemp("", "tvm")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(socks) })
	f.env = map[string]string{
		"PATH":                  bin + ":" + os.Getenv("PATH"),
		"HOME":                  f.home,
		"GIT_AUTHOR_NAME":       "Widget Author",
		"GIT_AUTHOR_EMAIL":      "author@example.com",
		"FLOW_URL":              srv.URL,
		"FLOW_TOKEN":            "secret-flow-token",
		"FLOW_SPAWN_ATTEMPT_ID": "spa_1",
		"FLOW_HOLD_TARGET":      "",
		"HIVE_TOKEN":            "secret-hive-token",
		"SHARKFIN_TOKEN":        "secret-sharkfin-token",
		"ANTHROPIC_API_KEY":     "secret-provider-key",
		"ADJUTANT_TOOL_BACKEND": "nexus-exec",
		"ADJUTANT_TOOLS_SOCKET": filepath.Join(socks, "tools.sock"),
		"ADJUTANT_GIT_REPO":     f.origin,
		"ADJUTANT_GIT_BRANCH":   "master",
		"ADJUTANT_AGENT_NAME":   "widget-dev",
		"FAKE_FLOW_ITEM_EXTRA":  `,"fields":{"combine_branch":"feat/widget"}`,
	}
	return f
}

func (f *toolVMFixture) serve(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/v1/items/wi_1/worker/tool-vm":
		body, _ := io.ReadAll(r.Body)
		var req flowv1.CreateWorkerToolVmRequest
		if err := wire.Unmarshal(body, &req); err != nil {
			f.t.Error(err)
		}
		f.mu.Lock()
		f.attempts = append(f.attempts, req.GetSpawnAttemptId())
		f.mu.Unlock()
		out, err := wire.Marshal(&flowv1.CreateWorkerToolVmResponse{
			VmId: "vm-1", Node: "http://" + r.Host, ExecToken: toolVMToken, ExecTokenExpiresAt: timestamppb.New(time.Now().Add(time.Hour)),
		})
		if err != nil {
			f.t.Error(err)
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write(out)
	case r.URL.Path == "/v1/vms/vm-1/exec/stream":
		if r.Header.Get("Authorization") != "Bearer "+toolVMToken {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		conn.SetReadLimit(4 << 20)
		f.exec(conn)
	default:
		http.NotFound(w, r)
	}
}

type streamOut struct {
	conn *websocket.Conn
	mu   *sync.Mutex
	wrap func([]byte) *nexusv1.ExecStreamServerMessage
}

func (o streamOut) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	b, err := proto.Marshal(o.wrap(p))
	if err == nil {
		err = o.conn.Write(context.Background(), websocket.MessageBinary, b)
	}
	return len(p), err
}

// exec runs one command as Nexus does.
func (f *toolVMFixture) exec(conn *websocket.Conn) {
	next := func() *nexusv1.ExecStreamClientMessage {
		_, b, err := conn.Read(context.Background())
		m := &nexusv1.ExecStreamClientMessage{}
		if err != nil || proto.Unmarshal(b, m) != nil {
			return nil
		}
		return m
	}
	start := next().GetStart()
	f.mu.Lock()
	f.starts = append(f.starts, start)
	f.mu.Unlock()
	args := slices.Clone(start.GetCmd())
	for i, a := range args {
		if a == "/workspace" {
			args[i] = f.workspace
		}
	}
	ctx, kill := context.WithCancel(context.Background())
	defer kill()
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	cmd.Dir = f.workspace
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + f.home}
	for k, v := range start.GetEnv() {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	mu := &sync.Mutex{}
	cmd.Stdout = streamOut{conn, mu, func(b []byte) *nexusv1.ExecStreamServerMessage {
		return &nexusv1.ExecStreamServerMessage{Payload: &nexusv1.ExecStreamServerMessage_Stdout{Stdout: b}}
	}}
	cmd.Stderr = streamOut{conn, mu, func(b []byte) *nexusv1.ExecStreamServerMessage {
		return &nexusv1.ExecStreamServerMessage{Payload: &nexusv1.ExecStreamServerMessage_Stderr{Stderr: b}}
	}}
	stdin, w := io.Pipe()
	if start.GetStdinEof() {
		_ = w.Close()
	}
	cmd.Stdin = stdin
	go func() {
		for {
			m := next()
			switch {
			case m == nil:
				kill()
				_ = w.Close()
				return
			case m.GetCancel():
				f.mu.Lock()
				f.cancels++
				f.mu.Unlock()
				kill()
				_ = w.Close()
			case m.GetStdinEof():
				_ = w.Close()
			default:
				_, _ = w.Write(m.GetStdin())
			}
		}
	}()
	if joined := strings.Join(args, " "); strings.Contains(joined, "sleep 10") {
		f.running <- joined
	}
	err := cmd.Run()
	e := &nexusv1.ExecStreamExit{}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		e.ExitCode = int32(ee.ExitCode())
	} else if err != nil {
		e.ExitCode = 127
	}
	if f.exit != nil {
		f.exit(args, e)
	}
	b, _ := proto.Marshal(&nexusv1.ExecStreamServerMessage{Payload: &nexusv1.ExecStreamServerMessage_Exit{Exit: e}})
	_ = conn.Write(context.Background(), websocket.MessageBinary, b)
	_ = conn.Close(websocket.StatusNormalClosure, "")
}

func (f *toolVMFixture) commands() []*nexusv1.ExecStreamStart {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.starts)
}

func (f *toolVMFixture) cancelled() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.cancels
}

func (f *toolVMFixture) branches() string {
	return gitIn(f.t, f.origin, "for-each-ref", "--format=%(refname:short)", "refs/heads")
}

// agentCalls plays an agent that makes one tool call for each step, and ends its
// turn at "" and after the last.
func agentCalls(steps ...string) onTurnFunc {
	return func(n int, _ func(string), w http.ResponseWriter, _ *http.Request) {
		if n > len(steps) || steps[n-1] == "" {
			return
		}
		name, key, arg := "bash", "command", steps[n-1]
		if p, ok := strings.CutPrefix(arg, "view_image "); ok {
			name, key, arg = "view_image", "path", p
		}
		args, _ := json.Marshal(map[string]string{key: arg})
		quoted, _ := json.Marshal(string(args))
		w.Header().Set(answeredHeader, "1")
		_, _ = fmt.Fprintf(w, `{"choices":[{"message":{"role":"assistant","tool_calls":[{"id":"c%d","type":"function","function":{"name":%q,"arguments":%s}}]}}]}`, n, name, quoted)
	}
}

const handInCommand = "flow items transition wi_1 --transition trn_df_review"

func TestToolVMWorkerRunsBashImageAndBgWithZeroSecrets(t *testing.T) {
	f := newToolVMFixture(t)
	png := []byte("\x89PNG\r\n\x1a\n\x00\xff rest of the image")
	w, code, _, logs := runItemWorker(t, f.env, agentCalls(
		"pwd; git log --format=%s origin/master; env; exit 3",
		"echo "+base64.StdEncoding.EncodeToString(png)+" | base64 -d > shot.png",
		"view_image shot.png",
		"view_image missing.png",
		"adjutant bg --name tests -- 'echo job-in-$(basename \"$PWD\"); exit 4'",
		"", // the job's notice follows
		"flow items get wi_1 && cat /etc/hostname",
		"git checkout -q -b mine && echo x > x && git add x && git commit -q -m 'add x'",
		handInCommand,
	))
	if code != 0 || !strings.Contains(lastLine(logs), handedIn) {
		t.Fatalf("exit code %d; prompts %q; log:\n%s", code, w.prompts, logs)
	}
	for i, wants := range map[int][]string{
		1: {"exit_code: 3\n" + f.workspace + "\nbase\n"},
		2: {"exit_code: 0"},
		4: {"error: read missing.png in the tool VM", "no such file"},
		5: {"exit_code: 0", "bg-"},
		6: {jobMarker, "failed (exit status 4)", "| job-in-vm"},
		7: {"error: ", "in a bash call of its own"},
		8: {"exit_code: 0"},
	} {
		for _, want := range wants {
			if !strings.Contains(w.prompts[i], want) {
				t.Errorf("prompt %d lacks %q: %q", i, want, w.prompts[i])
			}
		}
	}
	if !strings.Contains(w.systems[0], "## Tool VM") {
		t.Error("the agent is not told of the tool VM")
	}
	if strings.Contains(strings.Join(w.prompts, "\n"), "secret-") {
		t.Error("a command saw a credential")
	}
	if !slices.Equal(f.attempts, []string{"spa_1"}) {
		t.Errorf("tool VM asked for with %q", f.attempts)
	}
	all := ""
	for _, s := range f.commands() {
		all += strings.Join(s.GetCmd(), " ") + "\n"
		for k := range s.GetEnv() {
			if k != "GIT_TERMINAL_PROMPT" {
				t.Errorf("%s is in the environment of %q", k, s.GetCmd())
			}
		}
		if text := s.String(); strings.Contains(text, "secret-") || strings.Contains(text, toolVMToken) {
			t.Errorf("a credential is in %s", text)
		}
		if s.GetTimeoutSec() <= 0 {
			t.Errorf("no time limit for %q", s.GetCmd())
		}
	}
	for _, want := range []string{"exit 3", "head -c", "job-in-"} {
		if !strings.Contains(all, want) {
			t.Errorf("%q did not run in the tool VM", want)
		}
	}
	if strings.Contains(all, "flow items") {
		t.Error("the flow CLI ran in the tool VM")
	}
	conf, err := os.ReadFile(filepath.Join(f.workspace, ".git", "config"))
	if err != nil || bytes.Contains(conf, []byte("remote")) {
		t.Errorf("git config of the tool VM: %s, %v", conf, err)
	}
	if got := gitIn(t, f.origin, "log", "-1", "--format=%s %an", "feat/widget"); got != "add x Widget Author" {
		t.Errorf("pushed %q", got)
	}
}

func TestToolVMWorkerBinaryBundleHandInRejectsTruncatedOutput(t *testing.T) {
	commit := "head -c 300000 /dev/urandom > blob && git add -A && git commit -q -m 'add blob'"
	isTake := func(cmd []string) bool {
		return slices.ContainsFunc(cmd, func(a string) bool { return strings.Contains(a, "refs/adjutant/out") })
	}
	t.Run("complete", func(t *testing.T) {
		f := newToolVMFixture(t)
		_, code, _, logs := runItemWorker(t, f.env, agentCalls(commit, handInCommand))
		if code != 0 || !strings.Contains(lastLine(logs), handedIn) {
			t.Fatalf("exit code %d; log:\n%s", code, logs)
		}
		if got, want := gitIn(t, f.origin, "rev-parse", "feat/widget"), gitIn(t, f.workspace, "rev-parse", "HEAD"); got != want {
			t.Errorf("pushed %s, want %s", got, want)
		}
		gitIn(t, f.origin, "fsck", "--strict")
	})
	for name, exit := range map[string]func(*nexusv1.ExecStreamExit){
		"truncated": func(e *nexusv1.ExecStreamExit) { e.Truncated = true },
		"timed out": func(e *nexusv1.ExecStreamExit) { e.TimedOut = true },
		"nonzero":   func(e *nexusv1.ExecStreamExit) { e.ExitCode = 1 },
	} {
		t.Run(name, func(t *testing.T) {
			f := newToolVMFixture(t)
			f.exit = func(cmd []string, e *nexusv1.ExecStreamExit) {
				if isTake(cmd) {
					exit(e)
				}
			}
			w, code, _, logs := runItemWorker(t, f.env, agentCalls(commit, handInCommand))
			if code != 1 || len(w.prompts) < 3 || !strings.Contains(w.prompts[2], "the hand-in was not run") {
				t.Fatalf("exit code %d, prompts %q; log:\n%s", code, w.prompts, logs)
			}
			if got := f.branches(); got != "master" {
				t.Errorf("branches of origin: %q", got)
			}
			if readFile(t, filepath.Join(w.dir, "agent-flow.log")) != "" {
				t.Error("the hand-in command ran")
			}
			clone := filepath.Join(w.dir, "workspace")
			if got := gitIn(t, clone, "for-each-ref", "refs/adjutant"); got != "" {
				t.Errorf("a part was unpacked: %s", got)
			}
		})
	}
	t.Run("cancelled", func(t *testing.T) {
		f := newToolVMFixture(t)
		held := make(chan struct{})
		f.exit = func(cmd []string, _ *nexusv1.ExecStreamExit) {
			if isTake(cmd) { // all output is out; the cancel comes before the exit
				go func() {
					defer close(held)
					holdGate.Handler(ownAttempt, nil)(context.Background(), holdEvent())
				}()
				for f.cancelled() == 0 {
					time.Sleep(5 * time.Millisecond)
				}
			}
		}
		_, code, _, logs := runItemWorker(t, f.env, agentCalls(commit, handInCommand))
		<-held
		if code != 1 {
			t.Errorf("exit code %d", code)
		}
		if got := f.branches(); got != "master" {
			t.Errorf("branches of origin: %q; log:\n%s", got, logs)
		}
	})
	t.Run("uncommitted changes and secrets", func(t *testing.T) {
		f := newToolVMFixture(t)
		w, _, _, logs := runItemWorker(t, f.env, agentCalls(
			"echo a > a && git add a", handInCommand,
			"echo secret-flow-token > a && git add a && git commit -q -m a", handInCommand))
		if !strings.Contains(w.prompts[2], "uncommitted changes") || !strings.Contains(w.prompts[4], "contain a secret") {
			t.Errorf("prompts %q; log:\n%s", w.prompts, logs)
		}
		if got := f.branches(); got != "master" {
			t.Errorf("branches of origin: %q", got)
		}
	})
	t.Run("wip save", func(t *testing.T) {
		f := newToolVMFixture(t)
		f.env["ADJUTANT_WORKER_WRAPUP"], f.env["ADJUTANT_MAX_TURNS"] = "10s", "2"
		_, code, _, logs := runItemWorker(t, f.env, agentCalls(commit, "echo left > left", "true"))
		if code != 1 || !strings.Contains(logs, "wip pushed: branch wip/wi_1") {
			t.Fatalf("exit code %d; log:\n%s", code, logs)
		}
		if got := gitIn(t, f.origin, "show", "wip/wi_1:left"); got != "left" {
			t.Errorf("saved %q", got)
		}
		if got := gitIn(t, f.workspace, "status", "--porcelain"); got != "?? left" {
			t.Errorf("the save changed the workspace: %q", got)
		}
	})
}

func TestToolVMWorkerHoldAndEmergencyStopCancelRemoteExec(t *testing.T) {
	for name, stop := range map[string]func(*testing.T){
		"Flow hold": func(*testing.T) {
			holdGate.Handler(ownAttempt, nil)(context.Background(), holdEvent())
		},
		"Hive emergency stop": func(*testing.T) {
			holdGate.SetHivePause(context.Background(), hold.HivePause{Paused: true, Mode: hold.PauseImmediate, Revision: 1, LastEmergencyRevision: 1})
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newToolVMFixture(t)
			took, done := make(chan time.Duration, 1), make(chan struct{})
			var after int
			go func() {
				defer close(done)
				if name != "Flow hold" { // a hold ends the worker by itself
					defer func() { _ = syscall.Kill(os.Getpid(), syscall.SIGTERM) }()
				}
				for range 2 {
					select {
					case <-f.running:
					case <-time.After(8 * time.Second):
						t.Error("the commands did not start")
						return
					}
				}
				began := time.Now()
				stop(t) // returns once the streams have ended
				took <- time.Since(began)
				f.mu.Lock()
				after = len(f.starts)
				f.mu.Unlock()
				if _, err := toolVMProbe(); !errors.Is(err, hold.ErrLatched) {
					t.Errorf("admission after the stop: %v", err)
				}
				time.Sleep(300 * time.Millisecond)
			}()
			w, _, _, logs := runItemWorker(t, f.env, agentCalls("adjutant bg -- 'sleep 100'", "sleep 10", "echo again"))
			<-done
			select {
			case d := <-took:
				if d > 2*time.Second {
					t.Errorf("the stop took %s", d)
				}
			default:
				t.Fatalf("not stopped; log:\n%s", logs)
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			if f.cancels != 2 {
				t.Errorf("%d streams got a cancel, want 2", f.cancels)
			}
			if len(f.starts) != after {
				t.Errorf("%d commands started after the stop", len(f.starts)-after)
			}
			if len(w.prompts) != 2 {
				t.Errorf("%d model calls, want 2", len(w.prompts))
			}
		})
	}
}

// toolVMProbe asks for admission as a remote command does.
func toolVMProbe() (func(), error) {
	return holdGate.OnCancel("probe", func(context.Context) error { return nil })
}

func TestToolVMConfigErrorsExitTwo(t *testing.T) {
	for name, env := range map[string]map[string]string{
		"no attempt":    {"FLOW_SPAWN_ATTEMPT_ID": ""},
		"no Flow":       {"FLOW_URL": ""},
		"bad backend":   {"ADJUTANT_TOOL_BACKEND": "docker"},
		"contradiction": {"ADJUTANT_TOOL_BACKEND": "local", "FLOW_TOOL_VM": "1"},
		"missing CA":    {"NEXUS_CA_CERT": "/nonexistent/ca.pem"},
	} {
		f := newToolVMFixture(t)
		for k, v := range env {
			f.env[k] = v
		}
		w, code, _, logs := runItemWorker(t, f.env, handInOn(1))
		if code != 2 || len(w.prompts) != 0 || len(f.commands()) != 0 || !strings.Contains(logs, "tool VM configuration error") {
			t.Errorf("%s: exit code %d after %d turns; log:\n%s", name, code, len(w.prompts), logs)
		}
	}
}
