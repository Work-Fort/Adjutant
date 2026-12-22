// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"log"
	"os"
	"strings"
	"testing"

	"github.com/Work-Fort/Adjutant/acp/internal/workrecord"
)

func TestModelWatcherLogsAndReportsOncePerTransition(t *testing.T) {
	var out bytes.Buffer
	log.SetOutput(&out)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	record := workrecord.New(workrecord.Options{NoGit: true, Off: true})
	w := newModelWatcher(record)
	w.SessionStarted("sess-1", "claude-opus-5-6", "claude-opus-5-6")
	w.TurnStarted()
	w.Observed("claude-opus-5-5")
	w.Observed("claude-opus-5-5")
	w.TurnEnded("refusal")
	w.TurnEnded("refusal")
	w.CallFailed("rate_limit")

	logged := out.String()
	if n := strings.Count(logged, "model event"); n != 2 {
		t.Fatalf("%d log lines:\n%s", n, logged)
	}
	for _, want := range []string{"model event model_changed: requested=claude-opus-5-6 observed=claude-opus-5-5", "model event provider_refusal: requested=claude-opus-5-6 observed=claude-opus-5-5", "session=sess-1 turn=1"} {
		if !strings.Contains(logged, want) {
			t.Errorf("log lacks %q:\n%s", want, logged)
		}
	}
	report := record.Report("Hand-in report")
	if strings.Count(report, "model event") != 2 || !strings.Contains(report, "provider_refusal") {
		t.Errorf("hand-in report:\n%s", report)
	}
}
