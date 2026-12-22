// SPDX-License-Identifier: Apache-2.0

package wrapup

import (
	"context"
	"os"
	"os/exec"
)

// gitCommand runs git in dir. This file differs per module (the acp module
// starts git through spawn.Tool); the rest of the package is shared.
func gitCommand(ctx context.Context, dir string, env []string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir, cmd.Env = dir, env
	return cmd
}

// defaultEnv is the environment of git when Options.Env is nil.
func defaultEnv() []string { return os.Environ() }
