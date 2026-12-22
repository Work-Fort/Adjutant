// SPDX-License-Identifier: Apache-2.0

package workrecord

import (
	"context"
	"os"
	"os/exec"
)

// gitCommand runs git in dir with the runner environment plus extra. This file
// differs per module (the acp module uses spawn.Tool); the rest is shared.
func gitCommand(ctx context.Context, dir string, extra []string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), extra...)
	return cmd
}
