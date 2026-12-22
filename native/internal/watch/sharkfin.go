// SPDX-License-Identifier: Apache-2.0

package watch

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/Work-Fort/Adjutant/native/internal/spawn"
)

// watchStateFile is the file under ADJUTANT_STATE_DIR with the cursor of the
// watch loop: the ID of the last message it delivered.
const watchStateFile = "sharkfin-watch.state"

// watchStopGrace bounds how long a cancelled watch may take to exit after SIGTERM.
const watchStopGrace = 2 * time.Second

// WaitOnce blocks until sharkfin delivers a burst of messages or ctx is cancelled.
//
// `sharkfin watch` advances --state-file per message, before printing it and up
// to one burst window before exiting. Anything it printed will not be delivered
// again, so the output is returned even alongside an error, and cancellation
// sends SIGTERM (a clean exit) rather than killing it mid-message.
func WaitOnce(ctx context.Context, sharkfinBin string, burst time.Duration, stateDir string) (string, error) {
	if sharkfinBin == "" {
		sharkfinBin = "sharkfin"
	}
	if burst <= 0 {
		burst = 3 * time.Second
	}

	args := []string{"watch", "--once", "--burst", burst.String()}
	if stateDir != "" {
		if err := os.MkdirAll(stateDir, 0o700); err != nil {
			return "", fmt.Errorf("create watch state dir: %w", err)
		}
		args = append(args, "--state-file", filepath.Join(stateDir, watchStateFile))
	}

	args = append(args, "--format", "json")
	cmd := spawn.Runner(ctx, sharkfinBin, nil, args...)
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = watchStopGrace
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	out := formatBurst(strings.TrimSpace(stdout.String()))
	if err != nil {
		if ctx.Err() != nil {
			return out, ctx.Err()
		}
		return out, fmt.Errorf("%s watch: %w (%s)", sharkfinBin, err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}
