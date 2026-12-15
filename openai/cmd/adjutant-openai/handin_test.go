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
	"time"
)

// TestMain keeps the tests independent of a Flow worker they may run in, and
// its real Sharkfin identity out of them.
func TestMain(m *testing.M) {
	_ = os.Unsetenv("FLOW_WORK_ITEM_ID")
	_ = os.Setenv("ADJUTANT_SHARKFIN_BIN", "true")
	os.Exit(m.Run())
}

const fakeStepFlow = `#!/usr/bin/env bash
echo "$*" >> "$FAKE_DIR/flow.log"
step=$(cat "$FAKE_DIR/step")
if [ "$step" = down ]; then echo 'Error: API 503: unavailable' >&2; exit 1; fi
echo '{"id":"wi_1","current_step_id":"'"$step"'"}'
`

type oneShotWorker struct {
	dir     string
	prompts []string // last message of every request
}

// runOneShotWorker runs a --prompt-file worker. onTurn plays the agent in turn
// n (from 1); setStep changes the work item.
func runOneShotWorker(t *testing.T, env map[string]string, onTurn func(n int, setStep func(string), w http.ResponseWriter, r *http.Request)) (w oneShotWorker, code int, stdout, logs string) {
	t.Helper()
	w.dir = t.TempDir()
	setStep := func(s string) {
		if err := os.WriteFile(filepath.Join(w.dir, "step"), []byte(s), 0o600); err != nil {
			t.Error(err)
		}
	}
	setStep("stp_df_in_progress")
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []struct {
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		mu.Lock()
		w.prompts = append(w.prompts, req.Messages[len(req.Messages)-1].Content)
		n := len(w.prompts)
		mu.Unlock()
		rw.Header().Set("Content-Type", "application/json")
		onTurn(n, setStep, rw, r)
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
		"FAKE_DIR":                     w.dir,
		"FLOW_WORK_ITEM_ID":            "wi_1",
		"ADJUTANT_FLOW_BIN":            filepath.Join(w.dir, "flow"),
		"ADJUTANT_FLOW_RETRY_ATTEMPTS": "3",
		"ADJUTANT_FLOW_RETRY_INTERVAL": "10ms",
		"ADJUTANT_WORKER_TIMEOUT":      "30s",
		"ADJUTANT_WORKER_TASK_WAIT":    "20s",
		"ADJUTANT_DRAIN_SOCKET":        "",
		"ADJUTANT_PROMPT_DONE_HOOK":    filepath.Join(w.dir, "hook"),
		"ADJUTANT_OPENAI_BASE_URL":     srv.URL,
		"ADJUTANT_OPENAI_MODEL":        "m",
		"ADJUTANT_LLM_MAX_RETRIES":     "0",
		"ADJUTANT_WORKSPACE":           filepath.Join(w.dir, "workspace"),
		"ADJUTANT_STATE_DIR":           filepath.Join(w.dir, "state"),
		"ADJUTANT_GIT_REPO":            "",
		"ADJUTANT_BOOTSTRAP_FILE":      "",
		"HIVE_URL":                     "",
	} {
		t.Setenv(k, v)
	}
	for k, v := range env {
		t.Setenv(k, v)
	}
	var out, logBuf bytes.Buffer
	log.SetOutput(&logBuf)
	defer log.SetOutput(os.Stderr)
	code = run([]string{"--prompt-file", "-"}, strings.NewReader("Do the work."), &out)
	return w, code, strings.TrimSpace(out.String()), strings.TrimSpace(logBuf.String())
}

func TestOneShotWorkerExitsOnlyAfterHandIn(t *testing.T) {
	handInOn := func(turn int) func(int, func(string), http.ResponseWriter, *http.Request) {
		return func(n int, setStep func(string), _ http.ResponseWriter, _ *http.Request) {
			if n == turn {
				setStep("stp_df_local_review")
			}
		}
	}
	const handedIn = "handed in (step stp_df_in_progress -> stp_df_local_review); exiting"
	for _, tc := range []struct {
		name    string
		env     map[string]string
		onTurn  func(int, func(string), http.ResponseWriter, *http.Request)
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
		{"shutdown", nil, func(_ int, _ func(string), _ http.ResponseWriter, r *http.Request) {
			_ = syscall.Kill(os.Getpid(), syscall.SIGTERM)
			<-r.Context().Done()
		}, 0, 1, "cancelled", "shutdown signal received"},
		{"shared timeout", map[string]string{"ADJUTANT_WORKER_TIMEOUT": "1s"}, func(n int, _ func(string), _ http.ResponseWriter, r *http.Request) {
			if n == 2 {
				select {
				case <-r.Context().Done():
				case <-time.After(10 * time.Second):
				}
			}
		}, 1, 2, "ok timeout", "worker timeout (1s) exceeded"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, code, stdout, logs := runOneShotWorker(t, tc.env, tc.onTurn)
			if code != tc.code || len(w.prompts) != tc.turns {
				t.Fatalf("exit code %d after %d turns, want %d after %d; log:\n%s", code, len(w.prompts), tc.code, tc.turns, logs)
			}
			if last := logs[strings.LastIndexByte(logs, '\n')+1:]; !strings.Contains(last, tc.lastLog) {
				t.Errorf("last log line %q, want %q", last, tc.lastLog)
			}
			hooks, _ := os.ReadFile(filepath.Join(w.dir, "hook.log"))
			if got := strings.Join(strings.Fields(string(hooks)), " "); got != tc.hooks {
				t.Errorf("hooks %q, want %q", got, tc.hooks)
			}
			if tc.turns > 1 && !strings.Contains(w.prompts[1], "reminder 1 of 5") {
				t.Errorf("second prompt %q", w.prompts[1])
			}
			if strings.HasPrefix(tc.hooks, "ok") && !strings.HasSuffix(tc.hooks, "timeout") && stdout != fmt.Sprintf("answer %d", tc.turns) {
				t.Errorf("stdout %q", stdout)
			}
		})
	}
}

func TestOneShotWorkerWaitsForBackgroundJob(t *testing.T) {
	w, code, _, logs := runOneShotWorker(t, nil, func(n int, setStep func(string), _ http.ResponseWriter, _ *http.Request) {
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
