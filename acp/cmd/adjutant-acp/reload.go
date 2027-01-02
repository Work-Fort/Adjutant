// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/Work-Fort/Adjutant/acp/internal/config"
	"github.com/Work-Fort/Adjutant/acp/internal/hive"
	"github.com/Work-Fort/Adjutant/acp/internal/profileboot"
	"github.com/Work-Fort/Adjutant/acp/internal/runtimeswitch"
)

// profileCheckTimeout bounds the Hive request before a turn.
const profileCheckTimeout = 5 * time.Second

// profileReloader applies a Hive profile saved with apply_immediately: false
// at the next turn boundary of a persistent runner. Hive bumps the
// profile_revision without replacing the VM; the runner applies what it can
// in place and keeps running on its profile otherwise. A nil profileReloader
// does nothing.
type profileReloader struct {
	// Fetch returns Hive's current profile (nil: none).
	Fetch func(ctx context.Context) (*config.Profile, error)
	// Applied returns the profile_revision the runner runs on.
	Applied func() int64
	// Apply switches to p, or returns why it cannot without a replacement. On
	// error the runner must still run on its applied profile.
	Apply func(ctx context.Context, p *config.Profile) error
	// Skipped tells Hive which profile the runner still runs on after Apply
	// refused a revision (nil: nobody is told). It is called once per skipped
	// revision and must not block.
	Skipped func(ctx context.Context)
	// Switch hands the agent to the runtime a profile names when this
	// runner does not serve it (handOff; nil: never). It returns true when
	// it handed over; Switched then reports true and the runner returns
	// runtimeswitch.ExitCode from run.
	Switch func(runtime string) bool
	// Rejected is called when Fetch returns Hive rejecting the agent's
	// authorization (HTTP 401 or 403, hive.AuthorizationRejected), unlike an
	// outage, which the poll tolerates (nil: nothing).
	Rejected func()
	Timeout  time.Duration
	Logf     func(string, ...any)

	skipped  int64  // revision that cannot be applied in place
	switched bool   // Switch handed the agent to the other runtime
	fetchErr string // last logged fetch failure
}

// Switched reports whether Check handed the agent to the other runtime; the
// runner then returns runtimeswitch.ExitCode from run.
func (r *profileReloader) Switched() bool {
	return r != nil && r.switched
}

// Check applies a new profile_revision, if Hive has one. It fails open: a
// Hive that cannot be reached never delays a turn by more than Timeout. It
// reports whether the runner switched to another profile.
func (r *profileReloader) Check(ctx context.Context) bool {
	if r == nil || r.switched {
		return false
	}
	timeout := r.Timeout
	if timeout <= 0 {
		timeout = profileCheckTimeout
	}
	fetchCtx, cancel := context.WithTimeout(ctx, timeout)
	p, err := r.Fetch(fetchCtx)
	cancel()
	if err != nil {
		if ctx.Err() != nil {
			return false
		}
		if hive.AuthorizationRejected(err) && r.Rejected != nil {
			r.Rejected()
		}
		if msg := profileboot.Sanitize(err); msg != r.fetchErr {
			r.fetchErr = msg
			r.Logf("checking Hive for a new profile failed; keeping profile_revision %d: %s", r.Applied(), msg)
		}
		return false
	}
	r.fetchErr = ""
	if p == nil || p.ProfileRevision <= 0 {
		return false
	}
	revision, applied := p.ProfileRevision, r.Applied()
	if revision == applied || revision == r.skipped {
		return false
	}
	if r.Switch != nil && r.Switch(p.Runtime) {
		r.switched = true
		return false
	}
	if err := r.Apply(ctx, p); err != nil {
		r.skipped = revision
		r.Logf("Hive profile_revision %d cannot be applied in place, keeping profile_revision %d: %s. It needs a Hive replacement (save the profile with apply_immediately: true, or POST /v1/agents/:id/replace)",
			revision, applied, profileboot.Sanitize(err))
		if r.Skipped != nil {
			r.Skipped(ctx)
		}
		return false
	}
	r.skipped = 0
	return true
}

// appliedProfile is what Hive is told the runner runs on.
func appliedProfile(cfg config.Config) hive.AppliedProfile {
	return hive.AppliedProfile{
		AppliedProfileRevision: cfg.ProfileRevision,
		Runtime:                config.RuntimeName,
		Runtimes:               runtimeswitch.Served(os.Getenv, config.RuntimeName),
		Harness:                cfg.ACPMode,
		Model:                  cfg.Model,
	}
}

// sameAgent reports whether a and b start the same agent program.
func sameAgent(a, b config.Config) bool {
	return a.ACPMode == b.ACPMode && a.ACPBin == b.ACPBin && slices.Equal(a.ACPArgs, b.ACPArgs)
}

// sameAccount reports whether a and b give the agent the same credentials.
// It is credential-scoped on purpose: the Allot slugs (AllotAccount,
// AllotProvider) only feed the prompt_done hook, so a revision that changes
// only them is applied in place without restarting the live session.
func sameAccount(a, b config.Config) bool {
	return a.Account == b.Account && a.Provider == b.Provider &&
		a.ClaudeCredentialsFile == b.ClaudeCredentialsFile && a.AnthropicAPIKey == b.AnthropicAPIKey &&
		a.GeminiTokenFile == b.GeminiTokenFile &&
		a.CopilotGitHubTokenFile == b.CopilotGitHubTokenFile && a.CopilotGitHubToken == b.CopilotGitHubToken &&
		a.GrokAuthFile == b.GrokAuthFile && a.XAIAPIKey == b.XAIAPIKey
}

// claudeCodeVersionChanged reports whether next runs another Claude Code
// version than old (another pin, or the pin got or lost its installed
// version) with the same harness, account and connector arguments: only the
// programs differ, so Claude Code is restarted on the new version.
func claudeCodeVersionChanged(old, next config.Config) bool {
	return old.Harness() == config.HarnessClaude && next.Harness() == config.HarnessClaude &&
		sameAccount(old, next) && slices.Equal(old.ACPArgs, next.ACPArgs) &&
		(old.ClaudeCodeExecutable != next.ClaudeCodeExecutable || old.ACPBin != next.ACPBin)
}

// claudeCodeVersionName names the Claude Code version cfg runs, for the log.
func claudeCodeVersionName(cfg config.Config) string {
	if cfg.ClaudeCodeVersion != "" {
		return cfg.ClaudeCodeVersion
	}
	return "the default"
}

// claudeCodeVersionLine is the log line about the profile's
// settings.claude_code_version; "" when the profile pins none.
func claudeCodeVersionLine(cfg config.Config) string {
	switch {
	case cfg.ClaudeCodeVersionNote != "":
		return "adjutant-acp: " + cfg.ClaudeCodeVersionNote
	case cfg.ClaudeCodeVersion != "":
		return fmt.Sprintf("adjutant-acp: Claude Code %s (Hive profile settings.claude_code_version) from %s",
			cfg.ClaudeCodeVersion, filepath.Dir(cfg.ClaudeCodeExecutable))
	}
	return ""
}
