// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/Work-Fort/Adjutant/native/internal/drain"
	commonv1 "github.com/Work-Fort/Proto/gen/go/workfort/common/v1"
	"github.com/Work-Fort/Proto/wire"
	"google.golang.org/protobuf/types/known/structpb"
)

// fakeSharkfin delivers each file dropped into $FAKE_SPOOL once, like the real
// cursor does. A *.hold message is printed and then held in the burst window
// until SIGTERM. Each message gets the next global ID, saved in the state file
// before it is printed. A replay without a state file has nothing to return.
const fakeSharkfin = `#!/usr/bin/env bash
case "$1 $2" in
  "watch list" | "handle list") cat "$FAKE_RECENT/$1-list.json" 2>/dev/null || echo '[]'; exit 0 ;;
  "history "*) echo "$*" >> "$FAKE_RECENT/calls"; cat "$FAKE_RECENT/$2.json"; exit ;;
esac
if [ "$1" = handle ]; then echo "$2 $3" >> "$FAKE_HANDLE_LOG"; echo '{}'; exit 0; fi
if [ "$1" = send ]; then echo "$2: $(cat)" >> "$FAKE_STATE_LOG.sent"; exit 0; fi
if [ "$1" = set-state ]; then shift; echo "$*" >> "$FAKE_STATE_LOG"; exit 0; fi
if [ "$1" = metadata ]; then echo "$4" >> "$FAKE_STATE_LOG.metadata"; [ ! -e "$FAKE_STATE_LOG.fail" ]; exit; fi
trap 'exit 0' TERM
case "$*" in *--no-state*) exit 0 ;; esac
state="$*"; state=${state#*--state-file }; state=${state%% --*}
while :; do
  for f in "$FAKE_SPOOL"/*.msg "$FAKE_SPOOL"/*.hold; do
    [ -f "$f" ] || continue
    id=$(head -n 1 "$state" 2>/dev/null); id=$((${id:-0} + 1))
    echo "$id" > "$state"
    sed -E '1s/"id": *"[0-9]+"/"id":"'"$id"'"/' "$f"; rm "$f"
    case "$f" in *.msg) exit 0 ;; esac
    touch "$FAKE_SPOOL/held"
  done
  sleep 0.02
done
`

// daemonHarness runs the daemon loop against a fake model that answers at
// once, or only after release() when hold() was called.
type daemonHarness struct {
	t                                          *testing.T
	state, spool, handleLog, hookLog, stateLog string
	recent                                     string // what the fake sharkfin lists
	exit                                       chan int

	mu        sync.Mutex
	seen      []string // last message of each request
	models    []string // model of each request
	systems   []string // system prompt of each request
	convs     []string // all messages of each request
	gate      chan struct{}
	gated     int    // requests that reached a gate set by hold
	agentNote string // saved to Hive when asked for a handoff note
	summary   string // answer to summary requests
	fail      bool   // every request fails
	failCode  int    // with this status instead of 400
	failTool  bool   // requests with a tool result as last message get a 429
	toolLoop  bool   // every request is answered with a short bash call
}

func startDaemon(t *testing.T, extraEnv map[string]string) *daemonHarness {
	t.Helper()
	h := newDaemon(t, extraEnv)
	h.start()
	return h
}

func newDaemon(t *testing.T, extraEnv map[string]string) *daemonHarness {
	t.Helper()
	root := t.TempDir()
	h := &daemonHarness{
		t:         t,
		state:     filepath.Join(root, "state"),
		spool:     filepath.Join(root, "spool"),
		handleLog: filepath.Join(root, "handles.log"),
		hookLog:   filepath.Join(root, "hook.log"),
		stateLog:  filepath.Join(root, "states.log"),
		recent:    filepath.Join(root, "recent"),
	}
	for _, dir := range []string{h.spool, h.recent} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	srv := httptest.NewServer(http.HandlerFunc(h.complete))
	t.Cleanup(srv.Close)
	for name, body := range map[string]string{
		"sharkfin": fakeSharkfin,
		"hook":     "#!/usr/bin/env bash\necho \"$ADJUTANT_HOOK_EVENT $ADJUTANT_TURN_STATUS\" >> '" + h.hookLog + "'\n",
	} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	env := map[string]string{
		"FAKE_SPOOL":                  h.spool,
		"FAKE_RECENT":                 h.recent,
		"FAKE_HANDLE_LOG":             h.handleLog,
		"FAKE_STATE_LOG":              h.stateLog,
		"ADJUTANT_OPENAI_BASE_URL":    srv.URL,
		"ADJUTANT_OPENAI_MODEL":       "m",
		"ADJUTANT_STATE_DIR":          h.state,
		"ADJUTANT_WORKSPACE":          filepath.Join(root, "workspace"),
		"ADJUTANT_AGENT_NAME":         "tester",
		"ADJUTANT_BOOTSTRAP_FILE":     filepath.Join(root, "none.md"),
		"ADJUTANT_SHARKFIN_BIN":       filepath.Join(root, "sharkfin"),
		"ADJUTANT_SHARKFIN_HANDLE":    "tester",
		"ADJUTANT_PROMPT_DONE_HOOK":   filepath.Join(root, "hook"),
		"ADJUTANT_LLM_MAX_RETRIES":    "0",
		"ADJUTANT_DRAIN_SOCKET":       "",
		"ADJUTANT_DRAIN_IDLE_TIMEOUT": "",
		"ADJUTANT_GIT_REPO":           "",
		"HIVE_URL":                    "",
		"FLOW_WORK_ITEM_ID":           "",
		"FLOW_URL":                    "", // local schedules unless a test points at a fake Flow
	}
	for k, v := range extraEnv {
		env[k] = v
	}
	for k, v := range env {
		t.Setenv(k, v)
	}
	t.Cleanup(func() {
		if h.exit != nil {
			h.release()
			_ = syscall.Kill(os.Getpid(), syscall.SIGTERM)
			<-h.exit
		}
	})
	return h
}

// start launches the runner and waits until it has booted, or cannot start.
func (h *daemonHarness) start() {
	h.t.Helper()
	claims := strings.Count(readFile(h.t, h.handleLog), "claim ")
	h.launch()
	h.waitFor("the end of the boot", func() bool {
		_, out, errOut := drainCLI("--status", "--json")
		return strings.Contains(out, `"error":`) || strings.Contains(errOut, "cannot be drained") ||
			strings.Contains(out, `"ready":true`) && strings.Count(readFile(h.t, h.handleLog), "claim ") > claims
	})
}

// launch starts the runner without waiting for it.
func (h *daemonHarness) launch() {
	h.t.Helper()
	exit := make(chan int, 1)
	h.exit = exit
	go func() { exit <- run(nil, strings.NewReader(""), &bytes.Buffer{}) }()
}

func (h *daemonHarness) complete(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Model    string `json:"model"`
		Messages []struct {
			Content string `json:"content"`
		} `json:"messages"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	h.mu.Lock()
	last := req.Messages[len(req.Messages)-1].Content
	// The request answering a save_handoff tool call continues the handoff
	// turn's prompt: it is not counted as a prompt of its own.
	if last != "handoff note saved" {
		h.seen = append(h.seen, last)
		h.models = append(h.models, req.Model)
		h.systems = append(h.systems, req.Messages[0].Content)
		var conv strings.Builder
		for _, m := range req.Messages {
			conv.WriteString(m.Content + "\n")
		}
		h.convs = append(h.convs, conv.String())
	}
	if h.failTool && strings.HasPrefix(last, "exit_code:") {
		h.mu.Unlock()
		http.Error(w, "failed", http.StatusTooManyRequests)
		return
	}
	gate, fail, failCode, agentNote, reply := h.gate, h.fail, h.failCode, h.agentNote, "ok"
	if strings.Contains(last, "record_summary") {
		reply = h.summary
	}
	h.mu.Unlock()
	if failCode != 0 {
		http.Error(w, "failed", failCode)
		return
	}
	if fail {
		http.Error(w, "failed", http.StatusBadRequest)
		return
	}
	if agentNote != "" && strings.Contains(last, handoffMarker) {
		// The agent saves its note with the runner's save_handoff tool.
		args, _ := json.Marshal(map[string]string{"content": agentNote})
		call, _ := json.Marshal(string(args))
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set(answeredHeader, "1")
		_, _ = fmt.Fprintf(w, `{"choices":[{"message":{"role":"assistant","tool_calls":[{"id":"h1","type":"function","function":{"name":"save_handoff","arguments":%s}}]}}]}`, call)
		return
	}
	if gate != nil {
		h.mu.Lock()
		h.gated++
		h.mu.Unlock()
		select {
		case <-gate:
		case <-r.Context().Done():
			return
		}
	}
	w.Header().Set("Content-Type", "application/json")
	if strings.Contains(last, "ENV-TOOL") { // the bash tool saves its environment
		bashToolCall(w, "env > "+shellQuote(filepath.Join(h.state, "bash.env")))
		return
	}
	h.mu.Lock()
	toolLoop := h.toolLoop
	h.mu.Unlock()
	if toolLoop {
		bashToolCall(w, "sleep 0.1")
		return
	}
	if strings.Contains(last, "USE-TOOL") {
		_, _ = fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","tool_calls":[{"id":"c1","type":"function","function":{"name":"bash","arguments":"{\"command\":\"true\"}"}}]}}]}`)
		return
	}
	_, _ = fmt.Fprintf(w, `{"choices":[{"message":{"role":"assistant","content":%q}}]}`, reply)
}

func (h *daemonHarness) hold() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.gate = make(chan struct{})
}

func (h *daemonHarness) release() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.gate != nil {
		close(h.gate)
		h.gate = nil
	}
}

// heldRequests counts the requests that reached a gate set by hold.
func (h *daemonHarness) heldRequests() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.gated
}

func (h *daemonHarness) prompts() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string{}, h.seen...)
}

func (h *daemonHarness) turnsDone() int {
	return strings.Count(readFile(h.t, h.hookLog), "prompt_done")
}

func (h *daemonHarness) newIn(i int, msg string) int { return strings.Count(h.prompts()[i], msg) }

// drainCLI runs the real CLI against the in-process runner.
func drainCLI(args ...string) (int, string, string) {
	var out, errBuf bytes.Buffer
	code := drain.RunCLI(args, os.Getenv, &out, &errBuf)
	return code, strings.TrimSpace(out.String()), errBuf.String()
}

func (h *daemonHarness) waitFor(what string, cond func() bool) {
	h.t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			h.t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (h *daemonHarness) waitStatus(want string) {
	h.t.Helper()
	h.waitFor("status "+want, func() bool {
		_, got, _ := drainCLI("--status")
		return got == want
	})
}

func (h *daemonHarness) waitPrompts(n int) {
	h.t.Helper()
	h.waitFor(fmt.Sprintf("%d prompts", n), func() bool { return len(h.prompts()) >= n })
}

func (h *daemonHarness) requireDrain(want string, args ...string) {
	h.t.Helper()
	if code, out, errOut := drainCLI(args...); code != 0 || out != want {
		h.t.Fatalf("drain %v: code=%d out=%q err=%q, want %q", args, code, out, errOut, want)
	}
}

// deliver hands body to the fake sharkfin and returns once it was picked up.
func (h *daemonHarness) deliver(name, body string) {
	h.t.Helper()
	h.deliverFrom(name, "x", 1, "a", "agent", body)
}

// Both .msg and .hold spool files are watch --format json notifications.
func (h *daemonHarness) deliverFrom(name, channel string, seq int, from, kind, body string) {
	h.t.Helper()
	metadata, err := structpb.NewStruct(map[string]any{"seq": seq})
	if err != nil {
		h.t.Fatal(err)
	}
	frame, err := wire.Marshal(&commonv1.Notification{
		Id: fmt.Sprint(seq), Channel: channel, ChannelType: "channel", From: from, FromType: kind, Body: body, Metadata: metadata,
	})
	if err != nil {
		h.t.Fatal(err)
	}
	tmp := filepath.Join(h.spool, name+".tmp")
	if err := os.WriteFile(tmp, append(frame, '\n'), 0o600); err != nil {
		h.t.Fatal(err)
	}
	if err := os.Rename(tmp, filepath.Join(h.spool, name)); err != nil {
		h.t.Fatal(err)
	}
	h.waitFor("delivery of "+name, func() bool {
		_, err := os.Stat(filepath.Join(h.spool, name))
		return os.IsNotExist(err)
	})
}

func (h *daemonHarness) saved() string {
	data, _ := os.ReadFile(filepath.Join(h.state, "pending-messages.json"))
	return string(data)
}

func (h *daemonHarness) waitSaved(msg string) {
	h.t.Helper()
	h.waitFor("saved message "+msg, func() bool { return strings.Contains(h.saved(), msg) })
}

// sigterm stops the runner and fails unless it exits 0 within limit.
func (h *daemonHarness) sigterm(limit time.Duration) {
	h.t.Helper()
	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		h.t.Fatal(err)
	}
	select {
	case code := <-h.exit:
		h.exit = nil
		if code != 0 {
			h.t.Fatalf("exit code %d, want 0", code)
		}
	case <-time.After(limit):
		h.t.Fatalf("runner still up %s after SIGTERM", limit)
	}
}

func (h *daemonHarness) countPrompts(msg string) int {
	return strings.Count(strings.Join(h.prompts(), "\n"), msg)
}

func TestDrainIdle(t *testing.T) {
	h := startDaemon(t, nil)
	h.requireDrain("running", "--status")
	if code, _, _ := drainCLI(); code != 0 {
		t.Fatal("drain failed")
	}
	h.waitStatus("drained")
	h.requireDrain("drained") // idempotent

	// Messages arriving while drained are saved, not handled; the handle is kept.
	h.deliver("1.msg", "while-drained")
	h.waitSaved("while-drained")
	if n := len(h.prompts()); n != 0 {
		t.Fatalf("%d turns started while drained", n)
	}
	if got := readFile(t, h.handleLog); got != "claim tester\n" {
		t.Fatalf("handle calls while drained: %q", got)
	}

	// SIGTERM while drained exits 0 promptly; the next boot delivers once.
	// The role handle is kept across the restart: no release on SIGTERM.
	h.sigterm(5 * time.Second)
	if got := readFile(t, h.handleLog); got != "claim tester\n" {
		t.Fatalf("handle calls after shutdown: %q", got)
	}
	if code, out, errOut := drainCLI("--status"); code != 1 || out != "" || !strings.Contains(errOut, "unreachable") {
		t.Fatalf("status after exit: code=%d out=%q err=%q", code, out, errOut)
	}
	h.start()
	h.waitPrompts(1)
	h.waitFor("pending file removal", func() bool { return h.saved() == "" })
	h.sigterm(5 * time.Second)
	h.start()
	h.waitStatus("running")
	h.deliverFrom("2.msg", "x", 2, "a", "agent", "later")
	h.waitFor("later message", func() bool { return h.countPrompts("later") > 0 })
	if n := h.countPrompts("while-drained"); n != 1 {
		t.Fatalf("saved message delivered %d times, want once", n)
	}
	// Each boot claims the handle; no shutdown ever releases it.
	if got := readFile(t, h.handleLog); got != "claim tester\nclaim tester\nclaim tester\n" {
		t.Fatalf("handle calls across restarts: %q", got)
	}
}

func TestDrainMidTurn(t *testing.T) {
	h := startDaemon(t, nil)
	h.hold()
	h.deliver("1.msg", "first")
	h.waitPrompts(1)
	h.requireDrain("draining")

	// An urgent human mention must neither cancel, redirect nor follow the turn.
	h.deliverFrom("2.msg", "x", 2, "kazw", "user", "@tester urgent-now")
	h.waitSaved("urgent-now")
	time.Sleep(200 * time.Millisecond)
	h.requireDrain("draining", "--status")
	if h.turnsDone() != 0 {
		t.Fatal("turn ended during the drain")
	}

	h.release()
	h.waitStatus("drained")
	if got := readFile(t, h.hookLog); got != "prompt_done ok\n" {
		t.Fatalf("turn must finish normally, with prompt_done before drained; hook log %q", got)
	}
	if n := len(h.prompts()); n != 1 {
		t.Fatalf("%d prompts, want only the turn that was already running", n)
	}

	// Cancel: the saved message is delivered exactly once.
	h.requireDrain("running", "--cancel")
	h.waitPrompts(2)
	h.waitFor("second turn", func() bool { return h.turnsDone() == 2 })
	h.waitFor("pending file removal", func() bool { return h.saved() == "" })
	if n := h.newIn(1, "urgent-now"); n != 1 || len(h.prompts()) != 2 {
		t.Fatalf("urgent message delivered %d times in %d prompts", n, len(h.prompts()))
	}
	h.sigterm(5 * time.Second)
}

func TestDrainAutoResume(t *testing.T) {
	h := startDaemon(t, map[string]string{"ADJUTANT_DRAIN_IDLE_TIMEOUT": "1s"})
	h.requireDrainStarted()
	h.waitStatus("drained")
	h.deliver("1.msg", "resumed-work")
	h.waitSaved("resumed-work")
	h.waitPrompts(1)
	h.requireDrain("running", "--status")
	if n := h.countPrompts("resumed-work"); n != 1 {
		t.Fatalf("delivered %d times", n)
	}
	h.sigterm(5 * time.Second)
}

func (h *daemonHarness) requireDrainStarted() {
	h.t.Helper()
	if code, _, errOut := drainCLI(); code != 0 {
		h.t.Fatalf("drain: %s", errOut)
	}
}

func TestSIGTERMSavesUnhandledMessages(t *testing.T) {
	h := startDaemon(t, nil)
	h.hold()
	h.deliver("1.msg", "in-flight")
	h.waitPrompts(1)
	h.deliverFrom("2.msg", "x", 2, "a", "agent", "queued")
	h.waitSaved("queued")
	// Still inside sharkfin's burst window, with the cursor already past it.
	h.deliverFrom("3.hold", "x", 3, "a", "agent", "in-burst-window")
	h.waitFor("held burst", func() bool {
		_, err := os.Stat(filepath.Join(h.spool, "held"))
		return err == nil
	})
	h.sigterm(5 * time.Second)
	for _, want := range []string{"queued", "in-burst-window"} {
		if !strings.Contains(h.saved(), want) {
			t.Errorf("%q not saved: %s", want, h.saved())
		}
	}
	h.release()
	h.start()
	h.waitFor("saved messages", func() bool { return h.countPrompts("in-burst-window") == 1 })
	if n := h.countPrompts("queued"); n != 1 {
		t.Fatalf("queued message delivered %d times", n)
	}
	h.sigterm(5 * time.Second)
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return string(data)
}

func TestUrgentMentionStillSteersWithoutDrain(t *testing.T) {
	h := startDaemon(t, nil)
	h.hold()
	h.deliver("1.msg", "first")
	h.waitPrompts(1)
	h.deliverFrom("2.msg", "x", 2, "kazw", "user", "@tester urgent-now")
	steers := filepath.Join(h.state, "pending-steers.json")
	h.waitFor("saved steer", func() bool { return strings.Contains(readFile(t, steers), "urgent-now") })
	h.release()
	h.waitPrompts(2)
	if got := h.prompts()[1]; !strings.Contains(got, "Mid-turn redirect") || !strings.Contains(got, "urgent-now") {
		t.Fatalf("expected a soft steer, got %q", got)
	}
	h.waitFor("turn end", func() bool { return h.turnsDone() == 1 })
	if got := readFile(t, steers) + h.saved(); got != "" {
		t.Fatalf("handled messages still saved: %s", got)
	}
	h.sigterm(5 * time.Second)
}

// Neither a burst the model has not answered yet nor a steer queued for it may
// be lost to a SIGTERM.
func TestSIGTERMSavesUnseenBurstAndSteer(t *testing.T) {
	h := startDaemon(t, nil)
	h.hold()
	h.deliver("1.msg", "unanswered")
	h.waitPrompts(1)
	h.deliverFrom("2.msg", "x", 2, "kazw", "user", "@tester steer-me")
	h.waitFor("saved steer", func() bool {
		return strings.Contains(readFile(t, filepath.Join(h.state, "pending-steers.json")), "steer-me")
	})
	h.sigterm(5 * time.Second)
	h.release()
	h.start()
	h.waitPrompts(2)
	if got := h.prompts()[1]; strings.Count(got, "unanswered") != 1 || strings.Count(got, "steer-me") != 1 {
		t.Fatalf("after restart got %q", got)
	}
	h.sigterm(5 * time.Second)
}

func TestWorkerModeRefusesDrain(t *testing.T) {
	h := newDaemon(t, nil)
	h.becomeWorker()
	h.hold()
	h.start()
	h.waitPrompts(1)
	if code, out, errOut := drainCLI(); code != 1 || out != "" || !strings.Contains(errOut, "cannot be drained") {
		t.Fatalf("code=%d out=%q err=%q", code, out, errOut)
	}
	// The runner refuses too when the CLI's environment lacks the variable.
	t.Setenv("FLOW_WORK_ITEM_ID", "")
	if code, out, errOut := drainCLI(); code != 1 || out != "" || !strings.Contains(errOut, "cannot be drained") {
		t.Fatalf("code=%d out=%q err=%q", code, out, errOut)
	}
	h.sigterm(5 * time.Second)
}
