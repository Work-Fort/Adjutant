// SPDX-License-Identifier: Apache-2.0

package jobs

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/Work-Fort/Adjutant/native/internal/toolsock"
)

// Action is the control socket action answered by Manager.Handle.
const Action = "bg"

// logsBytes is how much `adjutant bg logs` prints; it fits the bash tool's
// default output limit.
const logsBytes = 24 << 10

const usage = `Usage: adjutant bg [--name N] [--timeout 30m] -- <command>
       adjutant bg list
       adjutant bg logs <id>
       adjutant bg cancel <id>

Run a command in the background. Prints the job ID and returns at once; the
runner sends you a message with the result when the job ends, so do not poll.

A single argument after -- is a bash command line (quote it to use pipes, && and
so on). Several arguments are run as one command with exactly these arguments.

  list     show running and recent jobs
  logs     print the end of a job's output, also while it is running
  cancel   kill a running job; no message follows
`

type cliRequest struct {
	Op      string        `json:"op"` // start, list, get, logs or cancel
	ID      string        `json:"id,omitempty"`
	Name    string        `json:"name,omitempty"`
	Command string        `json:"command,omitempty"`
	Timeout time.Duration `json:"timeout,omitempty"`
}

// Handle answers a control socket request from RunCLI with a list of jobs.
func (m *Manager) Handle(payload json.RawMessage) (any, error) {
	var req cliRequest
	if err := json.Unmarshal(payload, &req); err != nil {
		return nil, err
	}
	var job Job
	var err error
	switch req.Op {
	case "logs":
		tail, err := m.Logs(req.ID, logsBytes)
		if err != nil {
			return nil, err
		}
		return tail, nil
	case "start":
		job, err = m.Start(req.Name, req.Command, req.Timeout)
	case "get":
		job, err = m.Get(req.ID)
	case "cancel":
		job, err = m.Cancel(req.ID)
	case "list":
		list := m.List()
		for i := range list {
			list[i] = public(list[i])
		}
		return list, nil
	default:
		err = fmt.Errorf("unknown background job operation %q", req.Op)
	}
	if err != nil {
		return nil, err
	}
	return []Job{public(job)}, nil
}

// public is job as the tool socket shows it: one-line command and no private
// runner paths (the log file lives in the runner's 0600 state).
func public(job Job) Job {
	job.Command = oneLine(job.Command)
	job.Log = ""
	return job
}

// RunCLI runs `adjutant bg` with args and returns the exit code: 0 on success,
// 1 when the runner is unreachable or refuses, 2 on usage errors.
func RunCLI(args []string, getenv func(string) string, stdout, stderr io.Writer) int {
	req, err := parseArgs(args)
	if errors.Is(err, flag.ErrHelp) {
		fmt.Fprint(stdout, usage)
		return 0
	}
	if err != nil {
		fmt.Fprintf(stderr, "adjutant bg: %v\n%s", err, usage)
		return 2
	}

	path := toolsock.ClientPath(getenv)
	if req.Op == "logs" {
		// The runner reads its private log file and returns a bounded tail.
		var tail LogTail
		if err = toolsock.Call(path, Action, req, &tail); err != nil {
			fmt.Fprintf(stderr, "adjutant bg: %v\n", err)
			return 1
		}
		fmt.Fprint(stdout, tail.Text)
		note := ""
		if tail.Truncated {
			note = fmt.Sprintf("; showing the last %d of %d bytes", len(tail.Text), tail.Size)
		}
		fmt.Fprintf(stderr, "\n[%s: %s, %s%s]\n", tail.Job.label(), tail.Job.result(), tail.Job.duration(), note)
		return 0
	}
	var list []Job
	err = toolsock.Call(path, Action, req, &list)
	if err == nil && req.Op != "list" && len(list) != 1 {
		err = errors.New("unexpected answer from the runner")
	}
	if err != nil {
		fmt.Fprintf(stderr, "adjutant bg: %v\n", err)
		return 1
	}

	switch req.Op {
	case "start":
		fmt.Fprintln(stdout, list[0].ID)
		fmt.Fprintf(stderr, "Started (timeout %s). You get a message when it ends; do not poll. Output: adjutant bg logs %s\n", list[0].Timeout, list[0].ID)
	case "cancel":
		fmt.Fprintf(stdout, "%s cancelled\n", list[0].ID)
	case "list":
		if len(list) == 0 {
			fmt.Fprintln(stdout, "no background jobs")
			break
		}
		w := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
		fmt.Fprintln(w, "ID\tNAME\tDURATION\tRESULT\tCOMMAND")
		for _, j := range list {
			name := j.Name
			if name == "" {
				name = "-"
			}
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", j.ID, name, j.duration(), j.result(), j.Command)
		}
		_ = w.Flush()
	}
	return 0
}

func parseArgs(args []string) (cliRequest, error) {
	var req cliRequest
	if len(args) > 0 {
		switch op := args[0]; op {
		case "help":
			return req, flag.ErrHelp
		case "list", "logs", "cancel":
			if len(args) == 2 && (args[1] == "-h" || args[1] == "--help") {
				return req, flag.ErrHelp
			}
			req.Op = op
			if op == "list" && len(args) != 1 {
				return req, errors.New("list takes no arguments")
			}
			if op != "list" {
				if len(args) != 2 {
					return req, fmt.Errorf("%s takes one job ID", op)
				}
				req.ID = args[1]
			}
			return req, nil
		}
	}

	// -- is mandatory, so that a mistyped subcommand never starts a job.
	options, command := args, []string(nil)
	if i := slices.Index(args, "--"); i >= 0 {
		options, command = args[:i], args[i+1:]
	}
	fs := flag.NewFlagSet("adjutant bg", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&req.Name, "name", "", "")
	timeout := fs.String("timeout", "", "")
	if err := fs.Parse(options); err != nil {
		return req, err
	}
	switch {
	case fs.NArg() > 0:
		return req, fmt.Errorf("unexpected argument %q (the command goes after --)", fs.Arg(0))
	case len(command) == 0:
		return req, errors.New("no command given after --")
	}
	if *timeout != "" {
		d, err := time.ParseDuration(*timeout)
		if err != nil || d <= 0 {
			return req, fmt.Errorf("invalid timeout %q (for example 90s, 30m or 1h)", *timeout)
		}
		req.Timeout = d
	}
	req.Op = "start"
	req.Command = command[0]
	if len(command) > 1 {
		quoted := make([]string, len(command))
		for i, arg := range command {
			quoted[i] = quote(arg)
		}
		req.Command = strings.Join(quoted, " ")
	}
	if len(req.Command) > maxCommandBytes {
		return req, fmt.Errorf("command is longer than %d bytes; put it in a script", maxCommandBytes)
	}
	return req, nil
}

var plainWord = regexp.MustCompile(`^[A-Za-z0-9_@%+=:,./-]+$`)

func quote(s string) string {
	if plainWord.MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
