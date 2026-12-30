// SPDX-License-Identifier: Apache-2.0

// Package handinreport delivers a worker's hand-in report to Flow: with the
// hand-in transition when Flow offers a report field on it, otherwise as one
// item comment that the runner posts before the hand-in runs (Flow stops the
// worker about a second after the hand-in).
//
// Delivering must never harm the hand-in: it is bounded by Timeout, a failure
// is logged once, and nothing else changes.
package handinreport

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/Work-Fort/Adjutant/acp/internal/spawn"
)

// DefaultTimeout bounds one delivery, all attempts together.
const DefaultTimeout = 10 * time.Second

// ReportFileEnv names the file that holds the report for the hand-in
// transition when Flow offers the report field (`flow items transition
// --report-file`). The runner sets it in the agent's environment.
const ReportFileEnv = "FLOW_REPORT_FILE"

// Options configures a Sender.
type Options struct {
	FlowBin  string // "flow" if empty
	ItemID   string
	Timeout  time.Duration // DefaultTimeout if 0
	Attempts int           // at least 1
	Interval time.Duration // between attempts
	Logf     func(string, ...any)
	// ReportFile is where the report is written for the transition when
	// Report is true.
	ReportFile string
	// ReportMode is the report file's permission bits; 0 means 0o600. A
	// split-UID runner sets 0o640 so the tool group can read the report but
	// not change it.
	ReportMode os.FileMode
	// Report tells that Flow takes the report with the hand-in transition
	// (the `report` capability of its /ui/health answer). Then no comment is
	// posted.
	Report bool
}

// Sender delivers hand-in reports. The methods of a nil Sender do nothing.
type Sender struct {
	opts Options
	mu   sync.Mutex
	last string // the last report delivered, so that a repeated check of the same hand-in posts once
}

// New returns a Sender.
func New(opts Options) *Sender {
	if opts.FlowBin == "" {
		opts.FlowBin = "flow"
	}
	if opts.Timeout <= 0 {
		opts.Timeout = DefaultTimeout
	}
	opts.Attempts = max(opts.Attempts, 1)
	if opts.ReportMode == 0 {
		opts.ReportMode = 0o600
	}
	if opts.Logf == nil {
		opts.Logf = func(string, ...any) {}
	}
	return &Sender{opts: opts}
}

// Environ is what the agent's processes need for the report field: the report
// file, when Flow takes the report with the transition.
func (s *Sender) Environ() []string {
	if s == nil || !s.opts.Report || s.opts.ReportFile == "" {
		return nil
	}
	return []string{ReportFileEnv + "=" + s.opts.ReportFile}
}

// Deliver sends report for one hand-in, within the timeout. It returns how it
// was delivered ("report", "comment", or "" if not), for the log and tests.
func (s *Sender) Deliver(ctx context.Context, report string) string {
	if s == nil || strings.TrimSpace(report) == "" {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if report == s.last {
		return ""
	}
	if s.opts.Report && s.opts.ReportFile != "" {
		err := os.WriteFile(s.opts.ReportFile, []byte(report), s.opts.ReportMode)
		if err == nil {
			// WriteFile's mode only applies to a new file and is cut by the
			// umask; set it explicitly so the tool group can read it.
			err = os.Chmod(s.opts.ReportFile, s.opts.ReportMode)
		}
		if err == nil {
			s.last = report
			return "report"
		}
		s.opts.Logf("cannot write the hand-in report for the transition, posting it as a comment: %v", err)
	}
	ctx, cancel := context.WithTimeout(ctx, s.opts.Timeout)
	defer cancel()
	var err error
	for i := 1; i <= s.opts.Attempts; i++ {
		if err = s.comment(ctx, report); err == nil {
			s.last = report
			return "comment"
		}
		if ctx.Err() != nil || i == s.opts.Attempts {
			break
		}
		select {
		case <-ctx.Done():
		case <-time.After(s.opts.Interval):
		}
	}
	s.opts.Logf("posting the hand-in report on %s failed (the hand-in goes ahead): %v", s.opts.ItemID, err)
	return ""
}

func (s *Sender) comment(ctx context.Context, report string) error {
	cmd, err := spawn.Runner(ctx, s.opts.FlowBin, []string{"-l", "disabled", "items", "comment", s.opts.ItemID, "--body-file", "-"}, spawn.Options{})
	if err != nil {
		return err
	}
	cmd.Stdin = strings.NewReader(report)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	cmd.WaitDelay = time.Second
	if err := cmd.Run(); err != nil {
		detail := strings.TrimSpace(stderr.String())
		if i := strings.LastIndexByte(detail, '\n'); i >= 0 {
			detail = detail[i+1:]
		}
		if len(detail) > 300 {
			detail = detail[:300]
		}
		if detail == "" {
			return err
		}
		return fmt.Errorf("%w: %s", err, detail)
	}
	return nil
}
