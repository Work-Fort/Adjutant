// SPDX-License-Identifier: Apache-2.0

package worker

import (
	"context"
	"os/exec"

	"github.com/Work-Fort/Adjutant/acp/internal/spawn"
)

// flowCommand runs the flow CLI as a spawn.Runner helper (design wi_b3fc4cb1
// §4). If the binary is refused or not found, the command fails to start with
// that error. This file differs per module; the rest of the package is shared
// with the native module.
func flowCommand(ctx context.Context, bin string, args ...string) *exec.Cmd {
	cmd, err := spawn.Runner(ctx, bin, args, spawn.Options{})
	if err != nil {
		// Start returns Err without starting anything.
		cmd = &exec.Cmd{Path: bin, Args: append([]string{bin}, args...), Err: err}
	}
	return cmd
}
