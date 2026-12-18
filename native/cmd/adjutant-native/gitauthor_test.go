// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"

	"github.com/Work-Fort/Adjutant/native/internal/config"
)

// A worker commits as ADJUTANT_AGENT_NAME, not as its Hive display name
// (wi_61968c58: "Pylon Dev <Pylon Dev@users.noreply.invalid>").
func TestWorkerAuthorIsAgentName(t *testing.T) {
	for _, k := range []string{"GIT_AUTHOR_NAME", "GIT_COMMITTER_NAME", "GIT_AUTHOR_EMAIL", "GIT_COMMITTER_EMAIL"} {
		t.Setenv(k, "")
	}
	home, dir := t.TempDir(), t.TempDir()
	gitEnv := []string{"HOME=" + home, "XDG_CONFIG_HOME=" + filepath.Join(home, ".config"), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + filepath.Join(home, ".gitconfig")}
	cmd := exec.Command("git", "init", "-q", dir)
	cmd.Env = gitEnv
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}
	cfg := config.Config{AgentName: "pylon-dev", Workspace: dir} // Hive would say "Pylon Dev"
	a := workerAuthor(context.Background(), cfg, gitEnv)
	if a.Name != "pylon-dev" || a.Email != "pylon-dev@users.noreply.invalid" {
		t.Fatalf("author = %s <%s>", a.Name, a.Email)
	}
	if !slices.Contains(a.Env, "GIT_AUTHOR_NAME=pylon-dev") || !slices.Contains(a.Env, "GIT_AUTHOR_EMAIL=pylon-dev@users.noreply.invalid") {
		t.Fatalf("env = %q", a.Env)
	}
}
