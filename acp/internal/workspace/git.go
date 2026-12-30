// SPDX-License-Identifier: Apache-2.0

package workspace

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/Work-Fort/Adjutant/acp/internal/spawn"
)

// GitEnv returns base Git environment overrides that prevent interactive hangs
// and isolate system config, plus optional SSH deploy key or file-backed askpass.
func GitEnv(stateDir, sshKeyFile, tokenFile string) ([]string, error) {
	env := []string{
		"GIT_TERMINAL_PROMPT=0",
		"GIT_CONFIG_NOSYSTEM=1",
	}

	if sshKeyFile != "" {
		env = append(env, fmt.Sprintf(
			"GIT_SSH_COMMAND=ssh -i %s -o BatchMode=yes -o IdentitiesOnly=yes -o StrictHostKeyChecking=accept-new",
			shellQuote(sshKeyFile),
		))
	}

	if tokenFile != "" {
		helperDir := stateDir
		if helperDir == "" {
			helperDir = os.TempDir()
		}
		if err := os.MkdirAll(helperDir, 0o700); err != nil {
			return nil, fmt.Errorf("create git askpass dir: %w", err)
		}
		helperPath := filepath.Join(helperDir, "git-askpass.sh")
		script := fmt.Sprintf("#!/bin/sh\ncase \"$1\" in\n  *Username*) printf '%%s\\n' 'x-access-token' ;;\n  *) tr -d '\\r\\n' < %s ;;\nesac\n", shellQuote(tokenFile))
		// 0750: in a split-UID run the directory is runner:tool-group and git
		// runs as the tool user, which only needs to read and run it.
		if err := os.WriteFile(helperPath, []byte(script), 0o750); err != nil {
			return nil, fmt.Errorf("write git askpass helper: %w", err)
		}
		if err := os.Chmod(helperPath, 0o750); err != nil {
			return nil, fmt.Errorf("chmod git askpass helper: %w", err)
		}
		env = append(env, "GIT_ASKPASS="+helperPath)
	}

	return env, nil
}

// Sync clones repoURL into workspaceDir (if not yet cloned) or fetches updates.
// The workspace belongs to the tool user and may be closed to the runner (mode
// 0700), so every look at it and every folder made for it goes through a tool
// child: a runner-side stat would take "permission denied" for "no repository".
func Sync(ctx context.Context, workspaceDir, repoURL, branch, stateDir, sshKeyFile, tokenFile string) error {
	if repoURL == "" {
		return mkdirAll(ctx, workspaceDir)
	}

	gitEnv, err := GitEnv(stateDir, sshKeyFile, tokenFile)
	if err != nil {
		return err
	}
	baseEnv := append(os.Environ(), gitEnv...)

	// Looks at this path only, never at a parent's repository, and accepts a
	// .git folder as well as the .git file of a worktree.
	gitMarker := filepath.Join(workspaceDir, ".git")
	if err := runGit(ctx, baseEnv, "rev-parse", "--resolve-git-dir", gitMarker); err == nil {
		return runGit(ctx, baseEnv, "-C", workspaceDir, "fetch", "--prune", "origin")
	}

	if err := mkdirAll(ctx, filepath.Dir(workspaceDir)); err != nil {
		return fmt.Errorf("create workspace parent: %w", err)
	}

	args := []string{"clone"}
	if branch != "" {
		args = append(args, "--branch", branch)
	}
	args = append(args, repoURL, workspaceDir)
	return runGit(ctx, baseEnv, args...)
}

// mkdirAll makes dir and its missing parents as the tool user, who then owns
// them. An existing folder is left as it is.
func mkdirAll(ctx context.Context, dir string) error {
	if out, err := spawn.Tool(ctx, "mkdir", []string{"-p", "--", dir}, spawn.Options{}).CombinedOutput(); err != nil {
		return fmt.Errorf("mkdir %s: %w (%s)", dir, err, strings.TrimSpace(string(out)))
	}
	return nil
}

func runGit(ctx context.Context, env []string, args ...string) error {
	cmd := spawn.Tool(ctx, "git", args, spawn.Options{Base: env})
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("git %s: %w (%s)", strings.Join(args, " "), err, strings.TrimSpace(out.String()))
	}
	return nil
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
