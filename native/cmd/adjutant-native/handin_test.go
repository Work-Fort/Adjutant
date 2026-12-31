// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/Work-Fort/Adjutant/native/internal/drain"
	"github.com/Work-Fort/Adjutant/native/internal/privdrop"
	"github.com/Work-Fort/Adjutant/native/internal/spawn"
	"github.com/Work-Fort/Adjutant/native/internal/usagelog"
)

// TestMain keeps the tests independent of a Flow worker they may run in, and
// its real Sharkfin identity out of them.
func TestMain(m *testing.M) {
	startDevices = noDevices
	spawn.RunHelper(os.Args)
	privdrop.RunHelper(os.Args) // after a real drop (refs_root_test.go)
	drain.RunHelper(os.Args)
	usagelog.RunHelper(os.Args)
	// The fake flow and sharkfin CLIs read FAKE_* variables.
	spawn.AllowEnvPrefixForTest("FAKE_")
	if os.Getenv(runMainEnv) != "" { // see runAsAdjutant
		main()
	}
	_ = os.Unsetenv("FLOW_WORK_ITEM_ID")
	// What the worker running these tests has: the tests set their own.
	for _, k := range []string{"ALLOT_ACCOUNT", "ALLOT_PROVIDER", "ADJUTANT_DISPATCH_PROFILE_JSON", "CLAUDE_CODE_AUTO_COMPACT_WINDOW", "SHARKFIN_SENDER_METADATA_FILE", "FLOW_HOLD_TARGET", "ADJUTANT_RUNTIME_SWITCH_FILE", "ADJUTANT_ACP_MODE"} {
		_ = os.Unsetenv(k)
	}
	_ = os.Setenv("ADJUTANT_SHARKFIN_BIN", "true")
	// Every `adjutant drain --status` scans the credential mounts. Without
	// this the tests scan the worker's real ones (/run/workfort-auth,
	// /run/secrets): shares of the host that the status polls of the tests
	// load until the answers miss the control socket's deadline.
	creds, err := os.MkdirTemp("", "adjutant-native-creds-")
	if err != nil {
		log.Fatal(err)
	}
	for k, dir := range map[string]string{"ADJUTANT_AUTH_SHARE_DIR": "auth", "ADJUTANT_SECRETS_DIR": "secrets"} {
		dir = filepath.Join(creds, dir)
		if err := os.Mkdir(dir, 0o700); err != nil {
			log.Fatal(err)
		}
		_ = os.Setenv(k, dir)
	}
	code := m.Run()
	_ = os.RemoveAll(creds)
	os.Exit(code)
}

// The first $FAKE_FLOW_FAILS calls fail. $FAKE_FLOW_ERROR fails every call and
// $FAKE_FLOW_TERM stops the runner.
const fakeStepFlow = `#!/usr/bin/env bash
echo "$*" >> "$FAKE_DIR/flow.log"
if [ -n "${FAKE_FLOW_TERM:-}" ]; then kill -TERM "$PPID"; exec sleep 5; fi
if [ -n "${FAKE_FLOW_ERROR:-}" ]; then echo "Error: $FAKE_FLOW_ERROR" >&2; exit 1; fi
if [ "$(wc -l < "$FAKE_DIR/flow.log")" -le "${FAKE_FLOW_FAILS:-0}" ]; then echo 'Error: API 503: unavailable' >&2; exit 1; fi
case "$3 $4" in
  "items comment") { echo "--- comment"; cat; echo; } >> "$FAKE_DIR/comments"
    if [ -n "${FAKE_FLOW_COMMENT_FAIL:-}" ]; then echo 'Error: API 422: too long' >&2; exit 1; fi; exit ;;
  "items history") echo '[{"from_step_id":"stp_df_local_review","to_step_id":"stp_df_in_progress","transition_id":"trn_df_rework","reason":"add tests"}]'; exit ;;
  "instances get") echo '{"id":"'"$5"'","name":"widget-sdlc"}'; exit ;;
esac
step=$(cat "$FAKE_DIR/step")
if [ "$step" = down ]; then echo 'Error: API 503: unavailable' >&2; exit 1; fi
echo '{"id":"wi_1","instance_id":"ins_1","title":"Widget","description":"Build the widget.","current_step_id":"'"$step"'"'"${FAKE_FLOW_ITEM_EXTRA:-}"'}'
`

type oneShotWorker struct {
	dir     string
	prompts []string // last message of every request
	systems []string // system prompt of every request
	auth    string   // API key of the last request
}

// messageText returns the text of a message, which is a string or a list of
// content blocks.
func messageText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var blocks []struct{ Text string }
	_ = json.Unmarshal(raw, &blocks)
	for _, b := range blocks {
		s += b.Text
	}
	return s
}

// answeredHeader is set by an onTurnFunc that wrote the whole answer.
const answeredHeader = "X-Fake-Answered"

type onTurnFunc = func(n int, setStep func(string), w http.ResponseWriter, r *http.Request)

// runOneShotWorker runs a --prompt-file worker. onTurn plays the agent in turn
// n (from 1); setStep changes the work item.
func runOneShotWorker(t *testing.T, env map[string]string, onTurn onTurnFunc) (w oneShotWorker, code int, stdout, logs string) {
	t.Helper()
	return runWorkerArgs(t, []string{"--prompt-file", "-"}, env, onTurn)
}

// runItemWorker is runOneShotWorker with nothing but the work item.
func runItemWorker(t *testing.T, env map[string]string, onTurn onTurnFunc) (w oneShotWorker, code int, stdout, logs string) {
	t.Helper()
	return runWorkerArgs(t, nil, env, onTurn)
}

func runWorkerArgs(t *testing.T, args []string, env map[string]string, onTurn onTurnFunc) (w oneShotWorker, code int, stdout, logs string) {
	t.Helper()
	w.dir = t.TempDir()
	setStep := func(s string) {
		if err := os.WriteFile(filepath.Join(w.dir, "step"), []byte(s), 0o600); err != nil {
			t.Error(err)
		}
	}
	setStep("stp_df_in_progress")
	if s := env["FAKE_FIRST_STEP"]; s != "" {
		setStep(s)
	}
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		var req struct {
			System   json.RawMessage `json:"system"` // Anthropic only
			Messages []struct {
				Content json.RawMessage `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		mu.Lock()
		w.prompts = append(w.prompts, messageText(req.Messages[len(req.Messages)-1].Content))
		anthropic := strings.HasSuffix(r.URL.Path, "/messages")
		if anthropic {
			w.systems = append(w.systems, messageText(req.System))
			w.auth = r.Header.Get("X-Api-Key")
		} else {
			w.systems = append(w.systems, messageText(req.Messages[0].Content))
			w.auth = r.Header.Get("Authorization")
		}
		n := len(w.prompts)
		mu.Unlock()
		if anthropic {
			rw.Header().Set("Content-Type", "text/event-stream")
			onTurn(n, setStep, rw, r)
			for _, e := range []string{
				`{"type":"message_start","message":{"id":"m","type":"message","role":"assistant","model":"x","content":[],"stop_reason":null,"usage":{"input_tokens":1,"output_tokens":1}}}`,
				`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
				fmt.Sprintf(`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"answer %d"}}`, n),
				`{"type":"content_block_stop","index":0}`,
				`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":2}}`,
				`{"type":"message_stop"}`,
			} {
				var p struct{ Type string }
				_ = json.Unmarshal([]byte(e), &p)
				_, _ = fmt.Fprintf(rw, "event: %s\ndata: %s\n\n", p.Type, e)
			}
			return
		}
		rw.Header().Set("Content-Type", "application/json")
		onTurn(n, setStep, rw, r)
		if rw.Header().Get(answeredHeader) != "" {
			return
		}
		_, _ = fmt.Fprintf(rw, `{"choices":[{"message":{"role":"assistant","content":"answer %d"}}]}`, n)
	}))
	defer srv.Close()
	for name, body := range map[string]string{
		"flow": fakeStepFlow,
		"hook": "#!/usr/bin/env bash\necho \"$ADJUTANT_TURN_STATUS\" >> \"$FAKE_DIR/hook.log\"\n",
	} {
		if err := os.WriteFile(filepath.Join(w.dir, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for k, v := range map[string]string{
		"FAKE_DIR":                        w.dir,
		"FLOW_WORK_ITEM_ID":               "wi_1",
		"FAKE_FLOW_ITEM_EXTRA":            "",
		"FLOW_URL":                        "", // no capability check against a real Flow
		"FLOW_INSTANCE_ID":                "",
		"FLOW_WORKING_STEP":               "",
		"FLOW_HAND_IN_TRANSITION":         "",
		"FLOW_WORKER_OUTPUT":              "",
		"ADJUTANT_FLOW_BIN":               filepath.Join(w.dir, "flow"),
		"ADJUTANT_FLOW_RETRY_ATTEMPTS":    "3",
		"ADJUTANT_FLOW_RETRY_INTERVAL":    "10ms",
		"ADJUTANT_WORKER_TIMEOUT":         "30s",
		"ADJUTANT_WORKER_WRAPUP":          "0",
		"ADJUTANT_WORKER_TASK_WAIT":       "20s",
		"ADJUTANT_WORKER_AUTH_RETRY_WAIT": "0",
		"ADJUTANT_DRAIN_SOCKET":           "",
		"ADJUTANT_PROMPT_DONE_HOOK":       filepath.Join(w.dir, "hook"),
		"ADJUTANT_OPENAI_BASE_URL":        srv.URL,
		"ADJUTANT_OPENAI_MODEL":           "m",
		"ADJUTANT_LLM_MAX_RETRIES":        "0",
		"ADJUTANT_WORKSPACE":              filepath.Join(w.dir, "workspace"),
		"ADJUTANT_STATE_DIR":              filepath.Join(w.dir, "state"),
		"ADJUTANT_GIT_REPO":               "",
		"ADJUTANT_BOOTSTRAP_FILE":         "",
		"HIVE_URL":                        "",
		"SHARKFIN_IDENTITY":               "",
		"SHARKFIN_CLIENT_CERT":            "",
		"XDG_CONFIG_HOME":                 filepath.Join(w.dir, "xdg"),
	} {
		t.Setenv(k, v)
	}
	for k, v := range env {
		t.Setenv(k, v)
	}
	var out, logBuf bytes.Buffer
	log.SetOutput(&logBuf)
	defer log.SetOutput(os.Stderr)
	code = run(args, strings.NewReader("Do the work."), &out)
	return w, code, strings.TrimSpace(out.String()), strings.TrimSpace(logBuf.String())
}

const handedIn = "handed in (step stp_df_in_progress -> stp_df_local_review); exiting"

// handInOn hands the item in during the given turn.
func handInOn(turn int) onTurnFunc {
	return func(n int, setStep func(string), _ http.ResponseWriter, _ *http.Request) {
		if n == turn {
			setStep("stp_df_local_review")
		}
	}
}

func lastLine(logs string) string { return logs[strings.LastIndexByte(logs, '\n')+1:] }

func TestOneShotWorkerExitsOnlyAfterHandIn(t *testing.T) {
	var limits *fakeLimits // of the case "shared timeout"
	for _, tc := range []struct {
		name    string
		env     map[string]string
		onTurn  onTurnFunc
		code    int
		turns   int
		hooks   string
		lastLog string
	}{
		{"first time", nil, handInOn(1), 0, 1, "ok", handedIn},
		{"after a reminder", nil, handInOn(2), 0, 2, "ok ok", handedIn},
		{"never", nil, handInOn(0), 1, 6, "ok ok ok ok ok ok", "NOT handed in: still at step stp_df_in_progress after 5 reminders"},
		{"step unreadable", nil, func(_ int, setStep func(string), _ http.ResponseWriter, _ *http.Request) { setStep("down") },
			1, 1, "ok", "cannot tell whether work item wi_1 was handed in"},
		{"failed turn", nil, func(_ int, _ func(string), w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusBadRequest)
		}, 1, 1, "error", "turn failed; work item wi_1 was NOT handed in"},
		{"shutdown", nil, func(_ int, _ func(string), _ http.ResponseWriter, r *http.Request) {
			_ = syscall.Kill(os.Getpid(), syscall.SIGTERM)
			<-r.Context().Done()
		}, 0, 1, "cancelled", "stopped by a shutdown signal (normal after a hand-in); work item"},
		{"shared timeout", map[string]string{"ADJUTANT_WORKER_TIMEOUT": "1s"}, func(n int, _ func(string), _ http.ResponseWriter, r *http.Request) {
			if n == 2 {
				limits.end()
				waitCancel(r)
			}
		}, 1, 2, "ok timeout", "worker timeout (1s) exceeded"},
	} {
		check := func(t *testing.T, args []string) {
			if tc.name == "shared timeout" {
				limits = fakeWorkerLimits(t)
				defer func() {
					if n := limits.started.Load(); n != 1 {
						t.Errorf("%d time limits were started, want 1 for all turns", n)
					}
				}()
			}
			w, code, stdout, logs := runWorkerArgs(t, args, tc.env, tc.onTurn)
			if code != tc.code || len(w.prompts) != tc.turns {
				t.Fatalf("exit code %d after %d turns, want %d after %d; log:\n%s", code, len(w.prompts), tc.code, tc.turns, logs)
			}
			if last := logs[strings.LastIndexByte(logs, '\n')+1:]; !strings.Contains(last, tc.lastLog) {
				t.Errorf("last log line %q, want %q", last, tc.lastLog)
			}
			requireRecord(t, logs)
			hooks, _ := os.ReadFile(filepath.Join(w.dir, "hook.log"))
			if got := strings.Join(strings.Fields(string(hooks)), " "); got != tc.hooks {
				t.Errorf("hooks %q, want %q", got, tc.hooks)
			}
			if tc.turns > 1 && !strings.Contains(w.prompts[1], "reminder 1 of 5") {
				t.Errorf("second prompt %q", w.prompts[1])
			}
			if stdout != "" {
				t.Errorf("stdout %q", stdout)
			}
		}
		t.Run(tc.name, func(t *testing.T) { check(t, []string{"--prompt-file", "-"}) })
		t.Run(tc.name+" without a prompt file", func(t *testing.T) { check(t, nil) })
	}
}

func TestOneShotWorkerWaitsForBackgroundJob(t *testing.T) {
	for name, args := range map[string][]string{"prompt file": {"--prompt-file", "-"}, "work item": nil} {
		t.Run(name, func(t *testing.T) { workerWaitsForBackgroundJob(t, args) })
	}
}

func workerWaitsForBackgroundJob(t *testing.T, args []string) {
	w, code, _, logs := runWorkerArgs(t, args, nil, func(n int, setStep func(string), _ http.ResponseWriter, _ *http.Request) {
		if n > 1 {
			setStep("stp_df_local_review")
		} else if code, _, errOut := bg("--", "sleep 0.5; echo tests-passed"); code != 0 {
			t.Errorf("adjutant bg: %s", errOut)
		}
	})
	if code != 0 || len(w.prompts) != 2 {
		t.Fatalf("exit code %d after %d turns; log:\n%s", code, len(w.prompts), logs)
	}
	if got := w.prompts[1]; !strings.Contains(got, jobMarker) || !strings.Contains(got, "tests-passed") || strings.Contains(got, "reminder") {
		t.Errorf("second prompt %q", got)
	}
}

func TestOneShotWorkerRemindsAboutLongBackgroundJob(t *testing.T) {
	env := map[string]string{"ADJUTANT_WORKER_TASK_WAIT": "200ms"}
	w, code, _, logs := runOneShotWorker(t, env, func(n int, _ func(string), _ http.ResponseWriter, _ *http.Request) {
		if n == 1 {
			if code, _, errOut := bg("--name", "server", "--", "sleep 100"); code != 0 {
				t.Errorf("adjutant bg: %s", errOut)
			}
		}
	})
	if code != 1 || len(w.prompts) != 6 {
		t.Fatalf("exit code %d after %d turns; log:\n%s", code, len(w.prompts), logs)
	}
	if !strings.Contains(w.prompts[1], "reminder 1 of 5") || !strings.Contains(w.prompts[1], "(server): sleep 100") {
		t.Errorf("second prompt %q", w.prompts[1])
	}
	if last := logs[strings.LastIndexByte(logs, '\n')+1:]; !strings.Contains(last, "NOT handed in") {
		t.Errorf("last log line %q", last)
	}
}

func TestContextLogOnlyForFlowWorkers(t *testing.T) {
	for _, item := range []string{"wi_1", ""} {
		_, code, _, logs := runOneShotWorker(t, map[string]string{"FLOW_WORK_ITEM_ID": item, "ADJUTANT_LLM_MAX_RETRIES": "1", "ADJUTANT_LLM_RETRY_MAX_DELAY": "1ms"}, func(n int, setStep func(string), w http.ResponseWriter, _ *http.Request) {
			w.Header().Set(answeredHeader, "1")
			if n == 1 {
				w.WriteHeader(http.StatusTooManyRequests)
				fmt.Fprint(w, `{"error":{"message":"private-error"}}`)
				return
			}
			setStep("stp_df_local_review")
			fmt.Fprint(w, `{"id":"private-id","choices":[{"message":{"role":"assistant","content":"private-answer"}}],"usage":{"prompt_tokens":52,"completion_tokens":0,"prompt_tokens_details":{"cached_tokens":20}}}`)
		})
		if code != 0 {
			t.Fatalf("exit %d", code)
		}
		var events []string
		for _, line := range strings.Split(logs, "\n") {
			if _, event, ok := strings.Cut(line, "worker_context "); ok {
				events = append(events, event)
			}
		}
		want := ""
		if item != "" {
			want = "provider_retry=1\nsummary=0 input_tokens=52 output_tokens=0 cached_input_tokens=20"
		}
		if strings.Join(events, "\n") != want {
			t.Errorf("events = %q, want %q", events, want)
		}
	}
}
