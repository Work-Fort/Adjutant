// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"regexp"
	"strconv"
	"strings"

	"github.com/Work-Fort/Adjutant/native/internal/config"
	"github.com/Work-Fort/Adjutant/native/internal/flowclient"
	"github.com/Work-Fort/Adjutant/native/internal/guard"
	"github.com/Work-Fort/Adjutant/native/internal/jobs"
	"github.com/Work-Fort/Adjutant/native/internal/network"
	"github.com/Work-Fort/Adjutant/native/internal/workrecord"
)

// redactRecord is replaced by tests.
var redactRecord = network.Redact

// newWorkRecord returns the record of a worker. If it is turned off, it prints
// nothing and only filters what else goes to the log.
func newWorkRecord(cfg config.Config) *workrecord.Recorder {
	record := workrecord.New(workrecord.Options{
		Off:       !cfg.WorkerRecord,
		Prefix:    "adjutant-native: worker: record: ",
		Workspace: cfg.Workspace,
		HandIn:    cfg.FlowTemplate.HandIn,
		NoGit:     cfg.FlowTemplate.NoGit,
		Redact:    redactRecord,
	})
	// The ones in the environment it finds by itself.
	record.AddSecrets(
		[]string{cfg.OpenAIAPIKey, cfg.HiveToken},
		[]string{cfg.GitTokenFile, cfg.GitSSHKeyFile, cfg.HiveTLS.KeyFile, cfg.OpenAITLS.KeyFile})
	return record
}

// recordObserver passes what the agent does on to the record. The agent loop
// runs one tool at a time.
type recordObserver struct {
	ctx      context.Context
	record   *workrecord.Recorder
	commands int
	trace    *flowclient.Trace
	handIn   string
}

func (o *recordObserver) Text(text string) { o.record.Text(text) }
func (o *recordObserver) ToolCalled()      { o.record.ToolCalled() }

func (o *recordObserver) id() string { return "bash-" + strconv.Itoa(o.commands) }

func (o *recordObserver) CommandStarted(command string) {
	if o.trace != nil && guard.RunsTransition(command, o.handIn) {
		o.trace.Flush()
	}
	o.commands++
	o.record.Command(o.id(), command)
}

func (o *recordObserver) CommandEnded(result string) {
	if o.ctx.Err() != nil {
		return // ended by the shutdown
	}
	res := workrecord.Result{Failed: true, Output: wholeLines(result)}
	if m := exitCodeLine.FindStringSubmatch(result); m != nil {
		if code, err := strconv.Atoi(m[1]); err == nil {
			res.Exit = &code
		}
	}
	o.record.CommandEnded(o.id(), res)
}

// A command that was killed has the exit code -1, which says nothing.
var (
	exitCodeLine  = regexp.MustCompile(`^exit_code: (\d+)`)
	jobExitStatus = regexp.MustCompile(`^exit status (\d+)$`)
)

func jobRecordID(j jobs.Job) string { return "job-" + j.ID }

// recordJob notes the end of a background job.
func recordJob(record *workrecord.Recorder, j jobs.Job) {
	res := workrecord.Result{Failed: j.State == jobs.Failed || j.State == jobs.TimedOut}
	if j.State == jobs.TimedOut {
		res.Reason = "timed out"
	}
	switch m := jobExitStatus.FindStringSubmatch(j.Exit); {
	case j.State == jobs.Succeeded:
		res.Exit = new(int)
	case m != nil:
		if code, err := strconv.Atoi(m[1]); err == nil {
			res.Exit = &code
		}
	}
	res.Output = wholeLines(workrecord.ReadTail(j.Log))
	record.CommandEnded(jobRecordID(j), res)
}

// cut finds where the bash tool or a job log left out the middle of an output.
var cut = regexp.MustCompile(`[^\n]*\n(?:\.\.\. \[truncated \d+ bytes\] \.\.\.|\[\.\.\. \d+ bytes dropped, log limit reached \.\.\.\])\n[^\n]*`)

// wholeLines returns the end of an output without the lines that were cut, in
// which the filter could miss a part of a secret.
func wholeLines(output string) string {
	return workrecord.Tail(cut.ReplaceAllString(output, ""))
}

func (o *recordObserver) ToolStart(name, args string) {
	if o.trace != nil {
		o.trace.Call(name, []byte(args))
	}
}
func (o *recordObserver) ToolEnd(output string) {
	if o.trace == nil || o.ctx.Err() != nil {
		return
	}
	var exit *int
	if m := exitCodeLine.FindStringSubmatch(output); m != nil {
		if n, err := strconv.Atoi(m[1]); err == nil {
			exit = &n
		}
	}
	o.trace.Result(output, strings.HasPrefix(output, "error:"), exit)
}
