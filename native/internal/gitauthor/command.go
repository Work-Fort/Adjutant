// SPDX-License-Identifier: Apache-2.0

package gitauthor

import (
	"context"
	"os/exec"
)

// gitCommand runs git in dir. This file differs per module (the acp module
// starts git through spawn.Tool); the rest of the package is shared.
func gitCommand(ctx context.Context, dir string, env []string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir, cmd.Env = dir, env
	return cmd
}
