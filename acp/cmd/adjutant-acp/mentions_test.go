// SPDX-License-Identifier: Apache-2.0

package main

import (
	"errors"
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

// Messages for the worker combine-dev on work item wi_e2e: the ones with seq
// 11, 12, 15 and 17 are for it; 12 names only another work item and is marked.
const followMessages = `{"id":101,"seq":11,"channel":"adjutant","channel_type":"channel","from":"adjutant-lead","from_type":"user","body":"@combine-dev what is the status of wi_e2e?","sent_at":"2026-12-16T10:00:00Z"}
{"id":102,"seq":12,"channel":"adjutant","channel_type":"channel","from":"adjutant-lead","from_type":"user","body":"@combine-dev OTHER-ITEM please look at wi_other","sent_at":"2026-12-16T10:00:01Z"}
{"id":103,"seq":13,"channel":"adjutant","channel_type":"channel","from":"adjutant-lead","from_type":"user","body":"SKIP-NO-MENTION hello all","sent_at":"2026-12-16T10:00:02Z"}
{"id":104,"seq":14,"channel":"adjutant","channel_type":"channel","from":"combine-dev","from_type":"agent","body":"@combine-dev SKIP-OWN note to self","sent_at":"2026-12-16T10:00:03Z"}
{"id":105,"seq":15,"channel":"dm-lead-dev","channel_type":"dm","from":"kaz","from_type":"user","body":"can you check the build?","sent_at":"2026-12-16T10:00:04Z"}
{"id":106,"seq":16,"channel":"combine","channel_type":"channel","from":"kaz","from_type":"user","body":"@combine SKIP-ROLE-HANDLE ping @combine-devs","sent_at":"2026-12-16T10:00:05Z"}
{"id":107,"seq":17,"channel":"adjutant","channel_type":"channel","from":"adjutant-lead","from_type":"user","body":"@combine-dev compare wi_other with wi_e2e","sent_at":"2026-12-16T10:00:06Z"}
`

// fresh gives every sent_at in msgs the current time, so that the follower
// does not skip them as sent before it started.
func fresh(msgs string) string {
	return sentAtRe.ReplaceAllLiteralString(msgs, `"sent_at":"`+time.Now().UTC().Format(time.RFC3339)+`"`)
}

var sentAtRe = regexp.MustCompile(`"sent_at":"[^"]*"`)

type followHarness struct {
	workerHarness
	sfLog string
}

func newFollowHarness(t *testing.T, mode string, extraEnv map[string]string) followHarness {
	t.Helper()
	dir := t.TempDir()
	write := func(name, body string, perm os.FileMode) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), perm); err != nil {
			t.Fatal(err)
		}
		return p
	}
	env := map[string]string{
		"ADJUTANT_SHARKFIN_BIN": write("sharkfin", fakeFollowSharkfin, 0o755),
		"SHARKFIN_IDENTITY":     "combine-dev",
		"FAKE_SF_LOG":           filepath.Join(dir, "sharkfin.log"),
		"FAKE_SF_MSGS":          filepath.Join(dir, "msgs"),
		"FAKE_SF_SEND":          write("send1", fresh(followMessages), 0o644),
		"FAKE_SF_SEND2":         "",
	}
	for k, v := range extraEnv {
		env[k] = v
	}
	h := followHarness{workerHarness: newWorkerHarness(t, mode, env), sfLog: env["FAKE_SF_LOG"]}
	return h
}

// prompts returns the prompts the agent got, in order.
func (h followHarness) prompts(t *testing.T) []string {
	t.Helper()
	var out []string
	for _, line := range strings.Split(strings.TrimSpace(readLog(t, h.promptLog)), "\n") {
		if line != "" {
			out = append(out, line)
		}
	}
	return out
}

// assertFollowerStopped fails if the follower's sharkfin watch still runs.
func (h followHarness) assertFollowerStopped(t *testing.T) {
	t.Helper()
	data, err := os.ReadFile(h.sfLog + ".pid")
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

// assertRouted checks that prompt has the messages for the worker and no other.
func assertRouted(t *testing.T, prompt string) {
	t.Helper()
	for _, want := range []string{"#adjutant#11", "status of wi_e2e", "dm:dm-lead-dev#15", "check the build", "#adjutant#17", "from kaz (user)", "#adjutant#12", "OTHER-ITEM please look at wi_other",
		"This message names wi_other, not your work item wi_e2e."} {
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
	h := newFollowHarness(t, "mention", nil)
	if code := runWithArgs(t, "--work-item", "wi_e2e"); code != 0 {
		t.Fatalf("exit code %d, want 0", code)
	}
	prompts := h.prompts(t)
	if len(prompts) != 2 {
		t.Fatalf("got %d prompts, want the work item and one for the messages:\n%s", len(prompts), strings.Join(prompts, "\n"))
	}
	if !strings.Contains(prompts[0], "Your Sharkfin identity is @combine-dev") {
		t.Errorf("the first prompt does not tell the worker its identity:\n%s", prompts[0])
	}
	if strings.Contains(prompts[0], "#adjutant#11") {
		t.Error("a message was given before it arrived")
	}
	assertRouted(t, prompts[1])
	if !strings.Contains(prompts[1], "already handed in") {
		t.Errorf("the prompt does not say the item is handed in:\n%s", prompts[1])
	}
	calls := readLog(t, h.sfLog)
	if !strings.Contains(calls, "watch --no-state --format json\n") {
		t.Errorf("the follower did not watch with its own cursor:\n%s", calls)
	}
	if strings.Contains(calls, "handle") || strings.Contains(calls, "--state-file") {
		t.Errorf("a worker must not claim a handle or use the watch state:\n%s", calls)
	}
	h.assertFollowerStopped(t)
	if got := readLog(t, h.hookLog); got != "prompt_done ok agent-worker-test\nprompt_done ok agent-worker-test\n" {
		t.Errorf("unexpected hook log %q", got)
	}
}

func TestWorkerFollowerChecksAgainAfterEachMessageTurn(t *testing.T) {
	dir := t.TempDir()
	second := filepath.Join(dir, "send2")
	msg := `{"id":120,"seq":30,"channel":"adjutant","channel_type":"channel","from":"adjutant-lead","from_type":"user","body":"@combine-dev one more thing","sent_at":"2026-12-16T10:01:00Z"}` + "\n"
	if err := os.WriteFile(second, []byte(fresh(msg)), 0o644); err != nil {
		t.Fatal(err)
	}
	h := newFollowHarness(t, "mention", map[string]string{"FAKE_SF_SEND2": second})
	if code := runWithArgs(t, "--work-item", "wi_e2e"); code != 0 {
		t.Fatalf("exit code %d, want 0", code)
	}
	prompts := h.prompts(t)
	if len(prompts) != 3 {
		t.Fatalf("got %d prompts, want 3", len(prompts))
	}
	if !strings.Contains(prompts[2], "#adjutant#30") || strings.Contains(prompts[2], "#adjutant#11") {
		t.Errorf("the third prompt should have only the newer message:\n%s", prompts[2])
	}
	h.assertFollowerStopped(t)
}

func TestWorkerFollowerDeliversMentionAfterTurn(t *testing.T) {
	h := newFollowHarness(t, "mentionlate", nil)
	if code := runWithArgs(t, "--work-item", "wi_e2e"); code != 0 {
		t.Fatalf("exit code %d, want 0", code)
	}
	prompts := h.prompts(t)
	if len(prompts) != 2 {
		t.Fatalf("got %d prompts, want 2", len(prompts))
	}
	assertRouted(t, prompts[1])
	if strings.Contains(prompts[1], "already handed in") {
		t.Error("the item is not handed in yet")
	}
	if !strings.Contains(prompts[1], "still in progress") {
		t.Errorf("the messages should come with the reminder to go on:\n%s", prompts[1])
	}
	h.assertFollowerStopped(t)
}

func TestWorkerFollowerIgnoresRoleHandle(t *testing.T) {
	h := newFollowHarness(t, "mention", map[string]string{"ADJUTANT_SHARKFIN_HANDLE": "combine"})
	if code := runWithArgs(t, "--work-item", "wi_e2e"); code != 0 {
		t.Fatalf("exit code %d, want 0", code)
	}
	prompts := h.prompts(t)
	if len(prompts) != 2 {
		t.Fatalf("got %d prompts, want 2", len(prompts))
	}
	assertRouted(t, prompts[1])
	if calls := readLog(t, h.sfLog); strings.Contains(calls, "handle") {
		t.Errorf("a worker must not claim the role handle:\n%s", calls)
	}
}

func TestWorkerWithoutSharkfinIdentityHasNoFollower(t *testing.T) {
	h := newFollowHarness(t, "mention", map[string]string{"SHARKFIN_IDENTITY": ""})
	if code := runWithArgs(t, "--work-item", "wi_e2e"); code != 0 {
		t.Fatalf("exit code %d, want 0", code)
	}
	if calls := readLog(t, h.sfLog); strings.Contains(calls, "watch") {
		t.Fatalf("no identity, yet sharkfin watch ran:\n%s", calls)
	}
	prompts := h.prompts(t)
	if len(prompts) != 1 || strings.Contains(prompts[0], "Sharkfin identity") {
		t.Fatalf("want one prompt without the Sharkfin note, got %d:\n%s", len(prompts), strings.Join(prompts, "\n"))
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
	h := newFollowHarness(t, "mention", map[string]string{"SHARKFIN_IDENTITY": "", "ADJUTANT_WORKSPACE": workspace})
	if code := runWithArgs(t, "--work-item", "wi_e2e"); code != 0 {
		t.Fatalf("exit code %d, want 0", code)
	}
	prompts := h.prompts(t)
	if len(prompts) != 2 || !strings.Contains(prompts[0], "Your Sharkfin identity is @combine-dev") {
		t.Fatalf("want 2 prompts naming @combine-dev, got %d:\n%s", len(prompts), strings.Join(prompts, "\n"))
	}
	assertRouted(t, prompts[1])
	got := strings.TrimSpace(readLog(t, h.sfLog+".pwd"))
	g, _ := filepath.EvalSymlinks(got)
	if want, _ := filepath.EvalSymlinks(workspace); g != want {
		t.Errorf("sharkfin watch ran in %q, want the workspace %q", got, workspace)
	}
	h.assertFollowerStopped(t)
}
