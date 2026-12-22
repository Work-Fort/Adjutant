// SPDX-License-Identifier: Apache-2.0

// Package gitauthor gives a worker a git author when its VM has none, so that
// the first commit of the agent does not fail with "unable to auto-detect
// email address".
package gitauthor

import (
	"context"
	"strings"
	"time"

	"github.com/Work-Fort/Adjutant/acp/internal/spawn"
)

// Author is the name and email the worker commits with, and the environment
// variables that were missing for them.
type Author struct {
	Name  string
	Email string
	// Env is the GIT_AUTHOR_* and GIT_COMMITTER_* variables to add to the
	// environment of the agent ("KEY=value"); empty if an author is configured.
	Env []string
}

// Email is the address of a worker that has no configured one. Its local part
// is agentName lowercased, with whitespace and characters not valid in an
// email local part replaced by "-", runs of "." made one and leading and
// trailing "-" and "." trimmed; "adjutant-worker" if nothing is left.
func Email(agentName string) string {
	return LocalPart(agentName) + "@users.noreply.invalid"
}

// LocalPart is the email local part Email makes of name.
func LocalPart(name string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(name)) {
		if localPartRune(r) {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	s := strings.Trim(b.String(), "-")
	for strings.Contains(s, "..") {
		s = strings.ReplaceAll(s, "..", ".")
	}
	s = strings.Trim(s, ".-")
	if s == "" {
		return "adjutant-worker"
	}
	return s
}

// localPartRune reports whether r may be in an unquoted email local part
// (RFC 5322 atext, plus "."), lowercase ASCII only.
func localPartRune(r rune) bool {
	switch {
	case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
		return true
	}
	return strings.ContainsRune("!#$%&'*+/=?^_`{|}~.-", r)
}

// Resolve finds what is missing of the git author in the workspace dir. A name
// is configured if GIT_AUTHOR_NAME or GIT_COMMITTER_NAME is set in env, or
// `git config user.name` (any scope git reads with env) is set in dir, and
// likewise for the email. What is configured is kept; what is not is the agent
// name and Email(agentName). env is the environment the agent's git runs with
// ("KEY=value", later entries win); getenv reads from it.
func Resolve(ctx context.Context, dir, agentName string, env []string) Author {
	getenv := lookup(env)
	a := Author{Name: agentName, Email: Email(agentName)}
	if agentName == "" {
		return a
	}
	if v := first(getenv("GIT_AUTHOR_NAME"), getenv("GIT_COMMITTER_NAME"), gitConfig(ctx, dir, env, "user.name")); v != "" {
		a.Name = v
	} else {
		a.Env = append(a.Env, "GIT_AUTHOR_NAME="+agentName, "GIT_COMMITTER_NAME="+agentName)
	}
	if v := first(getenv("GIT_AUTHOR_EMAIL"), getenv("GIT_COMMITTER_EMAIL"), gitConfig(ctx, dir, env, "user.email")); v != "" {
		a.Email = v
	} else {
		a.Env = append(a.Env, "GIT_AUTHOR_EMAIL="+a.Email, "GIT_COMMITTER_EMAIL="+a.Email)
	}
	return a
}

func first(vals ...string) string {
	for _, v := range vals {
		if v = strings.TrimSpace(v); v != "" {
			return v
		}
	}
	return ""
}

func lookup(env []string) func(string) string {
	m := make(map[string]string, len(env))
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok {
			m[k] = v
		}
	}
	return func(k string) string { return m[k] }
}

// gitConfig is the value git reads for key in dir, "" if none or on error.
func gitConfig(ctx context.Context, dir string, env []string, key string) string {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := spawn.Tool(ctx, "git", []string{"config", "--get", key}, spawn.Options{
		Dir:  dir,
		Base: env,
		Env:  []string{"GIT_TERMINAL_PROMPT=0", "GIT_OPTIONAL_LOCKS=0"},
	})
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}
