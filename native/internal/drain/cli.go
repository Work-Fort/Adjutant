// SPDX-License-Identifier: Apache-2.0

package drain

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"time"
)

// MultiCallName is the runtime-independent name every image links to its runner binary.
const MultiCallName = "adjutant"

const usage = `Usage: adjutant drain [--status | --cancel] [--json]

Ask the runner to finish its current turn and then stay idle so it can be
replaced. Every form returns immediately and prints the resulting state
(running, draining or drained).

  --status   print the current state without changing it
  --cancel   cancel the drain and return to normal work
  --json     print a JSON object instead of one word: state, since,
             profile_revision (applied Hive profile, 0 = none), ready (the
             agent started with that configuration), error (if it could
             not start) and healthy (the agent gets work done). If healthy
             is false, also unhealthy_reason (starting, start_failed,
             sign_in, provider_limit, prompt_failed, watch_stalled or
             cron_failed), unhealthy_since and unhealthy_detail. Always
             also auth_refs and secret_refs: the names (never the
             contents) of the credential refs mounted right now under ADJUTANT_AUTH_SHARE_DIR (folders with at least
             one non-empty file) and ADJUTANT_SECRETS_DIR (non-empty files)
`

// seeAlso follows usage in every help text.
const seeAlso = `
See also: adjutant skills list (built-in guides for agents)
          adjutant bg --help (background jobs, adjutant-native only)
          adjutant cron --help (reminders, repeating or one-time)
          adjutant check (one-shot provider test)
          adjutant version
`

// statusJSON is the output of --json.
type statusJSON struct {
	State           State     `json:"state"`
	Since           time.Time `json:"since,omitzero"`
	ProfileRevision int64     `json:"profile_revision"`
	Ready           bool      `json:"ready"`
	Error           string    `json:"error,omitempty"`
	Health
	AuthRefs   []string `json:"auth_refs"`
	SecretRefs []string `json:"secret_refs"`
}

// Dispatch handles `drain` for argv. handled is false when argv should start
// the runner instead. Invoked as `adjutant`, anything but a known subcommand is
// a usage error, so a typo can never start a second runner.
func Dispatch(argv []string, getenv func(string) string, stdout, stderr io.Writer) (code int, handled bool) {
	if len(argv) > 1 && argv[1] == "drain" {
		return RunCLI(argv[2:], getenv, stdout, stderr), true
	}
	if len(argv) > 0 && filepath.Base(argv[0]) == MultiCallName {
		fmt.Fprint(stderr, usage+seeAlso)
		if len(argv) == 2 && (argv[1] == "-h" || argv[1] == "--help" || argv[1] == "help") {
			return 0, true
		}
		return 2, true
	}
	return 0, false
}

// RunCLI runs `adjutant drain` with args and returns the exit code: 0 with the
// state on stdout, 1 when the runner is unreachable or refuses, 2 on usage errors.
func RunCLI(args []string, getenv func(string) string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("adjutant drain", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprint(stderr, usage+seeAlso) }
	status := fs.Bool("status", false, "")
	cancel := fs.Bool("cancel", false, "")
	asJSON := fs.Bool("json", false, "")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() > 0 || (*status && *cancel) {
		fmt.Fprint(stderr, usage)
		return 2
	}
	if strings.TrimSpace(getenv("FLOW_WORK_ITEM_ID")) != "" {
		fmt.Fprintf(stderr, "adjutant drain: %s\n", WorkerRefusal)
		return 1
	}

	action := actionDrain
	switch {
	case *status:
		action = actionStatus
	case *cancel:
		action = actionCancel
	}
	resp, err := call(SocketPath(getenv), action)
	if err != nil {
		fmt.Fprintf(stderr, "adjutant drain: %v\n", err)
		return 1
	}
	if *asJSON {
		// Never null: absent keys mean an older runner, [] means none mounted.
		authRefs, secretRefs := resp.AuthRefs, resp.SecretRefs
		if authRefs == nil {
			authRefs = []string{}
		}
		if secretRefs == nil {
			secretRefs = []string{}
		}
		_ = json.NewEncoder(stdout).Encode(statusJSON{
			State: resp.State, Since: resp.Since, ProfileRevision: resp.ProfileRevision,
			Ready: resp.Ready, Error: resp.BootError, Health: resp.Health,
			AuthRefs: authRefs, SecretRefs: secretRefs,
		})
	} else {
		fmt.Fprintln(stdout, resp.State)
	}
	return 0
}
