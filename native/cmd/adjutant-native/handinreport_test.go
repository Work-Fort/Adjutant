// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// reportField makes Flow answer whether the hand-in transition takes a report.
func reportField(t *testing.T, capable bool) {
	t.Helper()
	saved := hasReportCapability
	hasReportCapability = func(context.Context) bool { return capable }
	t.Cleanup(func() { hasReportCapability = saved })
}

// handInByBash has the agent write text and run the hand-in command in turn 1;
// the item counts as handed in from turn 2 on.
func handInByBash(text string) onTurnFunc {
	return func(n int, setStep func(string), w http.ResponseWriter, _ *http.Request) {
		if n == 1 {
			answer(w, text, `"$FAKE_DIR/flow" items transition wi_1 --transition trn_df_review`)
			return
		}
		setStep("stp_df_local_review")
	}
}

func TestNativeWorkerPostsReportBeforeHandIn(t *testing.T) {
	reportField(t, false)
	w, code, _, logs := runItemWorker(t, map[string]string{"ANTHROPIC_API_KEY": "sk-ant-api-test"}, handInByBash("## Report\n\nWidget built with sk-ant-api-test; all tests pass."))
	if code != 0 {
		t.Fatalf("exit code %d; log:\n%s", code, logs)
	}
	flowLog := readFile(t, filepath.Join(w.dir, "flow.log"))
	comment, transition := strings.Index(flowLog, "items comment wi_1 --body-file -"), strings.Index(flowLog, "items transition wi_1")
	if comment < 0 || transition < 0 || comment > transition {
		t.Fatalf("the comment must come before the hand-in:\n%s", flowLog)
	}
	comments := readFile(t, filepath.Join(w.dir, "comments"))
	if n := strings.Count(comments, "--- comment"); n != 1 {
		t.Fatalf("%d comments:\n%s", n, comments)
	}
	for _, want := range []string{"## Hand-in report", "No git push was run", "## Report", "all tests pass."} {
		if !strings.Contains(comments, want) {
			t.Errorf("comment misses %q:\n%s", want, comments)
		}
	}
	if strings.Contains(comments, "sk-ant-api-test") || strings.Contains(comments, "Build the widget.") {
		t.Errorf("comment holds a secret or the prompt:\n%s", comments)
	}
}

func TestNativeWorkerReportWithoutFinalText(t *testing.T) {
	reportField(t, false)
	w, code, _, logs := runItemWorker(t, nil, handInByBash(""))
	if code != 0 {
		t.Fatalf("exit code %d; log:\n%s", code, logs)
	}
	if got := readFile(t, filepath.Join(w.dir, "comments")); !strings.Contains(got, "No final report from the agent") {
		t.Errorf("comment:\n%s", got)
	}
}

func TestNativeWorkerHandInGoesAheadWhenTheCommentFails(t *testing.T) {
	reportField(t, false)
	w, code, _, logs := runItemWorker(t, map[string]string{"FAKE_FLOW_COMMENT_FAIL": "1"}, handInByBash("done"))
	if code != 0 || !strings.Contains(lastLine(logs), handedIn) {
		t.Fatalf("exit code %d; log:\n%s", code, logs)
	}
	if !strings.Contains(readFile(t, filepath.Join(w.dir, "flow.log")), "items transition wi_1") {
		t.Error("the hand-in did not run")
	}
	if n := strings.Count(logs, "posting the hand-in report on wi_1 failed"); n != 1 {
		t.Errorf("failure logged %d times:\n%s", n, logs)
	}
}

func TestNativeWorkerSendsReportWithTransitionWhenFlowTakesIt(t *testing.T) {
	reportField(t, true)
	w, code, _, logs := runItemWorker(t, nil, handInByBash("## Report\n\ndone"))
	if code != 0 {
		t.Fatalf("exit code %d; log:\n%s", code, logs)
	}
	if got := readFile(t, filepath.Join(w.dir, "comments")); got != "" {
		t.Errorf("a comment was posted although Flow takes the report:\n%s", got)
	}
	data, err := os.ReadFile(filepath.Join(w.dir, "state", handInReportFile))
	if err != nil || !strings.Contains(string(data), "## Report") {
		t.Errorf("report file %q (%v)", data, err)
	}
}

func TestNativeWorkerPostsTurnLimitReport(t *testing.T) {
	reportField(t, false)
	w, code, _, logs := runItemWorker(t, map[string]string{"ADJUTANT_MAX_TURNS": "2"}, func(n int, _ func(string), rw http.ResponseWriter, _ *http.Request) {
		answer(rw, "still working", "true")
	})
	if code != 1 {
		t.Fatalf("exit code %d; log:\n%s", code, logs)
	}
	comments := readFile(t, filepath.Join(w.dir, "comments"))
	if n := strings.Count(comments, "--- comment"); n != 1 || !strings.Contains(comments, "Turn-limit report") || !strings.Contains(comments, "NOT handed in") {
		t.Errorf("comments:\n%s", comments)
	}
}
