// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	warningNoGit = "About 1 minute left before this worker is stopped. Deliver your work now, the way the work item says: everything left in this VM is lost. Hand in only if the work is done."
	wrapupNoGit  = "Time is up. Deliver what you have now, the way the work item says, and say in one or two sentences what is left. Do not hand in."
)

// writerEnv is the environment of a worker on a template without git, plus
// extra.
func writerEnv(extra map[string]string) map[string]string {
	env := map[string]string{
		"FLOW_WORKING_STEP":       "stp_tw_in_progress",
		"FLOW_HAND_IN_TRANSITION": " trn_tw_hand_in ",
		"FLOW_WORKER_OUTPUT":      "none",
	}
	for k, v := range extra {
		env[k] = v
	}
	return env
}

func requireNoGitWords(t *testing.T, texts ...string) {
	t.Helper()
	for _, text := range texts {
		for _, bad := range []string{"trn_df_review", "combine_branch", "publish_gate", "push", "branch", "ommit", "Combine", "mise run"} {
			if strings.Contains(text, bad) {
				t.Errorf("the text has %q:\n%s", bad, text)
			}
		}
	}
}

var badTemplates = map[string]map[string]string{
	"must be git or none":                    {"FLOW_WORKER_OUTPUT": "files"},
	"requires FLOW_HAND_IN_TRANSITION":       {"FLOW_WORKER_OUTPUT": "none"},
	"config error: FLOW_WORKING_STEP=":       {"FLOW_WORKING_STEP": "stp x"},
	"config error: FLOW_HAND_IN_TRANSITION=": {"FLOW_HAND_IN_TRANSITION": "trn_x;true"},
}

// atStep has the item start at another step than the dual-forge working step.
func atStep(first string) map[string]string {
	return map[string]string{"FAKE_FIRST_STEP": first}
}

func TestWorkerWithoutGit(t *testing.T) {
	w, code, _, logs := runItemWorker(t, writerEnv(atStep("stp_tw_in_progress")), func(n int, setStep func(string), _ http.ResponseWriter, _ *http.Request) {
		if n == 2 {
			setStep("stp_tw_review")
		}
	})
	if code != 0 || len(w.prompts) != 2 || !strings.Contains(lastLine(logs), "handed in (step stp_tw_in_progress -> stp_tw_review); exiting") {
		t.Fatalf("exit code %d after %d turns; log:\n%s", code, len(w.prompts), logs)
	}
	requireNoGitWords(t, w.systems[0], w.prompts[0], w.prompts[1])
	if want := "\n\n" + workerBootstrapPromptNoGit; !strings.HasSuffix(w.systems[0], want) {
		t.Errorf("system prompt %q", w.systems[0])
	}
	for _, want := range []string{"Build the widget.", "There is no git repository for this item.", "flow items transition wi_1 --transition trn_tw_hand_in`"} {
		if !strings.Contains(w.prompts[0], want) {
			t.Errorf("prompt lacks %q:\n%s", want, w.prompts[0])
		}
	}
	if !strings.Contains(w.prompts[1], "reminder 1 of 5") || !strings.Contains(w.prompts[1], "--transition trn_tw_hand_in`") {
		t.Errorf("reminder: %s", w.prompts[1])
	}
}

// The item reaches the working step only after the worker has started.
func TestWorkerStartedBeforeTheWorkingStep(t *testing.T) {
	w, code, _, logs := runItemWorker(t, writerEnv(atStep("stp_tw_triage")), func(n int, setStep func(string), _ http.ResponseWriter, _ *http.Request) {
		if n == 1 {
			setStep("stp_tw_in_progress")
		} else {
			setStep("stp_tw_review")
		}
	})
	if code != 0 || len(w.prompts) != 2 || !strings.Contains(lastLine(logs), "handed in (step stp_tw_triage -> stp_tw_review); exiting") {
		t.Fatalf("exit code %d after %d turns; log:\n%s", code, len(w.prompts), logs)
	}
}

func TestWorkerTimeLimitWithoutGit(t *testing.T) {
	work, bare := gitWorkspace(t)
	writeFile(t, work, "a.txt", "changed\n")
	env := writerEnv(atStep("stp_tw_in_progress"))
	env["ADJUTANT_WORKER_TIMEOUT"], env["ADJUTANT_WORKER_WRAPUP"], env["ADJUTANT_WORKSPACE"] = "6s", "2s", work
	limits := fakeWorkerLimits(t)
	w, code, _, logs := runItemWorker(t, env, func(n int, _ func(string), rw http.ResponseWriter, r *http.Request) {
		if n == 1 {
			limits.warn()
			toolCall(rw)
			return
		}
		if n == 2 {
			limits.end()
		}
		waitCancel(r)
	})
	if code != 1 || len(w.prompts) != 3 || !strings.HasPrefix(w.prompts[1], warningNoGit+" Finish by ") || w.prompts[2] != wrapupNoGit {
		t.Fatalf("exit code %d, prompts %q; log:\n%s", code, w.prompts, logs)
	}
	if strings.Contains(logs, "wip ") || strings.Contains(logs, "No git push") {
		t.Errorf("log:\n%s", logs)
	}
	if out := gitRun(t, bare, "branch", "--list", "wip/*"); out != "" {
		t.Errorf("pushed: %s", out)
	}
}

// Only the configured transition is held while messages wait.
func TestWorkerHoldsConfiguredHandIn(t *testing.T) {
	f := newFollow(t, writerEnv(atStep("stp_tw_in_progress")))
	commands := []string{
		`cd "$FAKE_DIR" && ./flow items transition wi_1 --transition trn_df_review`,
		`cd "$FAKE_DIR" && ./flow items transition wi_1 --transition trn_tw_hand_in && echo stp_tw_review > step`,
		`cd "$FAKE_DIR" && ./flow items transition wi_1 --transition trn_tw_hand_in && echo stp_tw_review > step`,
	}
	w, code, _, logs := runItemWorker(t, f.env, func(n int, _ func(string), rw http.ResponseWriter, _ *http.Request) {
		if n > len(commands) {
			return
		}
		if n == 1 {
			f.send(t, followMessages)
		}
		args, _ := json.Marshal(map[string]string{"command": commands[n-1]})
		call, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"message": map[string]any{
			"role": "assistant", "tool_calls": []any{map[string]any{"id": fmt.Sprintf("c%d", n), "type": "function",
				"function": map[string]string{"name": "bash", "arguments": string(args)}}}}}}})
		rw.Header().Set(answeredHeader, "1")
		_, _ = rw.Write(call)
	})
	if code != 0 || len(w.prompts) != 4 {
		t.Fatalf("exit code %d after %d requests; log:\n%s", code, len(w.prompts), logs)
	}
	for i, held := range []bool{false, true, false} {
		if got := strings.Contains(w.prompts[i+1], "held this hand-in"); got != held {
			t.Errorf("command %d held: %v, want %v:\n%s", i+1, got, held, w.prompts[i+1])
		}
	}
	if strings.Contains(logs, "hand-in command: cd \"$FAKE_DIR\" && ./flow items transition wi_1 --transition trn_df_review") || !strings.Contains(logs, "hand-in command: cd ") {
		t.Errorf("record:\n%s", logs)
	}
	f.assertStopped(t)
}

func TestWorkerTemplateErrorsExitTwo(t *testing.T) {
	for want, env := range badTemplates {
		for _, args := range [][]string{nil, {"--prompt-file", "-"}} {
			w, code, _, logs := runWorkerArgs(t, args, env, handInOn(1))
			if code != 2 || len(w.prompts) != 0 || !strings.Contains(logs, want) {
				t.Errorf("%s %v: exit code %d after %d turns; log:\n%s", want, args, code, len(w.prompts), logs)
			}
		}
	}
}

func TestWorkerBootstrapPromptNoGitIsTheACPOne(t *testing.T) {
	acp, err := os.ReadFile(filepath.Join("..", "..", "..", "acp", "cmd", "adjutant-acp", "main.go"))
	if err != nil {
		t.Skip("the acp module is not here")
	}
	if !strings.Contains(string(acp), "`"+workerBootstrapPromptNoGit+"`") {
		t.Error("the worker bootstrap prompts differ")
	}
}
