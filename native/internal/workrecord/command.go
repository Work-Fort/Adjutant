// SPDX-License-Identifier: Apache-2.0

package workrecord

import (
	"context"
	"os/exec"

	"github.com/Work-Fort/Adjutant/native/internal/spawn"
)

// gitCommand runs git in dir as a spawn.Tool with the tool environment plus
// extra. This file differs per module; the rest of the package is shared.
func gitCommand(ctx context.Context, dir string, extra []string, args ...string) *exec.Cmd {
	return spawn.Tool(ctx, dir, spawn.ToolEnv(extra...), "git", args...)
}
