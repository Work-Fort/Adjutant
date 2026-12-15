// SPDX-License-Identifier: Apache-2.0

package watch

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

// errUnsupported marks a CLI or server that does not know the called feature.
var errUnsupported = errors.New("not supported by this sharkfin CLI or server")

// runCLI runs one short sharkfin command, for at most timeout. The error has
// the CLI's message, and wraps errUnsupported when trying again is pointless.
func runCLI(ctx context.Context, sharkfinBin string, timeout time.Duration, args ...string) error {
	if sharkfinBin == "" {
		sharkfinBin = "sharkfin"
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, sharkfinBin, args...)
	cmd.WaitDelay = 500 * time.Millisecond // a child may keep the pipe open
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err == nil {
		return nil
	}
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	msg := strings.Join(strings.Fields(stderr.String()), " ")
	for _, s := range []string{"unknown command", "unknown flag", "(404", "(405"} {
		if strings.Contains(msg, s) {
			err = errUnsupported
		}
	}
	return fmt.Errorf("%s %s: %w (%s)", sharkfinBin, args[0], err, msg)
}
