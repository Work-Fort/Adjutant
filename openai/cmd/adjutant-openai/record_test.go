// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Work-Fort/Adjutant/openai/internal/workrecord"
)

const recordPrefix = "adjutant-openai: worker: record: "

// recordLines returns the lines of the record in a log.
func recordLines(logs string) []string {
	var out []string
	for _, l := range strings.Split(logs, "\n") {
		if _, text, ok := strings.Cut(l, recordPrefix); ok {
			out = append(out, text)
		}
	}
	return out
}

// requireRecord checks that the end part was printed once, before the last line.
func requireRecord(t *testing.T, logs string) {
	t.Helper()
	if strings.Count(logs, workrecord.StartLine) != 1 || strings.Count(logs, workrecord.EndLine) != 1 || strings.Contains(lastLine(logs), recordPrefix) {
		t.Fatalf("want one record before the last line; log:\n%s", logs)
	}
}

func requireLines(t *testing.T, got []string, want ...string) {
	t.Helper()
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("got\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// answer sends a response with a text and bash calls, instead of the harness.
func answer(w http.ResponseWriter, text string, commands ...string) {
	type function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	}
	type toolCall struct {
		ID       string   `json:"id"`
		Type     string   `json:"type"`
		Function function `json:"function"`
	}
	var calls []toolCall
	for i, c := range commands {
		args, _ := json.Marshal(map[string]string{"command": c})
		calls = append(calls, toolCall{fmt.Sprintf("c%d", i), "function", function{"bash", string(args)}})
	}
	body, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{
		"message": map[string]any{"role": "assistant", "content": text, "tool_calls": calls}}}})
	w.Header().Set("Content-Length", fmt.Sprint(len(body))) // drops the harness's answer
	_, _ = w.Write(body)
}

// fakeGit puts a git on the PATH of the bash tool that only answers a push.
func fakeGit(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	script := `#!/usr/bin/env bash
[ "$1" = push ] || exit 1
case "$*" in
  *refused*) printf 'To x\n ! [rejected]        refused -> refused (fetch first)\n'; echo "error: failed to push some refs to 'https://me:pass-in-url@x'"; exit 1 ;;
  *hang*) touch "$FAKE_DIR/hanging"; sleep 30 ;;
esac
printf 'To x\n   1111111..2222222  feat/a -> feat/a\n'
`
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return "PATH=" + dir + ":$PATH; "
}

func TestWorkerPrintsRecord(t *testing.T) {
	git := fakeGit(t)
	_, code, _, logs := runItemWorker(t, map[string]string{"TEST_RECORD_PASSWORD": "pass-in-env"}, func(n int, setStep func(string), w http.ResponseWriter, _ *http.Request) {
		switch n {
		case 1:
			answer(w, "Working on it.",
				git+"git push origin feat/a",
				git+"git push origin refused 2>&1 | cat",
				"echo SECRET-OUTPUT pass-in-env; exit 3",
				"while true; do sleep 1; done",
				"true")
		case 2:
			setStep("stp_df_local_review")
			answer(w, "Done, with pass-in-env.\nBye.")
		}
	})
	if code != 0 {
		t.Fatalf("exit code %d; log:\n%s", code, logs)
	}
	requireRecord(t, logs)
	requireLines(t, recordLines(logs),
		"git push accepted: branch feat/a, commit 2222222",
		"git push refused: branch refused, commit unknown",
		"git: ! [rejected]        refused -> refused (fetch first)",
		"git: error: failed to push some refs to 'https://[redacted]@x'",
		"command failed, exit code 3: echo SECRET-OUTPUT [redacted]; exit 3",
		"command failed, exit code unknown: while true; do sleep 1; done",
		workrecord.StartLine, "final message:", "| Done, with [redacted].", "| Bye.", workrecord.EndLine)
	if strings.Contains(logs, "pass-in-") {
		t.Errorf("secret in the log:\n%s", logs)
	}
}

// Background jobs are commands of the agent, too.
func TestWorkerRecordHasBackgroundJobs(t *testing.T) {
	git := fakeGit(t)
	_, code, _, logs := runItemWorker(t, nil, func(n int, setStep func(string), _ http.ResponseWriter, _ *http.Request) {
		if n > 1 {
			setStep("stp_df_local_review")
		} else if code, _, errOut := bg("--", git+"git push origin feat/a; exit 4"); code != 0 {
			t.Errorf("adjutant bg: %s", errOut)
		}
	})
	if code != 0 {
		t.Fatalf("exit code %d; log:\n%s", code, logs)
	}
	lines := recordLines(logs)
	if len(lines) < 3 || lines[0] != "git push accepted: branch feat/a, commit 2222222" || !strings.HasPrefix(lines[1], "command failed, exit code 4: PATH=") {
		t.Errorf("log:\n%s", logs)
	}
}

func TestWorkerRecordOnSIGTERMInACommand(t *testing.T) {
	git := fakeGit(t)
	_, code, _, logs := runItemWorker(t, nil, func(_ int, _ func(string), w http.ResponseWriter, _ *http.Request) {
		hanging := filepath.Join(os.Getenv("FAKE_DIR"), "hanging")
		go func() {
			for range 200 {
				if _, err := os.Stat(hanging); err == nil {
					break
				}
				time.Sleep(50 * time.Millisecond)
			}
			_ = syscall.Kill(os.Getpid(), syscall.SIGTERM)
		}()
		answer(w, "Pushing now.", git+"git push origin hang")
	})
	if code != 0 || !strings.Contains(lastLine(logs), "stopped by a shutdown signal") {
		t.Fatalf("exit code %d; log:\n%s", code, logs)
	}
	requireRecord(t, logs)
	requireLines(t, recordLines(logs),
		"git push, result unknown (it had not ended): branch hang, commit unknown",
		workrecord.StartLine,
		"no final message; the last text the agent wrote (unfinished):", "| Pushing now.",
		workrecord.EndLine)
}

// A background job that does not react must not delay the record.
func TestWorkerRecordOnSIGTERMIsQuick(t *testing.T) {
	var signalled time.Time
	printed := make(chan time.Time, 1)
	saved := redactRecord
	redactRecord = func(s string) string { // runs while the record is printed
		if s == "Waiting." {
			select {
			case printed <- time.Now():
			default:
			}
		}
		return s
	}
	defer func() { redactRecord = saved }()
	_, code, _, logs := runItemWorker(t, nil, func(_ int, _ func(string), w http.ResponseWriter, r *http.Request) {
		if signalled.IsZero() {
			answer(w, "Waiting.", "true")
			signalled = time.Now()
			return
		}
		signalled = time.Now()
		_ = syscall.Kill(os.Getpid(), syscall.SIGTERM)
		<-r.Context().Done()
	})
	if code != 0 {
		t.Fatalf("exit code %d; log:\n%s", code, logs)
	}
	requireRecord(t, logs)
	if d := (<-printed).Sub(signalled); d > time.Second {
		t.Errorf("printed %s after the signal", d)
	}
}

// Flow keeps everything a worker prints, so no output may have what the agent
// wrote without the filter.
func TestWorkerOutputHasNoSecrets(t *testing.T) {
	const secret = "Xq7Lm2Rt9Kp4Wz8Nc3"
	for _, on := range []string{"1", "0"} {
		for name, last := range map[string]func(setStep func(string), w http.ResponseWriter){
			"handed in": func(setStep func(string), w http.ResponseWriter) {
				setStep("stp_df_local_review")
				answer(w, "Done. **Token:** "+secret)
			},
			"provider error": func(_ func(string), w http.ResponseWriter) {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = fmt.Fprintf(w, `{"error":{"message":"invalid message: the password is %s"}}`, secret)
			},
		} {
			for _, args := range [][]string{nil, {"--prompt-file", "-"}} {
				_, code, stdout, logs := runWorkerArgs(t, args, map[string]string{"ADJUTANT_WORKER_RECORD": on}, func(n int, setStep func(string), w http.ResponseWriter, _ *http.Request) {
					if n == 1 {
						if code, _, errOut := bg("--name", secret, "--", "true"); code != 0 {
							t.Errorf("adjutant bg: %s", errOut)
						}
						answer(w, "The password is "+secret, "echo "+secret+" | docker login --password-stdin; tr a-z A-Z <<< x; printf '"+secret[:9]+"'; echo '"+secret[9:]+"'; exit 1")
						return
					}
					last(setStep, w)
				})
				if wantCode := map[string]int{"handed in": 0, "provider error": 1}[name]; code != wantCode {
					t.Errorf("%s: exit code %d", name, code)
				}
				if stdout != "" {
					t.Errorf("%s, record %s: stdout %q", name, on, stdout)
				}
				if strings.Contains(logs, secret) || !strings.Contains(logs, "jobs: started ") {
					t.Errorf("%s, record %s: log:\n%s", name, on, logs)
				}
				if said := strings.Contains(logs, workrecord.StartLine); said != (on == "1") {
					t.Errorf("%s, record %s: log:\n%s", name, on, logs)
				}
			}
		}
	}
}

func TestWorkerRecordCanBeTurnedOff(t *testing.T) {
	_, code, _, logs := runItemWorker(t, map[string]string{"ADJUTANT_WORKER_RECORD": "0"}, func(n int, setStep func(string), w http.ResponseWriter, _ *http.Request) {
		if n == 1 {
			answer(w, "", "false")
			return
		}
		setStep("stp_df_local_review")
	})
	if code != 0 || strings.Contains(logs, "record") {
		t.Fatalf("exit code %d; log:\n%s", code, logs)
	}
}

func TestWorkerRecordFailureKeepsExitCode(t *testing.T) {
	saved := redactRecord
	redactRecord = func(string) string { panic("boom") }
	defer func() { redactRecord = saved }()
	for wantCode, onTurn := range map[int]onTurnFunc{
		0:  handInOn(1),
		77: failOn(1, 401, `{"error":{"message":"no"}}`, false),
	} {
		_, code, _, logs := runItemWorker(t, nil, onTurn)
		if code != wantCode || strings.Contains(logs, "boom") || strings.Contains(lastLine(logs), recordPrefix) {
			t.Errorf("exit code %d, want %d; log:\n%s", code, wantCode, logs)
		}
		if wantCode == 0 && !strings.Contains(logs, recordPrefix+"the record could not be written") {
			t.Errorf("log:\n%s", logs)
		}
	}
}

// The bash tool can cut its output in the middle of a secret.
func TestCutLinesAreNotUsed(t *testing.T) {
	for _, mark := range []string{"\n... [truncated 12 bytes] ...\n", "\n[... 12 bytes dropped, log limit reached ...]\n"} {
		if got := wholeLines("a\nremote: hal" + mark + "f secret\nb"); got != "a\n\nb" {
			t.Errorf("%q", got)
		}
	}
	record := workrecord.New(workrecord.Options{})
	o := recordObserver{ctx: context.Background(), record: record}
	o.CommandStarted("x")
	o.CommandEnded("exit_code: 0\n") // prints nothing
}
