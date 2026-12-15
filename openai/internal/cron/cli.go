// SPDX-License-Identifier: Apache-2.0

package cron

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/Work-Fort/Adjutant/openai/internal/drain"
)

// Action is the control socket action answered by Manager.Handle.
const Action = "cron"

const usage = `Usage: adjutant cron add [--name N] (--every 1h | --schedule "0 * * * *") -- <prompt>
       adjutant cron list
       adjutant cron rm <id>

Set a recurring reminder for yourself. add prints the schedule ID and returns at
once; the runner sends you the prompt each time the schedule fires, after your
current turn if you are busy. Do not wait or poll for it.

  --every      interval such as 30m, 1h30m or 24h, counted from now
  --schedule   quoted cron expression in UTC: minute hour day-of-month month
               day-of-week, for example "0 9 * * MON-FRI"
  list         show your schedules
  rm           remove a schedule; it repeats until then, also across restarts
`

type cliRequest struct {
	Op     string        `json:"op"` // add, list or rm
	ID     string        `json:"id,omitempty"`
	Name   string        `json:"name,omitempty"`
	Every  time.Duration `json:"every,omitempty"`
	Expr   string        `json:"schedule,omitempty"`
	Prompt string        `json:"prompt,omitempty"`
}

// Handle answers a control socket request from RunCLI with a list of schedules.
func (m *Manager) Handle(payload json.RawMessage) (any, error) {
	var req cliRequest
	if err := json.Unmarshal(payload, &req); err != nil {
		return nil, err
	}
	var list []Schedule
	var s Schedule
	var err error
	switch req.Op {
	case "add":
		s, err = m.Add(req.Name, req.Every, req.Expr, req.Prompt)
		list = []Schedule{s}
	case "rm":
		s, err = m.Remove(req.ID)
		list = []Schedule{s}
	case "list":
		list = m.List()
	default:
		err = fmt.Errorf("unknown schedule operation %q", req.Op)
	}
	if err != nil {
		return nil, err
	}
	for i := range list {
		list[i].Prompt = oneLine(list[i].Prompt)
	}
	return list, nil
}

// RunCLI runs `adjutant cron` with args and returns the exit code: 0 on success,
// 1 when the runner is unreachable or refuses, 2 on usage errors.
func RunCLI(args []string, getenv func(string) string, stdout, stderr io.Writer) int {
	req, err := parseArgs(args)
	if errors.Is(err, flag.ErrHelp) {
		fmt.Fprint(stdout, usage)
		return 0
	}
	if err != nil {
		fmt.Fprintf(stderr, "adjutant cron: %v\n%s", err, usage)
		return 2
	}
	var list []Schedule
	err = drain.Call(drain.SocketPath(getenv), Action, req, &list)
	if err == nil && req.Op != "list" && len(list) != 1 {
		err = errors.New("unexpected answer from the runner")
	}
	if err != nil {
		fmt.Fprintf(stderr, "adjutant cron: %v\n", err)
		return 1
	}

	switch req.Op {
	case "add":
		fmt.Fprintln(stdout, list[0].ID)
		fmt.Fprintf(stderr, "Scheduled: %s, first at %s. You get a message each time; do not wait for it.\n", list[0].timing(), stamp(list[0].Next))
	case "rm":
		fmt.Fprintf(stdout, "%s removed\n", list[0].ID)
	case "list":
		if len(list) == 0 {
			fmt.Fprintln(stdout, "no schedules")
			break
		}
		w := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
		fmt.Fprintln(w, "ID\tNAME\tREPEATS\tNEXT\tLAST\tPROMPT")
		for _, s := range list {
			name := s.Name
			if name == "" {
				name = "-"
			}
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n", s.ID, name, s.timing(), stamp(s.Next), stamp(s.LastFired), s.Prompt)
		}
		_ = w.Flush()
	}
	return 0
}

func parseArgs(args []string) (cliRequest, error) {
	var req cliRequest
	if len(args) == 0 {
		return req, errors.New("no subcommand given")
	}
	req.Op = args[0]
	args = args[1:]
	switch req.Op {
	case "help", "-h", "--help":
		return req, flag.ErrHelp
	case "list", "rm":
		if len(args) == 1 && (args[0] == "-h" || args[0] == "--help") {
			return req, flag.ErrHelp
		}
		if req.Op == "list" && len(args) != 0 {
			return req, errors.New("list takes no arguments")
		}
		if req.Op == "rm" {
			if len(args) != 1 {
				return req, errors.New("rm takes one schedule ID")
			}
			req.ID = args[0]
		}
		return req, nil
	case "add":
	default:
		return req, fmt.Errorf("unknown subcommand %q", req.Op)
	}

	options, prompt := args, []string(nil)
	if i := slices.Index(args, "--"); i >= 0 {
		options, prompt = args[:i], args[i+1:]
	}
	fs := flag.NewFlagSet("adjutant cron add", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&req.Name, "name", "", "")
	fs.StringVar(&req.Expr, "schedule", "", "")
	every := fs.String("every", "", "")
	if err := fs.Parse(options); err != nil {
		return req, err
	}
	req.Expr = strings.Join(strings.Fields(req.Expr), " ")
	req.Prompt = strings.TrimSpace(strings.Join(prompt, " "))
	switch {
	case fs.NArg() > 0:
		return req, fmt.Errorf("unexpected argument %q (quote the cron expression; the prompt goes after --)", fs.Arg(0))
	case (*every != "") == (req.Expr != ""):
		return req, errors.New("give either --every or --schedule")
	case req.Prompt == "":
		return req, errors.New("no prompt given after --")
	}
	if *every != "" {
		d, err := time.ParseDuration(*every)
		if err != nil || d <= 0 {
			return req, fmt.Errorf("invalid interval %q (for example 30m, 1h or 24h)", *every)
		}
		req.Every = d
	}
	return req, nil
}
