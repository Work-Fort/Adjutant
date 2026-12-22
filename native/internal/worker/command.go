// SPDX-License-Identifier: Apache-2.0

package worker

import (
	"context"
	"os/exec"
)

// flowCommand runs the flow CLI. This file differs per module (the acp
// module uses spawn.Runner); the rest of the package is shared.
func flowCommand(ctx context.Context, bin string, args ...string) *exec.Cmd {
	return exec.CommandContext(ctx, bin, args...)
}
