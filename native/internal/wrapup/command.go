// SPDX-License-Identifier: Apache-2.0

package wrapup

import (
	"context"
	"os/exec"

	"github.com/Work-Fort/Adjutant/native/internal/spawn"
)

// gitCommand runs git in dir as a spawn.Tool: repo hooks and config never run
// as the runner (design wi_b3fc4cb1 §4). This file differs per module; the
// rest of the package is shared with the acp module.
func gitCommand(ctx context.Context, dir string, env []string, args ...string) *exec.Cmd {
	return spawn.Tool(ctx, dir, env, "git", args...)
}

// defaultEnv is the environment of git when Options.Env is nil.
func defaultEnv() []string { return spawn.ToolEnv() }
