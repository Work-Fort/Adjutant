// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// fakeFollowSharkfin logs its calls to $FAKE_SF_LOG. Its watch prints the
// messages that appear in $FAKE_SF_MSGS until it is stopped.
const fakeFollowSharkfin = `#!/usr/bin/env bash
echo "$*" >> "$FAKE_SF_LOG"
if [ "$1" = watch ]; then
  echo $$ > "$FAKE_SF_LOG.pid"
  pwd > "$FAKE_SF_LOG.pwd"
  while :; do
    if [ -f "$FAKE_SF_MSGS" ]; then cat "$FAKE_SF_MSGS"; rm -f "$FAKE_SF_MSGS"; fi
    sleep 0.05
  done
fi
`

// Messages for the worker combine-dev on work item wi_1: the ones with seq
// 11, 12, 15 and 17 are for it; 12 names only another work item and is marked.
const followMessages = `{"id":101,"seq":11,"channel":"adjutant","channel_type":"channel","from":"adjutant-lead","from_type":"user","body":"@combine-dev what is the status of wi_1?","sent_at":"2026-12-16T10:00:00Z"}
{"id":102,"seq":12,"channel":"adjutant","channel_type":"channel","from":"adjutant-lead","from_type":"user","body":"@combine-dev OTHER-ITEM please look at wi_other","sent_at":"2026-12-16T10:00:01Z"}
{"id":103,"seq":13,"channel":"adjutant","channel_type":"channel","from":"adjutant-lead","from_type":"user","body":"SKIP-NO-MENTION hello all","sent_at":"2026-12-16T10:00:02Z"}
{"id":104,"seq":14,"channel":"adjutant","channel_type":"channel","from":"combine-dev","from_type":"agent","body":"@combine-dev SKIP-OWN note to self","sent_at":"2026-12-16T10:00:03Z"}
{"id":105,"seq":15,"channel":"dm-lead-dev","channel_type":"dm","from":"kaz","from_type":"user","body":"can you check the build?","sent_at":"2026-12-16T10:00:04Z"}
{"id":106,"seq":16,"channel":"combine","channel_type":"channel","from":"kaz","from_type":"user","body":"@combine SKIP-ROLE-HANDLE ping @combine-devs","sent_at":"2026-12-16T10:00:05Z"}
{"id":107,"seq":17,"channel":"adjutant","channel_type":"channel","from":"adjutant-lead","from_type":"user","body":"@combine-dev compare wi_other with wi_1","sent_at":"2026-12-16T10:00:06Z"}
`

// fresh gives every sent_at in msgs the current time, so that the follower
// does not skip them as sent before it started.
func fresh(msgs string) string {
	return sentAtRe.ReplaceAllLiteralString(msgs, `"sent_at":"`+time.Now().UTC().Format(time.RFC3339)+`"`)
}

var sentAtRe = regexp.MustCompile(`"sent_at":"[^"]*"`)

type follow struct {
	dir, sfLog, msgs string
	env              map[string]string
}

func newFollow(t *testing.T, extraEnv map[string]string) follow {
	t.Helper()
	f := follow{dir: t.TempDir()}
	f.sfLog = filepath.Join(f.dir, "sharkfin.log")
	f.msgs = filepath.Join(f.dir, "msgs")
	bin := filepath.Join(f.dir, "sharkfin")
	if err := os.WriteFile(bin, []byte(fakeFollowSharkfin), 0o755); err != nil {
		t.Fatal(err)
	}
	f.env = map[string]string{
		"ADJUTANT_SHARKFIN_BIN":    bin,
		"ADJUTANT_SHARKFIN_HANDLE": "",
		"SHARKFIN_IDENTITY":        "combine-dev",
		"FAKE_SF_LOG":              f.sfLog,
		"FAKE_SF_MSGS":             f.msgs,
	}
	for k, v := range extraEnv {
		f.env[k] = v
	}
	return f
}

// send has the fake watch print body, and waits until it has.
func (f follow) send(t *testing.T, body string) {
	t.Helper()
	tmp := f.msgs + ".tmp"
	if err := os.WriteFile(tmp, []byte(fresh(body)), 0o644); err != nil {
		t.Error(err)
		return
	}
	if err := os.Rename(tmp, f.msgs); err != nil {
		t.Error(err)
	}
	time.Sleep(500 * time.Millisecond)
}

func (f follow) assertStopped(t *testing.T) {
	t.Helper()
	data, err := os.ReadFile(f.sfLog + ".pid")
	if err != nil {
		t.Fatalf("the follower never ran sharkfin watch: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
		_ = syscall.Kill(pid, syscall.SIGKILL)
		t.Fatalf("sharkfin watch (pid %d) still runs after the worker exited (kill -0: %v)", pid, err)
	}
}

func assertRouted(t *testing.T, prompt string) {
	t.Helper()
	for _, want := range []string{"#adjutant#11", "status of wi_1", "dm:dm-lead-dev#15", "check the build", "#adjutant#17", "from kaz (user)", "#adjutant#12", "OTHER-ITEM please look at wi_other",
		"This message names wi_other, not your work item wi_1."} {
		if !strings.Contains(prompt, want) {
			t.Errorf("prompt lacks %q:\n%s", want, prompt)
		}
	}
	if n := strings.Count(prompt, "not your work item"); n != 1 {
		t.Errorf("%d marked messages, want only #adjutant#12:\n%s", n, prompt)
	}
	for _, unwanted := range []string{"SKIP-", "#adjutant#13", "#adjutant#14", "#combine#16"} {
		if strings.Contains(prompt, unwanted) {
			t.Errorf("prompt has %q:\n%s", unwanted, prompt)
		}
	}
}

func TestWorkerFollowerDrainsMidTurnMentionsBeforeExit(t *testing.T) {
	const later = `{"id":120,"seq":30,"channel":"adjutant","channel_type":"channel","from":"adjutant-lead","from_type":"user","body":"@combine-dev one more thing","sent_at":"2026-12-16T10:01:00Z"}` + "\n"
	f := newFollow(t, map[string]string{"ADJUTANT_SHARKFIN_HANDLE": "combine"})
	w, code, _, logs := runItemWorker(t, f.env, func(n int, setStep func(string), _ http.ResponseWriter, _ *http.Request) {
		switch n {
		case 1:
			f.send(t, followMessages)
			setStep("stp_df_local_review")
		case 2:
			f.send(t, later)
		}
	})
	if code != 0 || !strings.Contains(lastLine(logs), handedIn) {
		t.Fatalf("exit code %d; log:\n%s", code, logs)
	}
	if len(w.prompts) != 3 {
		t.Fatalf("got %d prompts, want 3:\n%s", len(w.prompts), strings.Join(w.prompts, "\n---\n"))
	}
	if !strings.Contains(w.prompts[0], "Your Sharkfin identity is @combine-dev") || strings.Contains(w.prompts[0], "#adjutant#11") {
		t.Errorf("first prompt:\n%s", w.prompts[0])
	}
	assertRouted(t, w.prompts[1])
	if !strings.Contains(w.prompts[1], "already handed in") {
		t.Errorf("the prompt does not say the item is handed in:\n%s", w.prompts[1])
	}
	if !strings.Contains(w.prompts[2], "#adjutant#30") || strings.Contains(w.prompts[2], "#adjutant#11") {
		t.Errorf("the third prompt should have only the newer message:\n%s", w.prompts[2])
	}
	calls := readFile(t, f.sfLog)
	if !strings.Contains(calls, "watch --no-state --format json\n") {
		t.Errorf("the follower did not watch with its own cursor:\n%s", calls)
	}
	if strings.Contains(calls, "handle") || strings.Contains(calls, "--state-file") {
		t.Errorf("a worker must not claim a handle or use the watch state:\n%s", calls)
	}
	f.assertStopped(t)
}

func TestWorkerFollowerDeliversMentionAfterTurn(t *testing.T) {
	f := newFollow(t, nil)
	w, code, _, logs := runItemWorker(t, f.env, func(n int, setStep func(string), _ http.ResponseWriter, _ *http.Request) {
		if n == 1 {
			f.send(t, followMessages)
		} else {
			setStep("stp_df_local_review")
		}
	})
	if code != 0 || !strings.Contains(lastLine(logs), handedIn) {
		t.Fatalf("exit code %d; log:\n%s", code, logs)
	}
	if len(w.prompts) != 2 {
		t.Fatalf("got %d prompts, want 2", len(w.prompts))
	}
	assertRouted(t, w.prompts[1])
	if strings.Contains(w.prompts[1], "already handed in") || !strings.Contains(w.prompts[1], "still in progress") {
		t.Errorf("the messages should come with the reminder to go on:\n%s", w.prompts[1])
	}
	f.assertStopped(t)
}

func TestWorkerWithoutSharkfinIdentityHasNoFollower(t *testing.T) {
	f := newFollow(t, map[string]string{"SHARKFIN_IDENTITY": ""})
	w, code, _, logs := runItemWorker(t, f.env, func(n int, setStep func(string), _ http.ResponseWriter, _ *http.Request) {
		f.send(t, followMessages)
		setStep("stp_df_local_review")
	})
	if code != 0 || len(w.prompts) != 1 || strings.Contains(w.prompts[0], "Sharkfin identity") {
		t.Fatalf("exit code %d, %d prompts; log:\n%s", code, len(w.prompts), logs)
	}
	if calls := readFile(t, f.sfLog); strings.Contains(calls, "watch") {
		t.Fatalf("no identity, yet sharkfin watch ran:\n%s", calls)
	}
	if !strings.Contains(logs, "no Sharkfin identity found") {
		t.Errorf("not logged:\n%s", logs)
	}
}

func TestWorkerFollowerUsesWorkspaceIdentity(t *testing.T) {
	workspace := t.TempDir()
	if err := os.MkdirAll(filepath.Join(workspace, ".sharkfin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workspace, ".sharkfin", "config.yaml"), []byte("identity: combine-dev\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	f := newFollow(t, map[string]string{"SHARKFIN_IDENTITY": "", "ADJUTANT_WORKSPACE": workspace})
	w, code, _, logs := runItemWorker(t, f.env, func(n int, setStep func(string), _ http.ResponseWriter, _ *http.Request) {
		if n == 1 {
			f.send(t, followMessages)
			setStep("stp_df_local_review")
		}
	})
	if code != 0 || !strings.Contains(lastLine(logs), handedIn) {
		t.Fatalf("exit code %d; log:\n%s", code, logs)
	}
	if len(w.prompts) != 2 || !strings.Contains(w.prompts[0], "Your Sharkfin identity is @combine-dev") {
		t.Fatalf("want 2 prompts naming @combine-dev, got %d:\n%s", len(w.prompts), strings.Join(w.prompts, "\n---\n"))
	}
	assertRouted(t, w.prompts[1])
	got := strings.TrimSpace(readFile(t, f.sfLog+".pwd"))
	g, _ := filepath.EvalSymlinks(got)
	if want, _ := filepath.EvalSymlinks(workspace); g != want {
		t.Errorf("sharkfin watch ran in %q, want the workspace %q", got, workspace)
	}
	f.assertStopped(t)
}

// A hand-in while messages wait is refused with the messages; run again after
// them, it goes ahead.
func TestWorkerHoldsHandInForWaitingMessages(t *testing.T) {
	f := newFollow(t, nil)
	const handIn = `cd "$FAKE_DIR" && ./flow items transition wi_1 --transition trn_df_review && echo stp_df_local_review > step`
	w, code, _, logs := runItemWorker(t, f.env, func(n int, _ func(string), rw http.ResponseWriter, _ *http.Request) {
		if n > 2 {
			return
		}
		if n == 1 {
			f.send(t, followMessages)
		}
		args, _ := json.Marshal(map[string]string{"command": handIn})
		call, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"message": map[string]any{
			"role": "assistant", "tool_calls": []any{map[string]any{"id": fmt.Sprintf("c%d", n), "type": "function",
				"function": map[string]string{"name": "bash", "arguments": string(args)}}}}}}})
		rw.Header().Set(answeredHeader, "1")
		_, _ = rw.Write(call)
	})
	if code != 0 || !strings.Contains(lastLine(logs), handedIn) {
		t.Fatalf("exit code %d; log:\n%s", code, logs)
	}
	if len(w.prompts) != 3 {
		t.Fatalf("got %d requests, want 3:\n%s", len(w.prompts), strings.Join(w.prompts, "\n---\n"))
	}
	// The result of the first hand-in is the refusal with the messages.
	assertRouted(t, w.prompts[1])
	if !strings.Contains(w.prompts[1], "held this hand-in") || !strings.Contains(w.prompts[1], "run the hand-in command again") {
		t.Errorf("the first hand-in was not held:\n%s", w.prompts[1])
	}
	if strings.Contains(w.prompts[2], "held this hand-in") {
		t.Errorf("the second hand-in was held:\n%s", w.prompts[2])
	}
	if !strings.Contains(logs, "holding the hand-in: 4 Sharkfin message(s) to answer first (1/3)") || strings.Contains(logs, "check the build") {
		t.Errorf("log:\n%s", logs)
	}
	f.assertStopped(t)
}
