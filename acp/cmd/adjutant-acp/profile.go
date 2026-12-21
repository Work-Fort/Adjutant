// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"

	"github.com/Work-Fort/Adjutant/acp/internal/auth"
	"github.com/Work-Fort/Adjutant/acp/internal/config"
	"github.com/Work-Fort/Adjutant/acp/internal/drain"
	"github.com/Work-Fort/Adjutant/acp/internal/hive"
	"github.com/Work-Fort/Adjutant/acp/internal/profileboot"
	"github.com/Work-Fort/Adjutant/acp/internal/watch"
	"github.com/Work-Fort/Adjutant/acp/internal/workrecord"
)

// fetchProvisioning gets the agent's provisioning. With a profile, the
// profile's runtime decides instead of the agent record's, unless
// ADJUTANT_EXPECTED_RUNTIME is set. A worker with a dispatch profile
// (cfg.Dispatched) only takes prompts and memory from Hive, so the agent
// record's runtime does not matter.
//
// q is the model and context window the agent really runs; the zero value
// (before they are known) sends no parameter and Hive uses the profile's model.
func fetchProvisioning(ctx context.Context, cfg config.Config, attempts int, q hive.ProvisioningQuery) (hive.ProvisioningResponse, error) {
	prov, err := hive.FetchProvisioningFor(ctx, cfg.HiveURL, cfg.HiveToken, cfg.HiveTLS, attempts, cfg.HiveRetryInterval, q, cfg.ExpectedRuntimes...)
	if errors.Is(err, hive.ErrRuntimeMismatch) && (cfg.Dispatched || prov.Profile != nil && !cfg.ExpectedRuntimeSet) {
		err = nil
	}
	return prov, err
}

// dispatchProfile returns the profile Flow chose for this worker in
// ADJUTANT_DISPATCH_PROFILE_JSON, or nil without one. Only workers use it.
func dispatchProfile(cfg config.Config, getenv func(string) string) (*config.Profile, error) {
	raw := getenv(config.DispatchProfileEnv)
	if !cfg.WorkerMode() {
		if strings.TrimSpace(raw) != "" {
			log.Printf("adjutant-acp: %s is ignored: only one-shot workers (FLOW_WORK_ITEM_ID) use it; the Hive profile applies", config.DispatchProfileEnv)
		}
		return nil, nil
	}
	return config.ParseDispatchProfile(raw, cfg.ExpectedRuntimes...)
}

// profileConfig applies profile over base and puts its credentials in place.
//
// creds remembers the shared credentials copied for the runner (nil: none).
func profileConfig(base config.Config, profile *config.Profile, creds *auth.SyncTracker) (config.Config, error) {
	cfg := base
	if err := cfg.ApplyProfile(profile); err != nil {
		return cfg, err
	}
	if cfg.ACPMode == config.HarnessClaude {
		if err := checkClaudeSettingsAccount(cfg); err != nil {
			return cfg, err
		}
	}
	if cfg.ACPMode == config.HarnessCopilot && cfg.CopilotGitHubTokenFile == "" {
		if !auth.Ready(cfg.AuthSentinel) {
			return cfg, fmt.Errorf("%w: the profile has no credential_ref and the Copilot CLI has no login of its own in %s (run: COPILOT_HOME=%s %s login)", drain.ErrNoSignIn, cfg.CopilotConfigDir, cfg.CopilotConfigDir, cfg.ACPBin)
		}
	}
	if cfg.ACPMode == config.HarnessAgy && cfg.GeminiTokenFile == "" {
		creds.Forget(cfg.AgyTokenPath())
		if err := dropSharedAgyToken(cfg.AgyTokenPath(), base.GeminiTokenFile); err != nil {
			return cfg, err
		}
		if info, err := os.Stat(cfg.AgyTokenPath()); err != nil || info.Size() == 0 {
			return cfg, fmt.Errorf("%w: the profile has no credential_ref and agy has no login of its own in %s (run: %s acp --login --gemini-dir %s)", drain.ErrNoSignIn, cfg.GeminiDir, cfg.ACPBin, cfg.GeminiDir)
		}
	}
	_, err := syncWorkerCredentials(cfg, creds)
	return cfg, err
}

// checkClaudeSettingsAccount refuses a settings.json that would make Claude
// Code use another account than the profile's.
func checkClaudeSettingsAccount(cfg config.Config) error {
	path := filepath.Join(cfg.ClaudeConfigDir, "settings.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil // usually not there yet
	}
	var settings struct {
		APIKeyHelper string         `json:"apiKeyHelper"`
		Env          map[string]any `json:"env"`
	}
	if json.Unmarshal(raw, &settings) != nil {
		return nil // reported by ensureClaudeSettings
	}
	if settings.APIKeyHelper != "" {
		return fmt.Errorf("apiKeyHelper in %s selects another account than the profile; remove it", path)
	}
	for _, name := range cfg.AccountEnv() {
		if v, ok := settings.Env[name]; ok && v != "" {
			return fmt.Errorf("env.%s in %s selects another account than the profile; remove it", name, path)
		}
	}
	return nil
}

// agyMarker is next to an agy token that was copied from a shared folder, to
// tell it from the agent's own login.
const agyMarker = ".adjutant-shared-token"

func markSharedAgyToken(token string) error {
	marker := filepath.Join(filepath.Dir(token), agyMarker)
	if _, err := os.Stat(marker); err == nil {
		return nil
	}
	return auth.WriteFileAtomic(marker, []byte("The token here is a copy of a shared one.\n"), 0o600)
}

// dropSharedAgyToken removes a token left by an earlier shared account.
// envShared is the env-configured shared token, which older runners copied
// without a marker.
func dropSharedAgyToken(token, envShared string) error {
	marker := filepath.Join(filepath.Dir(token), agyMarker)
	_, err := os.Stat(marker)
	shared := err == nil
	if !shared && envShared != "" {
		a, errA := os.ReadFile(token)
		b, errB := os.ReadFile(envShared)
		shared = errA == nil && errB == nil && bytes.Equal(a, b)
	}
	if !shared {
		return nil
	}
	for _, path := range []string{token, marker} {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove the token of another account: %w", err)
		}
	}
	return nil
}

// waitForEnvAgent checks the env-configured agent and waits for its login, a
// worker only as long as wait allows. ctl reports the wait. When ok is false,
// the runner exits with code.
func waitForEnvAgent(ctx context.Context, cfg config.Config, ctl *drain.Controller, wait *signInWait, record *workrecord.Recorder) (code int, ok bool) {
	if info, err := os.Stat(cfg.ACPBin); err != nil || info.IsDir() {
		log.Printf("adjutant-acp: ACP binary %q missing or not a file (mount it or set ADJUTANT_ACP_BIN): %v", cfg.ACPBin, err)
		return 1, false
	}
	pending := func() {
		ctl.SetBoot(drain.Boot{AwaitingSignIn: true})
		if cfg.ACPMode == "claude" || cfg.ACPMode == "claude-agent-acp" {
			if cfg.ClaudeCredentialsFile != "" {
				log.Printf("adjutant-acp: pending-auth — waiting for shared Claude credentials at %s", cfg.AuthSentinel)
			} else {
				log.Printf("adjutant-acp: pending-auth — waiting for %s (run: CLAUDE_CONFIG_DIR=%s claude /login, or set ANTHROPIC_API_KEY_FILE)", cfg.AuthSentinel, cfg.ClaudeConfigDir)
			}
		} else if cfg.ACPMode == config.HarnessCopilot {
			if cfg.CopilotGitHubTokenFile != "" {
				log.Printf("adjutant-acp: pending-auth — waiting for the shared GitHub token for Copilot at %s", cfg.AuthSentinel)
			} else {
				log.Printf("adjutant-acp: pending-auth — waiting for %s (run: COPILOT_HOME=%s %s login, or set ADJUTANT_COPILOT_GITHUB_TOKEN_FILE)", cfg.AuthSentinel, cfg.CopilotConfigDir, cfg.ACPBin)
			}
		} else if cfg.GeminiTokenFile != "" {
			log.Printf("adjutant-acp: pending-auth — waiting for shared Antigravity credentials at %s", cfg.AuthSentinel)
		} else {
			log.Printf("adjutant-acp: pending-auth — waiting for %s (run: DBUS_SESSION_BUS_ADDRESS=unix:path=/nonexistent %s acp --login --gemini-dir %s)", cfg.AuthSentinel, cfg.ACPBin, cfg.GeminiDir)
		}
	}
	if wait != nil {
		if cfg.AuthSentinel == "" || auth.Ready(cfg.AuthSentinel) {
			return 0, true
		}
		pending()
		for !auth.Ready(cfg.AuthSentinel) {
			if wait.next(ctx) {
				continue
			}
			if ctx.Err() != nil {
				log.Printf("adjutant-acp: worker: shutdown signal received while waiting for a sign-in; exiting")
				return 0, false
			}
			return exitNoSignIn(record, cfg), false
		}
		return 0, true
	}
	if err := auth.WaitForReady(ctx, cfg.AuthSentinel, cfg.AuthPollInterval, pending); err != nil {
		log.Printf("adjutant-acp: auth gate interrupted: %v", err)
		return 0, false
	}
	ctl.SetBoot(drain.Boot{})
	return 0, true
}

// newProfileWaiter handles profiles that cannot be used. prov points to the
// provisioning of the current attempt.
func newProfileWaiter(cfg config.Config, ctl *drain.Controller, prov *hive.ProvisioningResponse, agentName string, logf func(string, ...any)) *profileboot.Waiter {
	w := &profileboot.Waiter{
		Ctl:      ctl,
		StateDir: cfg.StateDir,
		Interval: cfg.ProfileRetryInterval,
		Logf:     logf,
		Reason:   startFailureReason,
		Poll: func(ctx context.Context) (int64, error) {
			p, err := fetchProvisioning(ctx, cfg, 1, hive.ProvisioningQuery{})
			if err != nil || p.Profile == nil {
				return 0, err
			}
			return p.Profile.ProfileRevision, nil
		},
	}
	handle := watch.ResolveHandle(agentName, cfg.SharkfinHandle, cfg.SharkfinHandleSet)
	if channel := profileboot.NoticeChannel(cfg.NoticeChannel, prov.Agent.ID, handle); channel != "" {
		w.Notify = func(ctx context.Context) error {
			p := prov.Profile
			return watch.SendMessage(ctx, cfg.SharkfinBin, channel,
				profileboot.NoticeText(agentName, p.Account, p.Harness, p.Model, p.ProfileRevision))
		}
	}
	return w
}

// runningQuery is what Hive is told about the live session: the model it runs
// and the context window Adjutant gives the harness (Claude: the profile's
// settings.context_window after the minimum, as in the "claude context window"
// log; not set when there is none).
func runningQuery(cfg config.Config, model string) hive.ProvisioningQuery {
	q := hive.ProvisioningQuery{Model: strings.TrimSpace(model)}
	if cfg.Harness() == config.HarnessClaude && cfg.ClaudeContextWindow > 0 {
		q.ContextWindow = cfg.ClaudeContextWindow
	}
	return q
}

// needsRefetch reports whether prov, got with query sent, was composed for
// another model or context window than the ones in running. Without the echoed
// fields (an older Hive), what was sent is taken, else the agent record's model.
func needsRefetch(prov hive.ProvisioningResponse, sent, running hive.ProvisioningQuery) bool {
	if running.Model != "" {
		assumed := prov.Model
		if assumed == "" {
			assumed = sent.Model
		}
		if assumed == "" {
			assumed = prov.Agent.Model
		}
		if assumed != running.Model {
			return true
		}
	}
	return running.ContextWindow > 0 && prov.ContextWindow > 0 && prov.ContextWindow != running.ContextWindow
}
