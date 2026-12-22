// SPDX-License-Identifier: Apache-2.0

package wrapup

import (
	"context"
	"os"
	"os/exec"

	"github.com/Work-Fort/Adjutant/acp/internal/spawn"
)

// gitCommand runs git in dir as a spawn.Tool: repo hooks and config never run
// as the runner (design wi_b3fc4cb1 §4). env started from os.Environ(). This
// file differs per module; the rest of the package is shared with the native
// module.
func gitCommand(ctx context.Context, dir string, env []string, args ...string) *exec.Cmd {
	return spawn.Tool(ctx, "git", args, spawn.Options{Dir: dir, Base: env})
}

// defaultEnv is the environment of git when Options.Env is nil. gitCommand
// filters it through the tool allowlist.
func defaultEnv() []string { return os.Environ() }
