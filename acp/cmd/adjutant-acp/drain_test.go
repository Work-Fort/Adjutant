// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Work-Fort/Adjutant/acp/internal/drain"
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

// fakeDaemonACP logs prompts and answers them at once, or only when
// $FAKE_DIR/hold disappears. session/cancel is answered and logged. A handoff
// prompt records the agent's environment in $FAKE_DIR/agent-env and that of an
// unrelated command it runs in $FAKE_DIR/child-env, tries to save
// $FAKE_DIR/agent-note (JSON content) with the hive CLI's proof variable, as
// `hive handoff set` would (the runner never gives it one, so the fake Hive
// refuses it), and replies with $FAKE_DIR/agent-note, else $FAKE_DIR/final-text;
// with $FAKE_DIR/fail every prompt fails, with the error in it if there is one
// (so does session/new with $FAKE_DIR/broken). Files dropped as $FAKE_DIR/*.emit are
// printed at any time; a cancel ends the self-started turn in
// $FAKE_DIR/self-turn, if any. $FAKE_DIR/result-extra is added to the result of
// a prompt. $FAKE_DIR/replies logs answers to the agent.
const fakeDaemonACP = `#!/usr/bin/env bash
failed='{"code":1,"message":"failed"}'
(while :; do
   for f in "$FAKE_DIR"/*.emit; do [ -f "$f" ] && { cat "$f"; rm "$f"; }; done
   sleep 0.02
 done) &
while IFS= read -r line; do
  id=$(printf '%s' "$line" | sed -n 's/.*"id":\([0-9]*\).*/\1/p')
  case "$line" in
    *'"outcome"'*) printf '%s\n' "$line" >> "$FAKE_DIR/replies" ;;
    *'"method":"initialize"'*) printf '%s\n' "$line" >> "$FAKE_DIR/inits"; printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1}}\n' "$id" ;;
    *'"method":"session/new"'*)
      if err=$(cat "$FAKE_DIR/broken" 2>/dev/null); then printf '{"jsonrpc":"2.0","id":%s,"error":%s}\n' "$id" "${err:-$failed}"
      else printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"s"}}\n' "$id"; fi ;;
    *'"method":"session/cancel"'*)
      echo cancel >> "$FAKE_DIR/cancels"
      if [ -e "$FAKE_DIR/self-turn" ]; then
        cat "$FAKE_DIR/self-turn"; rm "$FAKE_DIR/self-turn"; continue
      fi
      printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"cancelled"}}\n' "$pending" ;;
    *'"method":"session/prompt"'*)
      pending="$id"
      # Decide before logging: once a test sees the prompt, changing fail
      # only affects the next one.
      failing=false; err=$(cat "$FAKE_DIR/fail" 2>/dev/null) && failing=true
      printf '%s\n' "$line" >> "$FAKE_DIR/prompts"
      if $failing; then printf '{"jsonrpc":"2.0","id":%s,"error":%s}\n' "$id" "${err:-$failed}"; continue; fi
      case "$line" in *HANDOFF-PLEASE*)
        env >> "$FAKE_DIR/agent-env"; sh -c env >> "$FAKE_DIR/child-env"
        reply="$FAKE_DIR/final-text"
        if [ -e "$FAKE_DIR/agent-note" ]; then
          reply="$FAKE_DIR/agent-note"
          printf '{"content":%s,"context_ref":"%s"}' "$(cat "$FAKE_DIR/agent-note")" "${HIVE_HANDOFF_CONTEXT_REF:-}" | curl -s -o /dev/null -X PUT --data-binary @- "$HIVE_URL/v1/agents/me/handoff"
        fi
        [ ! -e "$reply" ] || printf '{"jsonrpc":"2.0","method":"session/update","params":{"update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":%s}}}}\n' "$(cat "$reply")" ;;
      esac
      (while [ -e "$FAKE_DIR/hold" ]; do sleep 0.02; done
       stop=end_turn; [ ! -e "$FAKE_DIR/stop-reason" ] || stop=$(cat "$FAKE_DIR/stop-reason")
       printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"%s"%s}}\n' "$id" "$stop" "$(cat "$FAKE_DIR/result-extra" 2>/dev/null)") & ;;
  esac
done
`

type daemonHarness struct {
	t                                                *testing.T
	root, state, spool, handleLog, hookLog, stateLog string
	recent                                           string // what the fake sharkfin lists
	exit                                             chan int
}

func newDaemon(t *testing.T, extraEnv map[string]string) *daemonHarness {
	t.Helper()
	w := newWorkerHarness(t, "ok", nil)
	h := &daemonHarness{
		t: t, root: w.root,
		state:     filepath.Join(w.root, "state"),
		spool:     filepath.Join(w.root, "spool"),
		recent:    filepath.Join(w.root, "recent"),
		handleLog: filepath.Join(w.root, "handles.log"),
		hookLog:   filepath.Join(w.root, "daemon-hook.log"),
		stateLog:  filepath.Join(w.root, "states.log"),
	}
	for _, dir := range []string{h.spool, h.recent} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for name, body := range map[string]string{
		"sharkfin": fakeSharkfin,
		"fake-acp": fakeDaemonACP,
		"hook":     "#!/usr/bin/env bash\necho \"$ADJUTANT_HOOK_EVENT $ADJUTANT_TURN_STATUS\" >> " + shellQuote(h.hookLog) + "\n",
	} {
		if err := os.WriteFile(filepath.Join(w.root, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("FAKE_DIR", w.root)
	t.Setenv("FAKE_SPOOL", h.spool)
	t.Setenv("FAKE_RECENT", h.recent)
	t.Setenv("FAKE_HANDLE_LOG", h.handleLog)
	t.Setenv("FAKE_STATE_LOG", h.stateLog)
	t.Setenv("ADJUTANT_SHARKFIN_HANDLE", "tester")
	t.Setenv("ADJUTANT_PREEMPT_GRACE", "0s")
	t.Setenv("ADJUTANT_DRAIN_SOCKET", "")
	t.Setenv("ADJUTANT_DRAIN_IDLE_TIMEOUT", "")
	t.Setenv("FLOW_URL", "") // local schedules unless a test points at a fake Flow
	for k, v := range extraEnv {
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

func startDaemon(t *testing.T, extraEnv map[string]string) *daemonHarness {
	t.Helper()
	h := newDaemon(t, extraEnv)
	h.start()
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

// launch starts the runner with args without waiting for it.
func (h *daemonHarness) launch(args ...string) {
	h.t.Helper()
	exit := make(chan int, 1)
	h.exit = exit
	saved := os.Args
	os.Args = append([]string{"adjutant-acp"}, args...)
	h.t.Cleanup(func() { os.Args = saved })
	go func() { exit <- run() }()
}

func (h *daemonHarness) hold() {
	if err := os.WriteFile(filepath.Join(h.root, "hold"), nil, 0o600); err != nil {
		h.t.Fatal(err)
	}
}

func (h *daemonHarness) release() { _ = os.Remove(filepath.Join(h.root, "hold")) }

func (h *daemonHarness) prompts() []string {
	data, _ := os.ReadFile(filepath.Join(h.root, "prompts"))
	return strings.Split(string(data), "\n")[:strings.Count(string(data), "\n")]
}

func (h *daemonHarness) turnsDone() int {
	return strings.Count(readFile(h.t, h.hookLog), "prompt_done")
}

// newIn counts msg in the text prompt i added.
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

func TestUrgentMentionStillPreemptsWithoutDrain(t *testing.T) {
	h := startDaemon(t, nil)
	h.hold()
	h.deliver("1.msg", "first")
	h.waitPrompts(1)
	h.deliverFrom("2.msg", "x", 2, "kazw", "user", "@tester urgent-now")
	h.waitFor("session/cancel", func() bool { return readFile(t, filepath.Join(h.root, "cancels")) != "" })
	h.release()
	h.waitFor("redirected turn", func() bool { return h.countPrompts("urgent-now") == 1 })
	h.sigterm(5 * time.Second)
}

// A saved message must outlive a boot whose ACP sessions never start.
func TestSavedMessageSurvivesSessionStartFailure(t *testing.T) {
	h := newDaemon(t, nil)
	if err := os.WriteFile(filepath.Join(h.root, "broken"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	h.start()
	h.deliver("1.msg", "patient")
	h.waitSaved("patient")
	time.Sleep(300 * time.Millisecond)
	// The failed hand-over must not block a drain either.
	h.requireDrainStarted()
	h.waitStatus("drained")
	h.sigterm(5 * time.Second)
	h.waitSaved("patient")

	if err := os.Remove(filepath.Join(h.root, "broken")); err != nil {
		t.Fatal(err)
	}
	h.start()
	h.waitPrompts(1)
	if n := h.countPrompts("patient"); n != 1 {
		t.Fatalf("delivered %d times", n)
	}
	h.sigterm(5 * time.Second)
}

func TestWorkerModeRefusesDrain(t *testing.T) {
	h := newDaemon(t, map[string]string{"ADJUTANT_ACP_MODE": "generic"})
	h.hold()
	saved := os.Args
	os.Args = []string{"adjutant-acp", "--work-item", "wi_e2e"}
	defer func() { os.Args = saved }()
	exit := make(chan int, 1)
	h.exit = exit
	go func() { exit <- run() }()
	h.waitPrompts(1)
	// The flag is invisible to the CLI, so the refusal comes from the runner.
	if code, out, errOut := drainCLI(); code != 1 || out != "" || !strings.Contains(errOut, "cannot be drained") {
		t.Fatalf("code=%d out=%q err=%q", code, out, errOut)
	}
	if err := os.WriteFile(os.Getenv("FAKE_STEP_FILE"), []byte("stp_df_local_review\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	h.release()
	if code := <-exit; code != 0 {
		t.Fatalf("worker exit %d", code)
	}
	h.exit = nil
}
