// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"log"
	"os"
	"path/filepath"

	"github.com/Work-Fort/Adjutant/native/internal/config"
	"github.com/Work-Fort/Adjutant/native/internal/flowclient"
	"github.com/Work-Fort/Adjutant/native/internal/handinreport"
)

// reportCapability is the capability in Flow's /ui/health answer that tells
// that the hand-in transition takes the report (Flow wi_85b0e177).
const reportCapability = "report"

// handInReportFile is where the report for the transition is written, under
// the state directory (the tool directory in a split-UID run, see
// toolHelperDir).
const handInReportFile = "handin-report.md"

// hasReportCapability asks Flow once whether the hand-in transition takes a
// report. A variable, so that tests can answer.
var hasReportCapability = func(ctx context.Context) bool {
	if !flowclient.Enabled(os.Getenv) {
		return false
	}
	c, err := flowclient.NewFromEnv(os.Getenv)
	if err != nil {
		return false
	}
	return c.HasCapability(ctx, reportCapability)
}

// newHandInReporter returns the sender of a worker's hand-in reports. It
// checks Flow's capability once, at the start.
func newHandInReporter(ctx context.Context, cfg config.Config, itemID string) *handinreport.Sender {
	capable := hasReportCapability(ctx)
	if capable {
		log.Printf("adjutant-native: worker: Flow takes the hand-in report with the transition; no report comment is posted")
	}
	return handinreport.New(handinreport.Options{
		FlowBin:    cfg.FlowBin,
		ItemID:     itemID,
		Attempts:   min(cfg.FlowRetryAttempts, 3),
		Interval:   cfg.FlowRetryInterval,
		ReportFile: filepath.Join(toolHelperDir(cfg.StateDir), handInReportFile),
		ReportMode: toolFileMode(),
		Report:     capable,
		Logf: func(format string, args ...any) {
			log.Printf("adjutant-native: worker: "+format, args...)
		},
	})
}
