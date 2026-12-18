// SPDX-License-Identifier: Apache-2.0

// Package shell builds the bash processes the runner starts for the agent, so
// that the bash tool and background jobs run in the same environment.
package shell

import (
	"context"
	"os"
	"os/exec"
	"syscall"
	"time"
)

// Command returns `bash -lc command` in workspace with the runner's environment
// plus extraEnv. It runs in its own process group, which is killed when ctx ends.
func Command(ctx context.Context, workspace string, extraEnv []string, command string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "bash", "-lc", command)
	if workspace != "" {
		cmd.Dir = workspace
	}
	cmd.Env = append(os.Environ(), extraEnv...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = 3 * time.Second
	cmd.Cancel = func() error {
		if err := KillGroup(cmd); err == nil {
			return nil
		}
		return cmd.Process.Kill()
	}
	return cmd
}

// KillGroup kills what is left of the process group of a started cmd.
func KillGroup(cmd *exec.Cmd) error {
	if cmd.Process == nil || cmd.Process.Pid <= 0 {
		return nil
	}
	return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
}
