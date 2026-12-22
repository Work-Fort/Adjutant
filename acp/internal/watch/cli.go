// SPDX-License-Identifier: Apache-2.0

package watch

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Work-Fort/Adjutant/acp/internal/spawn"
)

// errUnsupported marks a CLI or server that does not know the called feature.
var errUnsupported = errors.New("not supported by this sharkfin CLI or server")

// errForbidden marks a call that Sharkfin's policy refuses for this identity.
// An expired or wrong key (401) is not this: it may be fixed while running.
var errForbidden = errors.New("forbidden by sharkfin policy for this identity")

// permanent tells whether trying the same call again is pointless until the
// next start.
func permanent(err error) bool {
	return errors.Is(err, errUnsupported) || errors.Is(err, errForbidden)
}

// runCLI runs one short sharkfin command, for at most timeout. The error has
// the CLI's message, and wraps errUnsupported or errForbidden when trying
// again is pointless.
func runCLI(ctx context.Context, sharkfinBin string, timeout time.Duration, args ...string) error {
	if sharkfinBin == "" {
		sharkfinBin = "sharkfin"
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd, err := spawn.Runner(ctx, sharkfinBin, args, spawn.Options{})
	if err != nil {
		return err
	}
	cmd.WaitDelay = 500 * time.Millisecond // a child may keep the pipe open
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	err = cmd.Run()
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
	// The CLI prints e.g. "request failed (403 Forbidden): {"error": "forbidden
	// by policy"}"; the server also says "permission denied by policy: write".
	if strings.Contains(msg, "(403 Forbidden)") && strings.Contains(msg, "by policy") {
		return fmt.Errorf("%s %s: %w (%s); the CLI most likely used identity %s",
			sharkfinBin, args[0], errForbidden, msg, runnerIdentityHint())
	}
	return fmt.Errorf("%s %s: %w (%s)", sharkfinBin, args[0], err, msg)
}
