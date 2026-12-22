// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// reportField makes Flow answer whether the hand-in transition takes a report.
func reportField(t *testing.T, capable bool) {
	t.Helper()
	saved := hasReportCapability
	hasReportCapability = func(context.Context) bool { return capable }
	t.Cleanup(func() { hasReportCapability = saved })
}

// handInOrder returns the index of the comment's call and of the permission
// answer that lets the hand-in run, in the flow log.
func handInOrder(t *testing.T, log string) (comment, permission int) {
	t.Helper()
	return strings.Index(log, "items comment wi_e2e --body-file -"), strings.Index(log, "permission ")
}

func TestWorkerPostsReportBeforeHandIn(t *testing.T) {
	reportField(t, false)
	h := newWorkerHarness(t, "report", nil)
	if code := runWithArgs(t, "--work-item", "wi_e2e"); code != 0 {
		t.Fatalf("exit code %d, want 0", code)
	}
	log := readLog(t, h.flowLog)
	comment, permission := handInOrder(t, log)
	if comment < 0 || permission < 0 || comment > permission {
		t.Fatalf("the comment must come before the hand-in:\n%s", log)
	}
	if !strings.Contains(log[permission:], `"optionId":"yes"`) {
		t.Errorf("the hand-in was not allowed:\n%s", log[permission:])
	}
	comments := readLog(t, h.flowLog+".comments")
	if n := strings.Count(comments, "--- comment"); n != 1 {
		t.Fatalf("%d comments, want 1:\n%s", n, comments)
	}
	for _, want := range []string{"## Hand-in report", "No git push was run", "## Report", "all tests pass."} {
		if !strings.Contains(comments, want) {
			t.Errorf("comment misses %q:\n%s", want, comments)
		}
	}
	for _, bad := range []string{"sk-ant-api-test", "Working.", "one-shot ephemeral"} {
		if strings.Contains(comments, bad) {
			t.Errorf("comment holds %q:\n%s", bad, comments)
		}
	}
}

func TestWorkerReportWithoutFinalText(t *testing.T) {
	reportField(t, false)
	h := newWorkerHarness(t, "reportsilent", nil)
	if code := runWithArgs(t, "--work-item", "wi_e2e"); code != 0 {
		t.Fatalf("exit code %d, want 0", code)
	}
	comments := readLog(t, h.flowLog+".comments")
	if !strings.Contains(comments, "No final report from the agent") || !strings.Contains(comments, "No git push was run") {
		t.Errorf("comment:\n%s", comments)
	}
}

func TestWorkerHandInGoesAheadWhenTheCommentFails(t *testing.T) {
	reportField(t, false)
	h := newWorkerHarness(t, "report", map[string]string{"FAKE_FLOW_COMMENT_FAIL": "1"})
	if code := runWithArgs(t, "--work-item", "wi_e2e"); code != 0 {
		t.Fatalf("exit code %d, want 0", code)
	}
	log := readLog(t, h.flowLog)
	_, permission := handInOrder(t, log)
	if permission < 0 || !strings.Contains(log[permission:], `"optionId":"yes"`) {
		t.Fatalf("the hand-in did not go ahead:\n%s", log)
	}
}

func TestWorkerSendsReportWithTransitionWhenFlowTakesIt(t *testing.T) {
	reportField(t, true)
	h := newWorkerHarness(t, "report", nil)
	if code := runWithArgs(t, "--work-item", "wi_e2e"); code != 0 {
		t.Fatalf("exit code %d, want 0", code)
	}
	if got := readLog(t, h.flowLog+".comments"); got != "" {
		t.Errorf("a comment was posted although Flow takes the report:\n%s", got)
	}
	data, err := os.ReadFile(filepath.Join(h.root, "state", handInReportFile))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "## Report") || strings.Contains(string(data), "sk-ant-api-test") {
		t.Errorf("report file:\n%s", data)
	}
}

func TestWorkerPostsTimeoutReport(t *testing.T) {
	reportField(t, false)
	h := newWorkerHarness(t, "idle", nil)
	limits := fakeWorkerLimits(t)
	limits.onPrompt(t, h, map[int]func(){1: limits.warn, 2: limits.end})
	if code := runWithArgs(t, "--work-item", "wi_e2e"); code != 1 {
		t.Fatalf("exit code %d, want 1 on worker timeout", code)
	}
	comments := readLog(t, h.flowLog+".comments")
	if n := strings.Count(comments, "--- comment"); n != 1 || !strings.Contains(comments, "Timeout report") || !strings.Contains(comments, "NOT handed in") {
		t.Errorf("comments:\n%s", comments)
	}
}

func TestPersistentAgentPostsNoReport(t *testing.T) {
	asked := 0
	saved := hasReportCapability
	hasReportCapability = func(context.Context) bool { asked++; return false }
	t.Cleanup(func() { hasReportCapability = saved })
	h := startDaemon(t, nil)
	h.deliverFrom("1.msg", "x", 1, "a", "agent", "hello")
	h.waitPrompts(1)
	h.sigterm(5 * time.Second)
	if got := readFile(t, filepath.Join(h.root, "flow.log")); strings.Contains(got, "items comment") {
		t.Errorf("a persistent agent posted a report:\n%s", got)
	}
	if asked != 0 {
		t.Errorf("a persistent agent asked Flow for the report field %d times", asked)
	}
}
