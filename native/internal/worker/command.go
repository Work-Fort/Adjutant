// SPDX-License-Identifier: Apache-2.0

package worker

import (
	"context"
	"os/exec"

	"github.com/Work-Fort/Adjutant/native/internal/spawn"
)

// flowCommand runs the flow CLI as a spawn.Runner helper (design wi_b3fc4cb1
// §4). This file differs per module; the rest of the package is shared.
func flowCommand(ctx context.Context, bin string, args ...string) *exec.Cmd {
	return spawn.Runner(ctx, bin, nil, args...)
}
