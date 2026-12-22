// SPDX-License-Identifier: Apache-2.0

package workrecord

import (
	"context"
	"os/exec"

	"github.com/Work-Fort/Adjutant/acp/internal/spawn"
)

// gitCommand runs git in dir as a spawn.Tool with the tool environment plus
// extra (design wi_b3fc4cb1 §4). This file differs per module; the rest of the
// package is shared with the native module.
func gitCommand(ctx context.Context, dir string, extra []string, args ...string) *exec.Cmd {
	return spawn.Tool(ctx, "git", args, spawn.Options{Dir: dir, Env: extra})
}
