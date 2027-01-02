// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Work-Fort/Adjutant/acp/internal/config"
)

// fakeWorkerACP answers initialize/session/new and handles session/prompt per
// FAKE_ACP_MODE: ok (hand the item in), error ($FAKE_ACP_ERROR, or a refused
// sign-in), errfirst (error then ok on the
// next process), idle (silent until session/cancel), sigterm (SIGTERM the
// runner mid-turn), handinsigterm (hand in, then the same), never (end the turn without handing in), slow (the same
// after 400ms), second (hand in on the second prompt), mention (Sharkfin
// messages $FAKE_SF_SEND arrive mid-turn, then hand in; $FAKE_SF_SEND2 arrive
// in the next turn), mentionlate (the same without handing in, which the second
// prompt does), errlate (hand in, then
// fail), work (report some work, then hand in), stubborn (the same with a push that does not
// end, then SIGTERM the runner and ignore everything), signout (remove $FAKE_SIGN_IN like a sign-out in another container, and
// say so like Claude Code), flowdown (end the turn, after which flow fails), bgtask (end the turn
// with a background task; its end starts a turn that hands in), bghang (the
// same with a task that never ends; hand in on the second prompt) and waitfile
// (hand in once $FAKE_WAIT_FILE exists). meta reports
// a version and model, logs the sender metadata file at initialize and each
// prompt, changes the model in the first turn and hands in on the second. The
// first $FAKE_ACP_REFUSED_STARTS sessions are refused for their sign-in, and
// sessions from number $FAKE_ACP_LIMITED_FROM on for a used-up quota. With
// $FAKE_ACP_MODELS, sessions offer a model setting, whose first
// $FAKE_ACP_MODEL_NETWORK_FAILS calls fail with a network error.
const fakeWorkerACP = `#!/usr/bin/env bash
set -uo pipefail
pending=""
refused='{"code":-32000,"message":"auth expired, key sk-ant-api-LEAK"}'
limited='{"code":-32003,"message":"quota exceeded, key sk-ant-api-LEAK"}'
late='{"code":-32000,"message":"late"}'
update() { printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"sess_w","update":%s}}\n' "$1"; }
end_turn() { printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn"%s}}\n' "$id" "${FAKE_ACP_RESULT_EXTRA:-}"; }
hand_in() { echo "${FAKE_HAND_IN_STEP:-stp_df_local_review}" > "$FAKE_STEP_FILE"; }
# sf_send has the fake sharkfin watch print the messages in file $1, and waits
# until it has.
sf_send() { cp "$1" "$FAKE_SF_MSGS.tmp" && mv "$FAKE_SF_MSGS.tmp" "$FAKE_SF_MSGS"; sleep 0.5; }
# work reports a message, a push, two failed commands and the final message.
work() {
  say() { update '{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"'"$1"'"}}'; }
  tool() { update '{"sessionUpdate":"tool_call","toolCallId":"'"$1"'","name":"Bash","kind":"execute","status":"pending","title":"Terminal"}'
    update '{"sessionUpdate":"tool_call_update","toolCallId":"'"$1"'","rawInput":{"command":"'"$2"'"}}'
    update '{"sessionUpdate":"tool_call_update","toolCallId":"'"$1"'","status":"'"$3"'","content":[{"type":"content","content":{"type":"text","text":"'"$4"'"}}]}'; }
  say 'Working on it.'
  tool t1 'curl -H \"X-Api-Key: sk-ant-api-test\" x; exit 3' failed '\u0060\u0060\u0060\nExit code 3\nSECRET-OUTPUT\n\u0060\u0060\u0060'
  tool t2 'git push origin feat/widget' completed '\u0060\u0060\u0060console\nTo x\n   1111111..2222222  feat/widget -> feat/widget\n\u0060\u0060\u0060'
  echo "Unexpected case: {\"text\":\"the password is ${FAKE_SECRET:-}\"} sk-ant-api-test" >&2
  say "${FAKE_SECRET:+The password is $FAKE_SECRET. }"
  say 'Pushed with sk-ant-api-test, '
  say 'all tests pass.'
}
# meta_log appends $1 and the sender metadata file (or "missing") to
# $FAKE_PROMPT_LOG.meta.
meta_log() {
  f="${SHARKFIN_SENDER_METADATA_FILE:-}"
  printf '%s %s %s\n' "$1" "${f:-unset}" "$(cat "${f:-/nonexistent}" 2>/dev/null || echo missing)" >> "$FAKE_PROMPT_LOG.meta"
}
reply_cancelled() {
  if [ -n "$pending" ]; then
    printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"cancelled"}}\n' "$pending"
    pending=""
  fi
}
while IFS= read -r line; do
  id=$(printf '%s' "$line" | sed -n 's/.*"id":\([0-9]*\).*/\1/p')
  case "$line" in
    *'"method":"initialize"'*)
      if [ "$FAKE_ACP_MODE" = meta ]; then
        meta_log init
        printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1,"agentInfo":{"name":"fake","version":"1.2.3"}}}\n' "$id"
      else
        printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1}}\n' "$id"
      fi ;;
    *'"method":"session/new"'*)
      echo x >> "$FAKE_PROMPT_LOG.sessions"
      if [ "$(wc -l < "$FAKE_PROMPT_LOG.sessions")" -le "${FAKE_ACP_REFUSED_STARTS:-0}" ]; then
        printf '{"jsonrpc":"2.0","id":%s,"error":%s}\n' "$id" "$refused"; continue
      fi
      if [ -n "${FAKE_ACP_LIMITED_FROM:-}" ] && [ "$(wc -l < "$FAKE_PROMPT_LOG.sessions")" -ge "$FAKE_ACP_LIMITED_FROM" ]; then
        printf '{"jsonrpc":"2.0","id":%s,"error":%s}\n' "$id" "$limited"; continue
      fi
      if [ "$FAKE_ACP_MODE" = meta ] || [ -n "${FAKE_ACP_MODELS:-}" ]; then
        printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"sess_w","configOptions":[{"id":"model","category":"model","currentValue":"opus-y","options":[]}]}}\n' "$id"
      else
        printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"sess_w"}}\n' "$id"
      fi ;;
    *'"method":"session/cancel"'*)
      reply_cancelled ;;
    *'"method":"session/set_config_option"'*)
      echo x >> "$FAKE_PROMPT_LOG.models"
      if [ "$(wc -l < "$FAKE_PROMPT_LOG.models")" -le "${FAKE_ACP_MODEL_NETWORK_FAILS:-0}" ]; then
        printf '{"jsonrpc":"2.0","id":%s,"error":{"code":-32603,"message":"Internal error: Network error. Please check your internet connection · model not changed"}}\n' "$id"; continue
      fi
      printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id" ;;
    *'"method":"session/prompt"'*)
      printf '%s\n' "$line" >> "$FAKE_PROMPT_LOG"
      mode="$FAKE_ACP_MODE"
      if [ "$mode" = errfirst ]; then
        if [ -f "$FAKE_PROMPT_LOG.first" ]; then mode=ok; else touch "$FAKE_PROMPT_LOG.first"; mode=error; fi
      fi
      count=$(wc -l < "$FAKE_PROMPT_LOG")
      case "$mode" in
        ok) hand_in; end_turn ;;
        report|reportsilent)
          if [ "$FAKE_ACP_MODE" = report ]; then
            update '{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"Working."}}'
            update '{"sessionUpdate":"tool_call","toolCallId":"r1","name":"Bash","kind":"execute","status":"completed","rawInput":{"command":"true"}}'
            update '{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"## Report\n\nWidget built with sk-ant-api-test; all tests pass."}}'
          fi
          printf '{"jsonrpc":"2.0","id":99,"method":"session/request_permission","params":{"sessionId":"sess_w","toolCall":{"toolCallId":"r2","rawInput":{"command":"flow items transition wi_e2e --transition trn_df_review"}},"options":[{"optionId":"yes","kind":"allow_once"},{"optionId":"no","kind":"reject_once"}]}}\n'
          IFS= read -r perm
          echo "permission $perm" >> "$FAKE_FLOW_LOG"
          hand_in; end_turn ;;
        never) end_turn ;;
        waitfile) until [ -e "$FAKE_WAIT_FILE" ]; do sleep 0.05; done; hand_in; end_turn ;;
        meta)
          meta_log "prompt$count"
          if [ "$count" -eq 1 ]; then
            update '{"sessionUpdate":"config_option_update","configOptions":[{"id":"model","currentValue":"claude-sonnet-5-5"}]}'
            update '{"sessionUpdate":"config_option_update","configOptions":[{"id":"model","currentValue":"child"}],"_meta":{"claudeCode":{"parentToolUseId":"t"}}}'
            # A server request is a barrier: simulate a send before end_turn.
            echo '{"jsonrpc":"2.0","id":"barrier","method":"test/barrier"}'
            IFS= read -r reply
            meta_log midturn
            update '{"sessionUpdate":"config_option_update","configOptions":[{"id":"model","currentValue":"fallback"}]}'
          else hand_in; fi
          end_turn ;;
        slow) sleep 0.4; end_turn ;;
        triage) if [ "$count" -ge 2 ]; then hand_in; else echo stp_tw_in_progress > "$FAKE_STEP_FILE"; fi; end_turn ;;
        guard)
          # Like Claude Code: the hook in settings.json decides on each command.
          hook=$(sed -n 's/.*"command": *"\([^"]*--guard-bash\)".*/\1/p' "$CLAUDE_CONFIG_DIR/settings.json" | head -1)
          [ "$count" -eq 1 ] && sf_send "$FAKE_SF_SEND"
          for transition in trn_df_review trn_tw_hand_in trn_tw_hand_in; do
            answer=$(printf '{"tool_name":"Bash","tool_input":{"command":"flow items transition wi_e2e --transition %s"}}' "$transition" | $hook 2>&1) || answer="hook failed: $answer"
            printf '%s: %s\n' "$transition" "$answer" >> "$FAKE_PROMPT_LOG.guard"
          done
          hand_in; end_turn ;;
        second) if [ "$count" -ge 2 ]; then hand_in; fi; end_turn ;;
        errlate) hand_in; printf '{"jsonrpc":"2.0","id":%s,"error":%s}\n' "$id" "${FAKE_ACP_ERROR:-$late}" ;;
        renew-copilot)
          if [ "$count" -eq 1 ]; then
            echo renewed > "$FAKE_SIGN_IN"
            printf '{"jsonrpc":"2.0","id":%s,"error":%s}\n' "$id" "$refused"
          elif [ "$COPILOT_GITHUB_TOKEN" = renewed ]; then hand_in; end_turn
          else exit 1; fi ;;
        rotate)
          # Refuses every sign-in but "fresh".
          token=$(cat "$FAKE_SIGN_IN_COPY" 2>/dev/null || printf %s "${COPILOT_GITHUB_TOKEN:-}")
          echo "$token" >> "$FAKE_PROMPT_LOG.tokens"
          if [ "$token" = fresh ]; then hand_in; end_turn; continue; fi
          printf '{"jsonrpc":"2.0","id":%s,"error":%s}\n' "$id" "$refused" ;;
        signout)
          rm -f "$FAKE_SIGN_IN"
          printf '{"jsonrpc":"2.0","id":%s,"error":{"code":-32603,"message":"Internal error","data":{"details":"Not logged in · Please run /login"}}}\n' "$id" ;;
        flowdown) echo down > "$FAKE_STEP_FILE"; end_turn ;;
        mention)
          if [ "$count" -eq 1 ]; then sf_send "$FAKE_SF_SEND"; hand_in
          elif [ "$count" -eq 2 ] && [ -n "${FAKE_SF_SEND2:-}" ]; then sf_send "$FAKE_SF_SEND2"; fi
          end_turn ;;
        mentionlate) if [ "$count" -eq 1 ]; then sf_send "$FAKE_SF_SEND"; else hand_in; fi; end_turn ;;
        bgtask)
          update '{"sessionUpdate":"async_task_spawned","asyncTaskId":"t1","taskType":"shell","name":"run the tests"}'
          end_turn
          ( sleep 0.6
            update '{"sessionUpdate":"async_task_state_update","asyncTaskId":"t1","state":"completed"}'
            sleep 0.4
            update '{"sessionUpdate":"async_task_spawned","asyncTaskId":"turn-1","taskType":"turn","name":"Claude is working"}'
            hand_in
            update '{"sessionUpdate":"async_task_state_update","asyncTaskId":"turn-1","state":"completed"}' ) & ;;
        bghang)
          if [ "$count" -ge 2 ]; then hand_in; else
            update '{"sessionUpdate":"async_task_spawned","asyncTaskId":"t1","taskType":"shell","name":"dev server"}'
          fi
          end_turn ;;
        error) printf '{"jsonrpc":"2.0","id":%s,"error":%s}\n' "$id" "${FAKE_ACP_ERROR:-$refused}" ;;
        work)
          work
          hand_in; end_turn ;;
        stubborn)
          trap '' TERM
          echo $$ > "$FAKE_PROMPT_LOG.pid"
          work
          update '{"sessionUpdate":"tool_call","toolCallId":"t9","name":"Bash","kind":"execute","status":"pending","rawInput":{"command":"git push origin feat/late"}}'
          sleep 0.3
          kill -TERM "$PPID"
          while :; do sleep 0.2; done ;;
        idle) pending="$id" ;;
        sigterm) pending="$id"; kill -TERM "$PPID" ;;
        handinsigterm) hand_in; pending="$id"; kill -TERM "$PPID" ;;
      esac
      ;;
  esac
done
`

const fakeWorkerFlow = `#!/usr/bin/env bash
echo "$*" >> "$FAKE_FLOW_LOG"
shift 2
case "$1 $2" in
  "items get")
    if [ -n "${FAKE_FLOW_FAIL:-}" ]; then echo 'Error: API 404: not found' >&2; exit 1; fi
    step=$(cat "$FAKE_STEP_FILE" 2>/dev/null || echo stp_df_in_progress)
    if [ "$step" = down ]; then
      echo x >> "$FAKE_STEP_FILE.failed"
      if [ "$(wc -l < "$FAKE_STEP_FILE.failed")" -ge "${FAKE_FLOW_RECOVERS_AFTER:-999}" ]; then echo stp_df_local_review > "$FAKE_STEP_FILE"; fi
      echo 'Error: API 403: forbidden' >&2; exit 1
    fi
    echo '{"id":"wi_e2e","instance_id":"ins_e2e","title":"E2E item","description":"Build the widget.","current_step_id":"'"$step"'","priority":"high","fields":{"base_branch":"master","combine_branch":"feat/widget"}'"${FAKE_FLOW_ITEM_EXTRA:-}"'}'
    if [ -n "${FAKE_FLOW_HANDS_IN:-}" ]; then echo stp_df_local_review > "$FAKE_STEP_FILE"; fi ;;
  "items history") echo '[]' ;;
  "items comment")
    { echo "--- comment"; cat; echo; } >> "$FAKE_FLOW_LOG.comments"
    if [ -n "${FAKE_FLOW_COMMENT_FAIL:-}" ]; then echo 'Error: API 422: too long' >&2; exit 1; fi ;;
  "instances get") echo '{"id":"ins_e2e","name":"widget-sdlc"}' ;;
esac
`

type workerHarness struct {
	root, promptLog, flowLog, sharkfinLog, hookLog string
}

func newWorkerHarness(t *testing.T, mode string, extraEnv map[string]string) workerHarness {
	t.Helper()
	root := t.TempDir()
	h := workerHarness{
		root:        root,
		promptLog:   filepath.Join(root, "prompts.log"),
		flowLog:     filepath.Join(root, "flow.log"),
		sharkfinLog: filepath.Join(root, "sharkfin.log"),
		hookLog:     filepath.Join(root, "hook.log"),
	}
	write := func(name, body string) string {
		p := filepath.Join(root, name)
		if err := os.WriteFile(p, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
		return p
	}
	acp := write("fake-acp", fakeWorkerACP)
	flowBin := write("flow", fakeWorkerFlow)
	sharkfin := write("sharkfin", "#!/usr/bin/env bash\necho \"$*\" >> "+shellQuote(h.sharkfinLog)+"\n")
	hookBin := write("hook", "#!/usr/bin/env bash\necho \"$ADJUTANT_HOOK_EVENT $ADJUTANT_TURN_STATUS $ADJUTANT_AGENT_NAME\" >> "+shellQuote(h.hookLog)+"\n")

	env := map[string]string{
		"FAKE_ACP_MODE":                    mode,
		"FAKE_ACP_ERROR":                   "",
		"FAKE_ACP_RESULT_EXTRA":            "",
		"FAKE_ACP_REFUSED_STARTS":          "",
		"FAKE_ACP_LIMITED_FROM":            "",
		"FAKE_ACP_MODELS":                  "",
		"FAKE_ACP_MODEL_NETWORK_FAILS":     "",
		"FAKE_PROMPT_LOG":                  h.promptLog,
		"FAKE_FLOW_LOG":                    h.flowLog,
		"FAKE_FLOW_FAIL":                   "",
		"FAKE_FLOW_COMMENT_FAIL":           "",
		"FAKE_FLOW_RECOVERS_AFTER":         "",
		"FAKE_FLOW_ITEM_EXTRA":             "",
		"FAKE_STEP_FILE":                   filepath.Join(root, "step"),
		"ADJUTANT_ACP_MODE":                "claude-agent-acp",
		config.DispatchProfileEnv:          "", // the tests can run in a Flow worker that has one
		"ADJUTANT_ACP_BIN":                 acp,
		"ADJUTANT_ACP_ARGS":                "",
		"ADJUTANT_AGENT_NAME":              "agent-worker-test",
		"ADJUTANT_STATE_DIR":               filepath.Join(root, "state"),
		"ADJUTANT_TOOLS_DIR":               filepath.Join(root, "tools"),
		"ADJUTANT_WORKSPACE":               filepath.Join(root, "workspace"),
		"ADJUTANT_CLAUDE_CONFIG_DIR":       filepath.Join(root, "state", "claude"),
		"ADJUTANT_CLAUDE_CREDENTIALS_FILE": "",
		"ADJUTANT_AUTH_SENTINEL":           "",
		"ADJUTANT_BOOTSTRAP_FILE":          filepath.Join(root, "missing-bootstrap.md"),
		"ADJUTANT_SHARKFIN_BIN":            sharkfin,
		"ADJUTANT_SHARKFIN_HANDLE":         "",
		"ADJUTANT_FLOW_BIN":                flowBin,
		"ADJUTANT_FLOW_RETRY_ATTEMPTS":     "1",
		"ADJUTANT_FLOW_RETRY_INTERVAL":     "10ms",
		"ADJUTANT_WORKER_TASK_WAIT":        "20s",
		"ADJUTANT_WORKER_AUTH_RETRY_WAIT":  "0",
		"ADJUTANT_PROMPT_DONE_HOOK":        hookBin,
		"ADJUTANT_IDLE_TURN_TIMEOUT":       "10s",
		"ADJUTANT_WORKER_TIMEOUT":          "30s",
		"ADJUTANT_WORKER_WRAPUP":           "0",
		"ADJUTANT_CHECKPOINT_RECEIPT_FILE": "",
		"ADJUTANT_GIT_REPO":                "",
		"ADJUTANT_GIT_BRANCH":              "",
		"ANTHROPIC_API_KEY":                "sk-ant-api-test",
		"ANTHROPIC_API_KEY_FILE":           "",
		"CLAUDE_CODE_EXECUTABLE":           "/bin/true",
		"HIVE_URL":                         "",
		"ALLOT_HUB_URL":                    "",
		"FLOW_WORK_ITEM_ID":                "",
		"FLOW_URL":                         "", // no capability check against a real Flow
		"FLOW_INSTANCE_ID":                 "",
		"FLOW_WORKING_STEP":                "",
		"FLOW_HAND_IN_TRANSITION":          "",
		"FLOW_WORKER_OUTPUT":               "",
		"FAKE_HAND_IN_STEP":                "",
		"SHARKFIN_IDENTITY":                "",
		"SHARKFIN_CLIENT_CERT":             "",
		"XDG_CONFIG_HOME":                  filepath.Join(root, "xdg"),
	}
	for k, v := range extraEnv {
		env[k] = v
	}
	for k, v := range env {
		t.Setenv(k, v)
	}
	return h
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

func runWithArgs(t *testing.T, args ...string) int {
	t.Helper()
	saved := os.Args
	os.Args = append([]string{"adjutant-acp"}, args...)
	defer func() { os.Args = saved }()
	return run()
}

func readLog(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return string(data)
}

// assertNoSharkfin fails if the worker used Sharkfin for anything but its state.
func (h workerHarness) assertNoSharkfin(t *testing.T) {
	t.Helper()
	for _, call := range strings.Split(strings.TrimSpace(readLog(t, h.sharkfinLog)), "\n") {
		if call != "" && call != "set-state working --work-item wi_e2e" {
			t.Fatalf("unexpected sharkfin call in worker mode: %s", call)
		}
	}
}

func TestWorkerModeCompletesSingleTurnWithoutSharkfin(t *testing.T) {
	h := newWorkerHarness(t, "ok", nil)
	if code := runWithArgs(t, "--work-item", "wi_e2e", "--flow-instance", "ins_e2e"); code != 0 {
		t.Fatalf("exit code %d, want 0", code)
	}
	h.assertNoSharkfin(t)

	prompts := readLog(t, h.promptLog)
	if n := strings.Count(prompts, "session/prompt"); n != 1 {
		t.Fatalf("expected exactly 1 session/prompt, got %d", n)
	}
	for _, want := range []string{
		"Agent identity: agent-worker-test",
		"one-shot ephemeral WorkFort worker",
		"- **Work item:** `wi_e2e`",
		"- **Instance name:** `widget-sdlc`",
		"Build the widget.",
		"trn_df_review",
	} {
		if !strings.Contains(prompts, want) {
			t.Errorf("prompt missing %q", want)
		}
	}
	if strings.Contains(prompts, "Incoming Sharkfin message burst") {
		t.Error("worker prompt must not use the Sharkfin burst framing")
	}
	flowCalls := readLog(t, h.flowLog)
	if !strings.Contains(flowCalls, "items get wi_e2e --json") || !strings.Contains(flowCalls, "instances get ins_e2e --json") {
		t.Fatalf("unexpected flow calls:\n%s", flowCalls)
	}
	if got := readLog(t, h.hookLog); got != "prompt_done ok agent-worker-test\n" {
		t.Fatalf("expected one prompt_done ok hook call, got %q", got)
	}
}

func TestWorkerModeEnvEnablesWorker(t *testing.T) {
	h := newWorkerHarness(t, "ok", map[string]string{"FLOW_WORK_ITEM_ID": "wi_e2e"})
	if code := runWithArgs(t); code != 0 {
		t.Fatalf("exit code %d, want 0", code)
	}
	h.assertNoSharkfin(t)
	// instance derived from the item's instance_id.
	if !strings.Contains(readLog(t, h.flowLog), "instances get ins_e2e --json") {
		t.Fatal("expected instance lookup derived from item")
	}
}

func TestWorkerModeSIGTERMMidTurnExitsZeroAndFlushesHook(t *testing.T) {
	h := newWorkerHarness(t, "sigterm", nil)
	if code := runWithArgs(t, "--work-item", "wi_e2e"); code != 0 {
		t.Fatalf("exit code %d, want 0 on teardown SIGTERM", code)
	}
	h.assertNoSharkfin(t)
	if got := readLog(t, h.hookLog); got != "prompt_done cancelled agent-worker-test\n" {
		t.Fatalf("expected prompt_done cancelled after SIGTERM, got %q", got)
	}
}

func TestWorkerModePromptErrorExitsOne(t *testing.T) {
	h := newWorkerHarness(t, "error", map[string]string{"FAKE_ACP_ERROR": `{"code":-32603,"message":"boom"}`})
	if code := runWithArgs(t, "--work-item", "wi_e2e"); code != 1 {
		t.Fatalf("exit code %d, want 1", code)
	}
	if n := strings.Count(readLog(t, h.promptLog), "session/prompt"); n != 1 {
		t.Fatalf("API-key mode must not retry, got %d prompts", n)
	}
	if got := readLog(t, h.hookLog); got != "prompt_done error agent-worker-test\n" {
		t.Fatalf("unexpected hook log %q", got)
	}
}

func TestWorkerModeIdleTimeoutExitsOne(t *testing.T) {
	h := newWorkerHarness(t, "idle", map[string]string{"ADJUTANT_IDLE_TURN_TIMEOUT": "300ms"})
	if code := runWithArgs(t, "--work-item", "wi_e2e"); code != 1 {
		t.Fatalf("exit code %d, want 1 on idle timeout", code)
	}
	if got := readLog(t, h.hookLog); got != "prompt_done timeout agent-worker-test\n" {
		t.Fatalf("unexpected hook log %q", got)
	}
}

func TestWorkerModeWorkerTimeoutExitsOne(t *testing.T) {
	h := newWorkerHarness(t, "idle", nil)
	limits := fakeWorkerLimits(t)
	limits.onPrompt(t, h, map[int]func(){1: limits.warn, 2: limits.end})
	if code := runWithArgs(t, "--work-item", "wi_e2e"); code != 1 {
		t.Fatalf("exit code %d, want 1 on worker timeout", code)
	}
	// The first turn is cancelled for the warning.
	if got := readLog(t, h.hookLog); got != "prompt_done cancelled agent-worker-test\nprompt_done timeout agent-worker-test\n" {
		t.Fatalf("unexpected hook log %q", got)
	}
}

// An idle timeout is not a credential problem: even with shared credentials
// the worker exits 1 without re-syncing and prompting again.
func TestWorkerModeIdleTimeoutWithSharedCredentialsDoesNotRetry(t *testing.T) {
	root := t.TempDir()
	shared := filepath.Join(root, "shared", ".credentials.json")
	if err := os.MkdirAll(filepath.Dir(shared), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(shared, []byte(`{"claudeAiOauth":{"accessToken":"tok"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	h := newWorkerHarness(t, "idle", map[string]string{
		"ANTHROPIC_API_KEY":                "",
		"ADJUTANT_CLAUDE_CREDENTIALS_FILE": shared,
		"ADJUTANT_IDLE_TURN_TIMEOUT":       "300ms",
	})
	if code := runWithArgs(t, "--work-item", "wi_e2e"); code != 1 {
		t.Fatalf("exit code %d, want 1 on idle timeout", code)
	}
	if n := strings.Count(readLog(t, h.promptLog), "session/prompt"); n != 1 {
		t.Fatalf("idle timeout must not retry with shared credentials, got %d prompts", n)
	}
	if got := readLog(t, h.hookLog); got != "prompt_done timeout agent-worker-test\n" {
		t.Fatalf("unexpected hook log %q", got)
	}
}

func TestWorkerModeFetchFailureExitsOneWithoutACP(t *testing.T) {
	h := newWorkerHarness(t, "ok", map[string]string{"FAKE_FLOW_FAIL": "1"})
	if code := runWithArgs(t, "--work-item", "wi_e2e"); code != 1 {
		t.Fatalf("exit code %d, want 1", code)
	}
	if readLog(t, h.promptLog) != "" || readLog(t, h.hookLog) != "" {
		t.Fatal("no ACP turn or hook expected when the work item fetch fails")
	}
	h.assertNoSharkfin(t)
}

func TestWorkerModeSharedCredentialRetry(t *testing.T) {
	root := t.TempDir()
	shared := filepath.Join(root, "shared", ".credentials.json")
	if err := os.MkdirAll(filepath.Dir(shared), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(shared, []byte(`{"claudeAiOauth":{"accessToken":"tok"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	h := newWorkerHarness(t, "errfirst", map[string]string{
		"ANTHROPIC_API_KEY":                "",
		"ADJUTANT_CLAUDE_CREDENTIALS_FILE": shared,
	})
	if code := runWithArgs(t, "--work-item", "wi_e2e"); code != 0 {
		t.Fatalf("exit code %d, want 0 after shared-credential retry", code)
	}
	if n := strings.Count(readLog(t, h.promptLog), "session/prompt"); n != 2 {
		t.Fatalf("expected 2 prompts (1 retry), got %d", n)
	}
	if got := readLog(t, h.hookLog); got != "prompt_done error agent-worker-test\nprompt_done ok agent-worker-test\n" {
		t.Fatalf("unexpected hook log %q", got)
	}
	h.assertNoSharkfin(t)
}
