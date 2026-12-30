// SPDX-License-Identifier: Apache-2.0

package watch

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/Work-Fort/Adjutant/acp/internal/spawn"
)

// watchStopGrace bounds how long a cancelled watch may take to exit after SIGTERM.
const watchStopGrace = 2 * time.Second

// WaitOnce blocks until sharkfin delivers a burst of messages or ctx is cancelled.
//
// `sharkfin watch` advances --state-file per message, before printing it and up
// to one burst window before exiting. Anything it printed will not be delivered
// again, so the output is returned even alongside an error, and cancellation
// sends SIGTERM (a clean exit) rather than killing it mid-message.
func WaitOnce(ctx context.Context, sharkfinBin string, burst time.Duration, stateDir string) (string, error) {
	d, err := waitOnce(ctx, sharkfinBin, burst, stateDir, 0, nil)
	return d.text, err
}

// waitOnce is WaitOnce without the messages and reactions already in seen (nil =
// return all), which it moves on. since > 0 replaces the message ID in the state
// file; sharkfin still reads the reaction ID from the file and saves both there.
func waitOnce(ctx context.Context, sharkfinBin string, burst time.Duration, stateDir string, since int64, seen *watchCursor) (delivery, error) {
	if sharkfinBin == "" {
		sharkfinBin = "sharkfin"
	}
	if burst <= 0 {
		burst = 3 * time.Second
	}

	args := []string{"watch", "--once", "--burst", burst.String()}
	if stateDir != "" {
		if err := os.MkdirAll(stateDir, 0o700); err != nil {
			return delivery{}, fmt.Errorf("create watch state dir: %w", err)
		}
		args = append(args, "--state-file", filepath.Join(stateDir, watchStateFile))
	}

	if since > 0 {
		args = append(args, "--since", strconv.FormatInt(since, 10))
	}
	args = append(args, "--format", "json")
	cmd, err := spawn.Runner(ctx, sharkfinBin, args, spawn.Options{})
	if err != nil {
		return delivery{}, fmt.Errorf("%s watch: %w", sharkfinBin, err)
	}
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = watchStopGrace
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err = cmd.Run()
	out := formatNew(strings.TrimSpace(stdout.String()), seen)
	if err != nil {
		if ctx.Err() != nil {
			return out, ctx.Err()
		}
		return out, fmt.Errorf("%s watch: %w (%s)", sharkfinBin, err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}
