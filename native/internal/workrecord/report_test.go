// SPDX-License-Identifier: Apache-2.0

package workrecord

import (
	"fmt"
	"strings"
	"testing"
)

func TestReportFinalMessageAndFacts(t *testing.T) {
	r := New(Options{})
	r.TurnStarted()
	r.Text("working on it")
	r.ToolCalled()
	r.Text("## Done\n\nAll tests pass.")
	got := r.Report("Hand-in report")
	for _, want := range []string{"## Hand-in report", "No git push was run", "## Done", "All tests pass."} {
		if !strings.Contains(got, want) {
			t.Errorf("report misses %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "working on it") {
		t.Errorf("report holds an earlier message:\n%s", got)
	}
	if strings.Contains(got, "wip") {
		t.Errorf("a normal hand-in report mentions wip:\n%s", got)
	}
}

func TestReportLastFinishedMessage(t *testing.T) {
	r := New(Options{})
	r.TurnStarted()
	r.Text("the report")
	r.ToolCalled() // the hand-in command
	if got := r.Report("x"); !strings.Contains(got, "the report") {
		t.Errorf("report misses the message before the hand-in:\n%s", got)
	}
}

func TestReportNoFinalText(t *testing.T) {
	r := New(Options{})
	r.TurnStarted()
	got := r.Report("Hand-in report")
	if !strings.Contains(got, NoFinalReport) || !strings.Contains(got, "No git push was run") {
		t.Errorf("report without text:\n%s", got)
	}
	if got := New(Options{Off: true}).Report("x"); !strings.Contains(got, NoFinalReport) {
		t.Errorf("report with the record off:\n%s", got)
	}
	if (*Recorder)(nil).Report("x") != "" {
		t.Error("a nil recorder made a report")
	}
}

func TestReportTruncated(t *testing.T) {
	r := New(Options{})
	r.TurnStarted()
	r.Text(strings.Repeat("ab cd ef\n", 4000)) // 36 KiB
	got := r.Report("Hand-in report")
	if len(got) > MaxReportBytes {
		t.Fatalf("report has %d bytes, more than %d", len(got), MaxReportBytes)
	}
	if !strings.HasSuffix(got, strings.TrimSpace(reportCut)) {
		t.Errorf("report has no cut marker: ...%s", got[len(got)-80:])
	}
}

func TestReportRedacted(t *testing.T) {
	r := New(Options{})
	r.AddSecrets([]string{"hunter2-very-secret"}, nil)
	r.TurnStarted()
	r.Text("token is hunter2-very-secret and ghp_abcdefghijklmnopqrstuvwxyz0123456789")
	got := r.Report("Hand-in report")
	if strings.Contains(got, "hunter2-very-secret") || strings.Contains(got, "ghp_abcdefghijklmnopqrstuvwxyz0123456789") {
		t.Errorf("report holds a secret:\n%s", got)
	}
}

func TestReportPushAndWIPFacts(t *testing.T) {
	r := New(Options{})
	r.TurnStarted()
	r.mu.Lock()
	r.notePush([]string{"git push: branch feat/x, commit abc1234"})
	r.mu.Unlock()
	r.Note("wip pushed: branch wip/wi_1, commit def5678")
	got := r.Report("Timeout report")
	for _, want := range []string{"git push: branch feat/x, commit abc1234", "wip pushed: branch wip/wi_1", NoFinalReport} {
		if !strings.Contains(got, want) {
			t.Errorf("report misses %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "No git push was run") {
		t.Errorf("report has wrong facts:\n%s", got)
	}
}

func TestCutReportUTF8(t *testing.T) {
	got := CutReport(strings.Repeat("ä", MaxReportBytes))
	if len(got) > MaxReportBytes || !strings.HasSuffix(got, strings.TrimSpace(reportCut)) {
		t.Fatalf("cut to %d bytes", len(got))
	}
	if strings.ContainsRune(got, '\uFFFD') {
		t.Error("cut inside a character")
	}
}

func TestReportModelEvents(t *testing.T) {
	r := New(Options{NoGit: true})
	for i := range 6 {
		r.ModelEvent(fmt.Sprintf("model event model_changed: n=%d\nx", i))
	}
	got := r.Report("Hand-in report")
	for _, want := range []string{"2 earlier model event(s) left out", "n=2 x", "n=5 x"} {
		if !strings.Contains(got, want) {
			t.Errorf("report misses %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "n=1 ") {
		t.Errorf("report keeps an old event:\n%s", got)
	}
	var nilRecorder *Recorder
	nilRecorder.ModelEvent("x")
}
