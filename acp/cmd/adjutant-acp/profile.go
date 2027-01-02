// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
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
	"github.com/Work-Fort/Adjutant/acp/internal/toolfs"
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
	applyHivePause(ctx, prov)
	if errors.Is(err, hive.ErrRuntimeMismatch) && (cfg.Dispatched || prov.Profile != nil && !cfg.ExpectedRuntimeSet) {
		err = nil
	}
	return prov, err
}

// refreshProvisioning is fetchProvisioning before a session restart. Unless
// the boot fell back to /v1/agents/me (scopeFallback), HTTP 403 is not
// softened to an answer without a profile: it is Hive revoking the agent's
// authorization (hive.AuthorizationRejected).
func refreshProvisioning(ctx context.Context, cfg config.Config, attempts int, q hive.ProvisioningQuery, scopeFallback bool) (hive.ProvisioningResponse, error) {
	fetch := hive.RefreshProvisioningFor
	if scopeFallback {
		fetch = hive.FetchProvisioningFor
	}
	prov, err := fetch(ctx, cfg.HiveURL, cfg.HiveToken, cfg.HiveTLS, attempts, cfg.HiveRetryInterval, q, cfg.ExpectedRuntimes...)
	applyHivePause(ctx, prov)
	if errors.Is(err, hive.ErrRuntimeMismatch) && (cfg.Dispatched || prov.Profile != nil && !cfg.ExpectedRuntimeSet) {
		err = nil
	}
	return prov, err
}

// errRestartAuthorization is returned when Hive refuses the agent's
// authorization before a session starts (on a restart, or on the refetch for
// the real model): no session starts on what was provisioned before.
var errRestartAuthorization = errors.New("hive rejected the agent's authorization")

// errRestartHiveUnavailable is returned when Hive cannot be reached on a
// session restart: the session starts once a refresh succeeds.
var errRestartHiveUnavailable = errors.New("hive provisioning refresh failed on session restart")

// restartRefreshError returns the error startSession fails with when the
// provisioning refresh before a restart failed with err.
func restartRefreshError(err error) error {
	if hive.AuthorizationRejected(err) {
		return fmt.Errorf("%w: %w", errRestartAuthorization, err)
	}
	return fmt.Errorf("%w: %w", errRestartHiveUnavailable, err)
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
		// Even a legacy marker or a refreshed token is suspect for login,
		// though neither alone is sufficient evidence for deletion.
		login, err := ownLoginOp.Do(copyRequest{Dst: cfg.AgyTokenPath(), Marker: agyMarker, EnvShared: base.GeminiTokenFile, ShareDir: base.AuthShareDir})
		if err != nil {
			return cfg, fmt.Errorf("%w: agy's login cannot be checked: %w", drain.ErrNoSignIn, err)
		}
		if login.Shared {
			return cfg, fmt.Errorf("%w: the profile has no credential_ref and agy has no login of its own; replace the shared token with a personal login and clear %s", drain.ErrNoSignIn, agyMarker)
		}
		if !login.Present {
			return cfg, fmt.Errorf("%w: the profile has no credential_ref and agy has no login of its own in %s (run: %s acp --login --gemini-dir %s)", drain.ErrNoSignIn, cfg.GeminiDir, cfg.ACPBin, cfg.GeminiDir)
		}
	}
	if cfg.ACPMode == config.HarnessGrok && cfg.GrokAuthFile == "" {
		creds.Forget(cfg.GrokAuthPath())
		login, err := ownLoginOp.Do(copyRequest{Dst: cfg.GrokAuthPath(), Marker: grokMarker, EnvShared: base.GrokAuthFile, ShareDir: base.AuthShareDir})
		if err != nil {
			return cfg, fmt.Errorf("%w: grok's login cannot be checked: %w", drain.ErrNoSignIn, err)
		}
		if login.Shared {
			return cfg, fmt.Errorf("%w: the profile has no credential_ref and grok has no login of its own; replace the shared sign-in with a personal login and clear %s", drain.ErrNoSignIn, grokMarker)
		}
		if !login.Present {
			return cfg, fmt.Errorf("%w: the profile has no credential_ref and grok has no login of its own in %s (run: GROK_HOME=%s %s login --device-auth)", drain.ErrNoSignIn, cfg.GrokConfigDir, cfg.GrokConfigDir, cfg.ACPBin)
		}
	}
	_, err := syncWorkerCredentials(cfg, creds)
	return cfg, err
}

// checkClaudeSettingsAccount refuses a settings.json that would make Claude
// Code use another account than the profile's.
func checkClaudeSettingsAccount(cfg config.Config) error {
	path := filepath.Join(cfg.ClaudeConfigDir, "settings.json")
	raw, err := toolfs.ReadFile(path)
	if err != nil {
		if toolfs.Split() && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("%s cannot be checked for another account: %w", path, err)
		}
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

const (
	agyMarker    = ".adjutant-shared-token"
	claudeMarker = ".adjutant-shared-credentials"
	grokMarker   = ".adjutant-shared-auth"
)

type copyEvidence int

const (
	noEvidence    copyEvidence = iota
	ambiguousCopy              // refuse for personal login, but never delete
	verifiedCopy
)

// copyRequest names a local copy of a shared sign-in and where it can be from.
type copyRequest struct{ Dst, Marker, EnvShared, ShareDir string }

type ownLogin struct {
	Shared  bool // perhaps a copy of a shared token
	Present bool
}

// The copies are the tool user's, and so are their sources: see toolfs.
var (
	ownLoginOp = toolfs.NewOp("login.own", func(r copyRequest) (ownLogin, error) {
		_, markerErr := os.Lstat(filepath.Join(filepath.Dir(r.Dst), r.Marker))
		info, err := os.Stat(r.Dst)
		return ownLogin{
			Shared:  !errors.Is(markerErr, os.ErrNotExist) || inspectCopy(r.Dst, r.Marker, r.EnvShared, r.ShareDir) != noEvidence,
			Present: err == nil && info.Size() > 0,
		}, nil
	})
	dropCopyOp = toolfs.NewOp("login.drop-copy", func(r copyRequest) (bool, error) {
		if inspectCopy(r.Dst, r.Marker, r.EnvShared, r.ShareDir) != verifiedCopy {
			return false, nil
		}
		for _, path := range []string{r.Dst, filepath.Join(filepath.Dir(r.Dst), r.Marker)} {
			if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
				return false, err
			}
		}
		return true, nil
	})
)

// inspectCopy checks every possible source before allowing deletion. A
// matching marker must never authorize unlinking the mounted file itself.
func inspectCopy(dst, marker, envShared, shareDir string) copyEvidence {
	info, err := os.Lstat(dst)
	if err != nil || !info.Mode().IsRegular() {
		return noEvidence
	}
	local, err := os.ReadFile(dst)
	if err != nil || len(local) == 0 {
		return noEvidence
	}
	digest := sha256.Sum256(local)
	markerPath := filepath.Join(filepath.Dir(dst), marker)
	matched := false
	if m, err := os.Lstat(markerPath); err == nil && m.Mode().IsRegular() && m.Size() == sha256.Size {
		proof, err := os.ReadFile(markerPath)
		matched = err == nil && bytes.Equal(proof, digest[:])
	}
	var sources []string
	if envShared != "" {
		sources = append(sources, envShared)
	}
	if shareDir != "" {
		refs, err := os.ReadDir(shareDir)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return ambiguousCopy
		}
		for _, ref := range refs {
			if !ref.IsDir() && ref.Type()&os.ModeSymlink == 0 {
				continue
			}
			sources = append(sources, filepath.Join(shareDir, ref.Name(), filepath.Base(dst)))
		}
	}
	for _, src := range sources {
		other, err := os.Stat(src)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil || os.SameFile(info, other) {
			return ambiguousCopy
		}
		if !matched && other.Mode().IsRegular() && other.Size() == info.Size() {
			data, err := os.ReadFile(src)
			matched = err == nil && bytes.Equal(local, data)
		}
	}
	if !matched {
		return noEvidence
	}
	// Do not act on a login replaced while inspecting the mounts.
	current, err := os.Lstat(dst)
	if err != nil || !os.SameFile(info, current) || current.Size() != info.Size() || !current.ModTime().Equal(info.ModTime()) {
		return ambiguousCopy
	}
	return verifiedCopy
}

// Only after the new session accepts its model can we retire the old login.
// Cleanup failures must not roll back a running session.
func dropInactiveCopies(cfg, base config.Config) {
	drop := func(dst, marker, envShared string) {
		if _, err := dropCopyOp.Do(copyRequest{Dst: dst, Marker: marker, EnvShared: envShared, ShareDir: base.AuthShareDir}); err != nil {
			log.Printf("adjutant-acp: remove inactive shared credential copy: %v", err)
		}
	}
	if cfg.Harness() != config.HarnessAgy {
		drop(cfg.AgyTokenPath(), agyMarker, base.GeminiTokenFile)
	}
	if cfg.Harness() != config.HarnessClaude {
		drop(filepath.Join(cfg.ClaudeConfigDir, ".credentials.json"), claudeMarker, base.ClaudeCredentialsFile)
	}
	if cfg.Harness() != config.HarnessGrok {
		drop(cfg.GrokAuthPath(), grokMarker, base.GrokAuthFile)
	}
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
		} else if cfg.ACPMode == config.HarnessGrok {
			if cfg.GrokAuthFile != "" {
				log.Printf("adjutant-acp: pending-auth — waiting for the shared Grok sign-in at %s", cfg.AuthSentinel)
			} else {
				log.Printf("adjutant-acp: pending-auth — waiting for %s (run: GROK_HOME=%s %s login --device-auth, or set ADJUTANT_GROK_AUTH_FILE)", cfg.AuthSentinel, cfg.GrokConfigDir, cfg.ACPBin)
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
