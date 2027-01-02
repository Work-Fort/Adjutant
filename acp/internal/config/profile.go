// SPDX-License-Identifier: Apache-2.0

package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/Work-Fort/Adjutant/acp/internal/drain"
	"github.com/Work-Fort/Adjutant/acp/internal/toolfs"
)

// ErrProfile marks a Hive profile this runner cannot use as it is.
var ErrProfile = errors.New("invalid hive profile")

// ErrNoBinary marks a profile whose agent is not installed.
var ErrNoBinary = errors.New("no binary")

// RuntimeName is the Hive profile `runtime` served by this binary.
const RuntimeName = "adjutant-acp"

// Harnesses served by this binary. They are also ADJUTANT_ACP_MODE values.
const (
	HarnessClaude = "claude-agent-acp"
	HarnessAgy    = "agy"
	// HarnessCopilot is the GitHub Copilot CLI (`copilot --acp`).
	HarnessCopilot = "copilot"
	// HarnessGrok is xAI's Grok Build CLI (`grok agent stdio`).
	HarnessGrok = "grok"
)

// ProviderGrok is the provider of HarnessGrok.
const ProviderGrok = "xai"

// Profile is the resolved effective profile from Hive provisioning.
type Profile struct {
	Account string `json:"account,omitempty"`
	// AllotAccount and AllotProvider are Hive's Allot slug overrides
	// (Hive v0.48.0+), exported to the prompt_done hook as ALLOT_ACCOUNT and
	// ALLOT_PROVIDER.
	AllotAccount  string `json:"allot_account,omitempty"`
	AllotProvider string `json:"allot_provider,omitempty"`
	AccountKind   string `json:"account_kind,omitempty"`
	Runtime       string `json:"runtime,omitempty"`
	Harness       string `json:"harness,omitempty"`
	Provider      string `json:"provider,omitempty"`
	Model         string `json:"model,omitempty"`
	BaseURL       string `json:"base_url,omitempty"`
	CredentialRef string `json:"credential_ref,omitempty"`
	// Settings only apply to API runtimes. They stay raw so that no value can
	// fail the provisioning decode.
	Settings        json.RawMessage `json:"settings,omitempty"`
	ProfileRevision int64           `json:"profile_revision,omitempty"`
}

// credentialRefPattern is Hive's credential_ref contract: a bare name.
var credentialRefPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*$`)

// MinClaudeContextWindow is Claude Code's smallest auto-compact window.
const MinClaudeContextWindow = 100000

// ClaudeContextWindowEnv is the variable with which Claude Code takes its
// auto-compact window. It wins over autoCompactWindow in settings.json (but
// not over the same variable in the env of settings.json, which we drop).
const ClaudeContextWindowEnv = "CLAUDE_CODE_AUTO_COMPACT_WINDOW"

// ContextWindow returns settings.context_window of the profile: 0 if it has
// none or none that can be used. Claude Code's minimum is applied, and
// raised reports that the value was smaller.
func (p *Profile) ContextWindow() (window int, raised bool) {
	if p == nil || len(p.Settings) == 0 {
		return 0, false
	}
	var settings struct {
		ContextWindow json.RawMessage `json:"context_window"`
	}
	if json.Unmarshal(p.Settings, &settings) != nil || len(settings.ContextWindow) == 0 {
		return 0, false
	}
	var f float64
	if json.Unmarshal(settings.ContextWindow, &f) != nil || f != math.Trunc(f) || f <= 0 || f > math.MaxInt32 {
		return 0, false
	}
	window = int(f)
	if window < MinClaudeContextWindow {
		return MinClaudeContextWindow, true
	}
	return window, false
}

// ClaudeCodeVersionsDir is the folder of the tools volume with one folder per
// staged Claude Code version: versions/<ver>/claude and, if it was staged with
// it, versions/<ver>/claude-agent-acp.
const ClaudeCodeVersionsDir = "versions"

// claudeCodeVersionPattern is a plain version string such as 2.1.356 or
// 2.2.0-beta.1: it never names another folder.
var claudeCodeVersionPattern = regexp.MustCompile(`^[0-9]+(\.[0-9]+){1,3}(-[0-9A-Za-z][0-9A-Za-z.]*)?$`)

// ClaudeCodeVersion returns settings.claude_code_version of the profile: ""
// when it is unset, null or empty (the promoted default). A value that is not
// a plain version string gives "" and a note to log; it is never an error.
func (p *Profile) ClaudeCodeVersion() (version, note string) {
	if p == nil || len(p.Settings) == 0 {
		return "", ""
	}
	var settings struct {
		Version json.RawMessage `json:"claude_code_version"`
	}
	if json.Unmarshal(p.Settings, &settings) != nil || len(settings.Version) == 0 || string(settings.Version) == "null" {
		return "", ""
	}
	var s string
	if json.Unmarshal(settings.Version, &s) != nil {
		return "", "claude_code_version is not a plain version string: ignored, using the default"
	}
	s = strings.TrimSpace(s)
	if s == "" {
		return "", ""
	}
	if len(s) > 64 || !claudeCodeVersionPattern.MatchString(s) {
		return "", fmt.Sprintf("claude_code_version %q is not a plain version string: ignored, using the default", truncate(s, 64))
	}
	return s, ""
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// TurnBudget returns settings.turn_budget of the profile (ParseTurnBudget).
func (p *Profile) TurnBudget() (d time.Duration, set bool, err error) {
	if p == nil || len(p.Settings) == 0 {
		return 0, false, nil
	}
	var settings map[string]json.RawMessage
	if json.Unmarshal(p.Settings, &settings) != nil {
		return 0, false, nil
	}
	raw, ok := settings[TurnBudgetSetting]
	if !ok {
		return 0, false, nil
	}
	return ParseTurnBudget(raw)
}

// SleepAfter returns settings.sleep_after of the profile (ParseSleepAfter).
func (p *Profile) SleepAfter() (d time.Duration, set bool, err error) {
	if p == nil || len(p.Settings) == 0 {
		return 0, false, nil
	}
	var settings map[string]json.RawMessage
	if json.Unmarshal(p.Settings, &settings) != nil {
		return 0, false, nil
	}
	raw, ok := settings[SleepAfterSetting]
	if !ok {
		return 0, false, nil
	}
	return ParseSleepAfter(raw)
}

// IgnoredKeys names the parts of the profile that this agent ignores:
// the API-only ones, settings.context_window and settings.claude_code_version
// unless harness is Claude, and a settings.turn_budget or settings.sleep_after
// that cannot be read.
func (p *Profile) IgnoredKeys(harness string) []string {
	if p == nil {
		return nil
	}
	var keys []string
	if p.BaseURL != "" {
		keys = append(keys, "base_url")
	}
	var settings map[string]json.RawMessage
	if len(p.Settings) > 0 && json.Unmarshal(p.Settings, &settings) != nil {
		return append(keys, "settings")
	}
	for k := range settings {
		if k == TurnBudgetSetting {
			if _, _, err := p.TurnBudget(); err == nil {
				continue
			}
		}
		if k == SleepAfterSetting {
			if _, _, err := p.SleepAfter(); err == nil {
				continue
			}
		}
		if k == "context_window" && harness == HarnessClaude {
			if w, _ := p.ContextWindow(); w > 0 {
				continue
			}
		}
		if k == "claude_code_version" && harness == HarnessClaude {
			continue // a value that cannot be used is logged on its own
		}
		keys = append(keys, "settings."+k)
	}
	sort.Strings(keys)
	return keys
}

// ApplyProfile overlays a Hive profile onto env config. The harness, model and
// credentials of the profile replace their env counterparts; settings for a
// different agent are dropped. It also checks that the agent and its
// credentials are present, so an error can be temporary. On error c must not be
// used.
func (c *Config) ApplyProfile(p *Profile) error {
	if p == nil {
		return nil
	}
	if p.Runtime != "" && p.Runtime != RuntimeName {
		return fmt.Errorf("%w: this image does not contain runtime %q, only %s", ErrProfile, p.Runtime, RuntimeName)
	}
	harness, err := profileHarness(p, c.ACPMode)
	if err != nil {
		return err
	}
	if harness != c.ACPMode && !(harness == HarnessClaude && isClaudeACPMode(c.ACPMode)) || otherHarnessBinary(c.explicit.bin, harness) {
		c.explicit.bin, c.explicit.args = "", nil
	}
	c.explicit.sentinel = "" // the profile decides the credentials
	c.ACPMode = harness
	c.claudeCodePin, c.claudeCodePinNote = "", ""
	if harness == HarnessClaude {
		c.claudeCodePin, c.claudeCodePinNote = p.ClaudeCodeVersion()
	}

	ref := strings.TrimSpace(p.CredentialRef)
	c.AnthropicAPIKey, c.ClaudeCredentialsFile, c.GeminiTokenFile = "", "", ""
	c.CopilotGitHubTokenFile, c.CopilotGitHubToken, c.copilotRef = "", "", ""
	c.GrokAuthFile, c.XAIAPIKey = "", ""
	switch harness {
	case HarnessClaude:
		if ref == "" {
			return fmt.Errorf("%w: harness %s needs a credential_ref", ErrProfile, harness)
		}
		if c.ClaudeCredentialsFile, err = c.sharedCredential(ref, ".credentials.json"); err != nil {
			return err
		}
	case HarnessAgy:
		if ref != "" {
			if c.GeminiTokenFile, err = c.sharedCredential(ref, "antigravity-oauth-token"); err != nil {
				return err
			}
		}
	case HarnessCopilot:
		if ref != "" {
			if !credentialRefPattern.MatchString(ref) {
				return fmt.Errorf("%w: credential_ref %q must match %s", ErrProfile, ref, credentialRefPattern)
			}
			c.copilotRef = ref
			if c.CopilotGitHubTokenFile, _, _, err = c.copilotCredential(); err != nil {
				return err
			}
		}
	case HarnessGrok:
		if ref != "" {
			if c.GrokAuthFile, err = c.sharedCredential(ref, GrokAuthName); err != nil {
				return err
			}
		}
	}
	c.resolveAgent()
	if info, err := os.Stat(c.ACPBin); err != nil || info.IsDir() {
		return fmt.Errorf("harness %q is not available: %w at %s", harness, ErrNoBinary, c.ACPBin)
	}

	if m := strings.TrimSpace(p.Model); m != "" {
		c.Model = m
	}
	c.Provider = agentProvider(p.Provider, harness)
	c.Account = p.Account
	c.AllotAccount = strings.TrimSpace(p.AllotAccount)
	c.AllotProvider = strings.TrimSpace(p.AllotProvider)
	c.ProfileRevision = p.ProfileRevision
	c.ClaudeContextWindow, c.ClaudeContextWindowRaised = 0, false
	if harness == HarnessClaude {
		c.ClaudeContextWindow, c.ClaudeContextWindowRaised = p.ContextWindow()
	}
	c.TurnBudget = c.envTurnBudget
	if d, set, err := p.TurnBudget(); set && err == nil {
		c.TurnBudget = d
	}
	c.SleepAfter = c.envSleepAfter
	if d, set, err := p.SleepAfter(); set && err == nil {
		c.SleepAfter = d
	}
	c.FromProfile = true
	return nil
}

// otherHarnessBinary reports whether bin has the name of another harness's
// program. ADJUTANT_ACP_MODE alone does not show that: Flow removes it for a
// routed worker but keeps ADJUTANT_ACP_BIN, and the mode then defaults to agy.
// A binary with any other name is a custom one and is kept.
func otherHarnessBinary(bin, harness string) bool {
	switch name := filepath.Base(bin); name {
	case HarnessClaude, HarnessAgy, HarnessCopilot, HarnessGrok:
		return name != harness
	}
	return false
}

func profileHarness(p *Profile, envMode string) (string, error) {
	switch h := strings.ToLower(strings.TrimSpace(p.Harness)); h {
	case HarnessClaude, HarnessAgy, HarnessCopilot, HarnessGrok:
		return h, nil
	case "":
		switch {
		case p.Provider == "anthropic", p.Provider == "" && isClaudeACPMode(envMode):
			return HarnessClaude, nil
		case p.Provider == "google", p.Provider == "" && envMode == HarnessAgy:
			return HarnessAgy, nil
		case p.Provider == "github-copilot", p.Provider == "" && envMode == HarnessCopilot:
			return HarnessCopilot, nil
		case isGrokProvider(p.Provider), p.Provider == "" && envMode == HarnessGrok:
			return HarnessGrok, nil
		}
		return "", fmt.Errorf("%w: it names no harness", ErrProfile)
	default:
		return "", fmt.Errorf("%w: unknown harness %q (valid: %s, %s, %s, %s)", ErrProfile, p.Harness, HarnessClaude, HarnessAgy, HarnessCopilot, HarnessGrok)
	}
}

// sharedCredential returns <AuthShareDir>/<ref>/<name> if it can be used.
func (c *Config) sharedCredential(ref, name string) (string, error) {
	if !credentialRefPattern.MatchString(ref) {
		return "", fmt.Errorf("%w: credential_ref %q must match %s", ErrProfile, ref, credentialRefPattern)
	}
	dir := filepath.Join(c.AuthShareDir, ref)
	if st, err := toolfs.Stat(dir); err != nil || !st.Dir {
		return "", fmt.Errorf("credential_ref %q: folder %s is not mounted", ref, dir)
	}
	path := filepath.Join(dir, name)
	// As the tool user, who gets the copy: the share is not the runner's.
	tail, err := toolfs.ReadTail(path, 1)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, os.ErrPermission) {
		return "", fmt.Errorf("credential_ref %q: %w: %w", ref, drain.ErrNoSignIn, err)
	}
	if err != nil || len(tail.Data) == 0 {
		return "", fmt.Errorf("credential_ref %q: %w: %s is empty or not a file", ref, drain.ErrNoSignIn, path)
	}
	return path, nil
}

// copilotCredential resolves the validated profile ref on each session start.
// An empty or unreadable account file must not select a different sign-in.
func (c Config) copilotCredential() (path, kind, token string, err error) {
	path, kind = filepath.Join(c.AuthShareDir, c.copilotRef, "github-token"), "account folder"
	info, err := toolfs.Stat(path)
	readFile := readToolSecretFile
	if errors.Is(err, os.ErrNotExist) {
		// The secrets folder is the runner's own.
		path, kind = filepath.Join(c.SecretsDir, c.copilotRef), "secret file"
		readFile = ReadSecretFile
		var own os.FileInfo
		if own, err = os.Stat(path); err == nil {
			info = toolfs.FileState{Regular: own.Mode().IsRegular()}
		}
	}
	if err != nil || !info.Regular {
		return "", "", "", fmt.Errorf("copilot %s: %w", kind, drain.ErrNoSignIn)
	}
	token, err = readFile(path)
	if err != nil || strings.ContainsAny(token, "\r\n") {
		return "", "", "", fmt.Errorf("copilot %s: %w: expected one non-empty line", kind, drain.ErrNoSignIn)
	}
	return path, kind, token, nil
}

// AccountEnv lists the environment variables that would make the agent use
// another account than the profile's. Empty without a profile.
func (c Config) AccountEnv() []string {
	switch {
	case !c.FromProfile:
		return nil
	case c.ACPMode == HarnessAgy:
		return []string{"GEMINI_API_KEY", "GOOGLE_API_KEY", "AGY_CLI_TOKEN", "AGY_ADC_AUTH", "AGY_LLM_GATEWAY_API_KEY"}
	case c.ACPMode == HarnessCopilot:
		return []string{"COPILOT_GITHUB_TOKEN", "GH_TOKEN", "GITHUB_TOKEN"}
	case c.ACPMode == HarnessGrok:
		return GrokAccountEnv()
	default:
		return []string{"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "CLAUDE_CODE_OAUTH_TOKEN", "CLAUDE_CODE_USE_BEDROCK", "CLAUDE_CODE_USE_VERTEX", "CLAUDE_CODE_USE_FOUNDRY"}
	}
}

// DefaultModel is the profile model that means "set no model" on Antigravity.
const DefaultModel = "default"

// SetsModel reports whether the agent is told a model at all. On Antigravity,
// the model "default" means the account's own default: no model is set.
// Claude keeps its own "default", a real alias there.
func (c Config) SetsModel() bool {
	if c.Model == "" {
		return false
	}
	return !(c.Harness() == HarnessAgy && c.Model == DefaultModel)
}

// ModelEnv lists the environment variables that select a model. They are
// removed when the profile sets one: the agent would list an unknown name from
// there as valid, and a wrong model would only fail in the first turn.
func (c Config) ModelEnv() []string {
	if c.Model == "" {
		return nil
	}
	return []string{"ANTHROPIC_MODEL", "AGY_CLI_MODEL", "COPILOT_MODEL"}
}

// HarnessFor returns the harness the profile selects, "" if it names none.
func (p *Profile) HarnessFor(envMode string) string {
	h, err := profileHarness(p, envMode)
	if err != nil {
		return ""
	}
	return h
}
