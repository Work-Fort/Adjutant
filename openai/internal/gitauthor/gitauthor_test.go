// SPDX-License-Identifier: Apache-2.0

package gitauthor

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
)

// isolated is an environment where git reads no system or user config.
func isolated(t *testing.T) (dir string, env []string) {
	t.Helper()
	home := t.TempDir()
	dir = t.TempDir()
	env = []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + home,
		"XDG_CONFIG_HOME=" + filepath.Join(home, ".config"),
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=" + filepath.Join(home, ".gitconfig"),
	}
	cmd := exec.Command("git", "init", "-q", dir)
	cmd.Env = env
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}
	return dir, env
}

func gitSet(t *testing.T, dir string, env []string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"config"}, args...)...)
	cmd.Dir, cmd.Env = dir, env
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git config %v: %v: %s", args, err, out)
	}
}

func TestResolveNothingSet(t *testing.T) {
	dir, env := isolated(t)
	a := Resolve(context.Background(), dir, "combine-dev", env)
	if a.Name != "combine-dev" || a.Email != "combine-dev@users.noreply.invalid" {
		t.Fatalf("author = %q <%q>", a.Name, a.Email)
	}
	want := []string{
		"GIT_AUTHOR_NAME=combine-dev",
		"GIT_COMMITTER_NAME=combine-dev",
		"GIT_AUTHOR_EMAIL=combine-dev@users.noreply.invalid",
		"GIT_COMMITTER_EMAIL=combine-dev@users.noreply.invalid",
	}
	if !slices.Equal(a.Env, want) {
		t.Fatalf("env = %q, want %q", a.Env, want)
	}

	// git can commit with it.
	run := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir, cmd.Env = dir, append(append([]string{}, env...), a.Env...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	run("-c", "commit.gpgsign=false", "-c", "user.useConfigOnly=true", "commit", "-q", "--allow-empty", "-m", "x")
}

func TestResolveEnvSet(t *testing.T) {
	dir, env := isolated(t)
	gitSet(t, dir, env, "user.name", "Config Name")
	env = append(env, "GIT_AUTHOR_NAME=Kaz Walker", "GIT_COMMITTER_EMAIL=me@kaz.codes")
	a := Resolve(context.Background(), dir, "combine-dev", env)
	if a.Name != "Kaz Walker" || a.Email != "me@kaz.codes" || len(a.Env) != 0 {
		t.Fatalf("author = %q <%q>, env %q", a.Name, a.Email, a.Env)
	}
}

func TestResolveGitConfigSet(t *testing.T) {
	dir, env := isolated(t)
	gitSet(t, dir, env, "user.name", "Repo Name")
	gitSet(t, dir, env, "--file", filepath.Join(envValue(env, "HOME"), ".gitconfig"), "user.email", "global@example.org")
	a := Resolve(context.Background(), dir, "combine-dev", env)
	if a.Name != "Repo Name" || a.Email != "global@example.org" || len(a.Env) != 0 {
		t.Fatalf("author = %q <%q>, env %q", a.Name, a.Email, a.Env)
	}
}

func TestResolveOnlyNameSet(t *testing.T) {
	for _, tc := range []struct {
		name   string
		config bool
		env    []string
	}{
		{name: "env", env: []string{"GIT_COMMITTER_NAME=Kaz Walker"}},
		{name: "config", config: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, env := isolated(t)
			if tc.config {
				gitSet(t, dir, env, "user.name", "Kaz Walker")
			}
			env = append(env, tc.env...)
			a := Resolve(context.Background(), dir, "combine-dev", env)
			want := []string{
				"GIT_AUTHOR_EMAIL=combine-dev@users.noreply.invalid",
				"GIT_COMMITTER_EMAIL=combine-dev@users.noreply.invalid",
			}
			if a.Name != "Kaz Walker" || a.Email != "combine-dev@users.noreply.invalid" || !slices.Equal(a.Env, want) {
				t.Fatalf("author = %q <%q>, env %q", a.Name, a.Email, a.Env)
			}
		})
	}
}

func TestResolveNoAgentName(t *testing.T) {
	dir, env := isolated(t)
	if a := Resolve(context.Background(), dir, "", env); len(a.Env) != 0 {
		t.Fatalf("env = %q, want none", a.Env)
	}
}

func envValue(env []string, key string) string {
	return lookup(env)(key)
}

func TestEmailLocalPart(t *testing.T) {
	for name, want := range map[string]string{
		"pylon-dev":      "pylon-dev@users.noreply.invalid",
		"Pylon Dev":      "pylon-dev@users.noreply.invalid",
		"  Pylon\tDev  ": "pylon-dev@users.noreply.invalid",
		"Zoë <x>@y":      "zo---x--y@users.noreply.invalid",
		"-a..b-":         "a.b@users.noreply.invalid",
		"":               "adjutant-worker@users.noreply.invalid",
		" @<> ":          "adjutant-worker@users.noreply.invalid",
		"agent_x+1":      "agent_x+1@users.noreply.invalid",
	} {
		if got := Email(name); got != want {
			t.Errorf("Email(%q) = %q, want %q", name, got, want)
		}
	}
}

func TestResolveDisplayNameEmailHasNoSpace(t *testing.T) {
	dir, env := isolated(t)
	a := Resolve(context.Background(), dir, "Pylon Dev", env)
	if a.Email != "pylon-dev@users.noreply.invalid" {
		t.Fatalf("email = %q", a.Email)
	}
	if !slices.Contains(a.Env, "GIT_AUTHOR_EMAIL=pylon-dev@users.noreply.invalid") {
		t.Fatalf("env = %q", a.Env)
	}
}
