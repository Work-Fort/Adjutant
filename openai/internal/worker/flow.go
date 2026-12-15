// SPDX-License-Identifier: Apache-2.0

// Package worker checks whether the Flow work item of a one-shot ephemeral
// worker was handed in. handin.go is the same file as in the acp module.
package worker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

// callTimeout bounds each individual flow CLI invocation.
const callTimeout = 30 * time.Second

// Options controls how the flow CLI is invoked.
type Options struct {
	// FlowBin is the flow CLI executable (default "flow").
	FlowBin string
	// WorkItemID is the assigned work item (required).
	WorkItemID string
	// Attempts bounds the reads of the item, Interval is the delay between them.
	Attempts int
	Interval time.Duration
	// Logf receives concise diagnostics; may be nil.
	Logf func(string, ...any)
}

// ErrInvalidResponse marks flow output that could not be used.
var ErrInvalidResponse = errors.New("invalid flow response")

// runFlow runs the flow CLI. Credentials are inherited from the environment
// (FLOW_*); nothing secret goes in argv.
func runFlow(ctx context.Context, bin string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, append([]string{"-l", "disabled"}, args...)...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		detail := strings.TrimSpace(stderr.String())
		detail = detail[strings.LastIndexByte(detail, '\n')+1:]
		return nil, fmt.Errorf("%w: %.300s", err, detail)
	}
	return out, nil
}
