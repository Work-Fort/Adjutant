// SPDX-License-Identifier: Apache-2.0

// Package check defines what a one-shot provider test (--check) reports. The
// acp and openai modules hold the same copy of this package.
package check

import (
	"encoding/json"
	"io"
	"strings"
	"time"
)

// Command is the subcommand form of --check, as in `adjutant check`.
const Command = "check"

// DefaultTimeout bounds the whole test.
const DefaultTimeout = 60 * time.Second

// Result is the outcome of a test. The names and exit codes are a contract
// with Flow: do not change them.
type Result string

const (
	OK             Result = "ok"
	Failed         Result = "failed" // any other reason, also a signal
	SignInRejected Result = "sign_in_rejected"
	ModelNotFound  Result = "model_not_found"
	Unreachable    Result = "unreachable"
	LimitReached   Result = "limit_reached"
	ToolMissing    Result = "tool_missing"
	Timeout        Result = "timeout"
)

// ExitConfig is the exit code for an invalid configuration, whose result is
// Failed.
const ExitConfig = 2

// ExitCode returns the process exit code for r.
func (r Result) ExitCode() int {
	switch r {
	case OK:
		return 0
	case SignInRejected:
		return 77 // worker.ExitSignIn
	case ModelNotFound:
		return 78
	case Unreachable:
		return 79
	case LimitReached:
		return 80
	case ToolMissing:
		return 81
	case Timeout:
		return 82
	}
	return 1
}

// Report is the only output on stdout. The fields but Result are empty if the
// configuration does not tell them.
type Report struct {
	Result   Result `json:"result"`
	Provider string `json:"provider"`
	Harness  string `json:"harness"`
	Model    string `json:"model"`
}

// Write prints r as one JSON line.
func (r Report) Write(w io.Writer) {
	_ = json.NewEncoder(w).Encode(r)
}

// Requested reports whether args ask for a test, for command lines that do not
// parse.
func Requested(args []string) bool {
	for _, a := range args {
		if name, ok := strings.CutPrefix(a, "-"); ok && strings.TrimPrefix(name, "-") == Command {
			return true
		}
	}
	return false
}

// Lookup returns lookup without the variables that a test ignores: those of a
// work item, the auth keeper, and Hive if HIVE_URL is not set.
func Lookup(lookup func(string) (string, bool)) func(string) (string, bool) {
	hiveURL, _ := lookup("HIVE_URL")
	noHive := strings.TrimSpace(hiveURL) == ""
	return Without(func(key string) (string, bool) {
		if noHive && strings.HasPrefix(key, "HIVE_") {
			return "", false
		}
		return lookup(key)
	}, "FLOW_WORK_ITEM_ID", "FLOW_INSTANCE_ID", "ADJUTANT_AUTH_KEEPER")
}

// Without returns lookup without keys.
func Without(lookup func(string) (string, bool), keys ...string) func(string) (string, bool) {
	return func(key string) (string, bool) {
		for _, k := range keys {
			if k == key {
				return "", false
			}
		}
		return lookup(key)
	}
}
