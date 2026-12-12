// SPDX-License-Identifier: GPL-3.0-or-later

package watch

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// WaitOnce blocks until sharkfin delivers a burst of messages or ctx is cancelled.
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
		args = append(args, "--state-file", filepath.Join(stateDir, "sharkfin-watch.state"))
	}

	cmd := exec.CommandContext(ctx, sharkfinBin, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", fmt.Errorf("%s watch: %w (%s)", sharkfinBin, err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSpace(stdout.String()), nil
}
