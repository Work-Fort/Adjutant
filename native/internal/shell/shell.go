// SPDX-License-Identifier: Apache-2.0

// Package shell builds the bash processes the runner starts for the agent, so
// that the bash tool and background jobs run in the same environment.
package shell

import (
	"context"
	"os/exec"
	"sync/atomic"
	"time"

	"github.com/Work-Fort/Adjutant/native/internal/hold"
	"github.com/Work-Fort/Adjutant/native/internal/spawn"
)

var gate atomic.Pointer[hold.Gate]

// SetGate makes Start ask g: a Flow hold on the runner refuses new processes
// and kills the running ones with their descendants.
func SetGate(g *hold.Gate) { gate.Store(g) }

// Start starts cmd through the runner's hold gate (see SetGate): refused once
// a Flow hold latched admission, and tracked, with its descendants, until done
// is called after Wait.
func Start(cmd *exec.Cmd, name string) (done func(), err error) {
	return gate.Load().Start(cmd, name)
}

// Command returns `bash -lc command` in workspace as a spawn.Tool, with the
// allowlisted tool environment plus extraEnv. It runs in its own process
// group, which is killed when ctx ends.
func Command(ctx context.Context, workspace string, extraEnv []string, command string) *exec.Cmd {
	cmd := spawn.Tool(ctx, workspace, spawn.ToolEnv(extraEnv...), "bash", "-lc", command)
	cmd.WaitDelay = 3 * time.Second
	return cmd
}

// KillGroup kills what is left of the process group of a started cmd.
func KillGroup(cmd *exec.Cmd) error { return spawn.KillGroup(cmd) }
