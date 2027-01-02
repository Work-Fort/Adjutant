// SPDX-License-Identifier: Apache-2.0

package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/Work-Fort/Adjutant/native/internal/drain"
)

// ErrProfile marks a Hive profile this runtime cannot serve (wrong runtime,
// unknown provider/harness, invalid base_url or credential_ref); the runner
// exits 2 (configuration error).
var ErrProfile = errors.New("invalid hive profile")

// ModelContextMetadata are the context limits in Hive's model catalog, nil
// where Hive reports none.
type ModelContextMetadata struct {
	ContextWindow                 *int64 `json:"context_window,omitempty"`
	MaxContextWindow              *int64 `json:"max_context_window,omitempty"`
	AutoCompactTokenLimit         *int64 `json:"auto_compact_token_limit,omitempty"`
	EffectiveContextWindowPercent *int32 `json:"effective_context_window_percent,omitempty"`
}

// Profile is the resolved effective profile from Hive provisioning
// (`profile` object, frozen contract in Flow wi_f750ab27).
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
	// ModelContext is informational. Hive resolves the selected window in settings;
	// never forward catalog metadata as inference parameters.
	ModelContext             *ModelContextMetadata `json:"model_context,omitempty"`
	Settings                 ProfileSettings       `json:"settings,omitempty"`
	ProfileRevision          int64                 `json:"profile_revision,omitempty"`
	RestartRequestedRevision int64                 `json:"restart_requested_revision,omitempty"`
}

// ProfileSettings are the merged per-model settings; unset knobs are omitted.
type ProfileSettings struct {
	ContextWindow    int      `json:"context_window,omitempty"`
	CompactThreshold *float64 `json:"compact_threshold,omitempty"`
	// MaxOutputTokens stays raw so ApplyProfile reports a fraction or string as
	// ErrProfile instead of it failing the whole provisioning decode.
	MaxOutputTokens      json.RawMessage            `json:"max_output_tokens,omitempty"`
	Temperature          *float64                   `json:"temperature,omitempty"`
	TopP                 *float64                   `json:"top_p,omitempty"`
	EchoReasoningContent *bool                      `json:"echo_reasoning_content,omitempty"`
	ExtraBody            map[string]json.RawMessage `json:"extra_body,omitempty"`
	// Raw for the same reason as MaxOutputTokens.
	ReasoningEffort        json.RawMessage `json:"reasoning_effort,omitempty"`
	CompactReasoningEffort json.RawMessage `json:"compact_reasoning_effort,omitempty"`
	// TurnBudget bounds each turn of a persistent agent (ParseTurnBudget).
	// Raw for the same reason as MaxOutputTokens.
	TurnBudget json.RawMessage `json:"turn_budget,omitempty"`
	// SleepAfter is the idle time before a persistent agent goes to sleep
	// (ParseSleepAfter). Raw for the same reason as MaxOutputTokens.
	SleepAfter json.RawMessage `json:"sleep_after,omitempty"`
}

// credentialRefPattern matches Hive's credential_ref contract (a bare file
// name under the secrets directory; no path separators).
var credentialRefPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*$`)

// ValidCredentialRef reports whether ref is acceptable as a credential_ref, and
// so as a folder name. Hive account names follow the same pattern.
func ValidCredentialRef(ref string) bool {
	return len(ref) <= 128 && credentialRefPattern.MatchString(ref)
}

// ForbiddenExtraBodyKeys can never be overridden by extra_body.
var ForbiddenExtraBodyKeys = []string{"model", "messages", "tools"}

// ApplyProfile overlays a Hive profile onto env-derived config. The profile is
// authoritative: provider, harness, model, base_url, credential_ref and
// settings replace their env counterparts when present. For
// openai-compatible, an unset credential_ref means keyless (no Authorization
// header). Call Finalize afterwards.
func (c *Config) ApplyProfile(p *Profile) error {
	if p == nil {
		return nil
	}
	if p.Runtime != "" && !IsRuntimeAlias(p.Runtime) {
		return fmt.Errorf("%w: runtime %q is not served by %s", ErrProfile, p.Runtime, RuntimeName)
	}
	if p.Runtime != "" {
		p.Runtime = RuntimeName
	}
	if p.Provider != "" {
		provider, err := ParseProvider(p.Provider)
		if err != nil {
			return fmt.Errorf("%w: %v", ErrProfile, err)
		}
		if provider != c.Provider {
			// Provider-specific env endpoints no longer apply.
			c.OpenAIBaseURL = ""
			c.OpenAIAPIKey = ""
			c.OpenAIAPIKeyFile = ""
			c.Harness = ""
			if provider == ProviderOpenAIChatGPT {
				// Nor do request settings the plan refuses.
				c.Temperature = nil
				c.TopP = nil
				c.MaxOutputTokens = 0
				c.EchoReasoningContent = false
				c.ExtraBody = nil
			}
		}
		c.Provider = provider
	}
	if c.Provider == ProviderOpenAIChatGPT {
		if err := checkChatGPTProfile(p); err != nil {
			return err
		}
	}
	if c.Provider == ProviderXAI && strings.TrimSpace(p.BaseURL) != "" {
		return fmt.Errorf("%w: provider %s only uses %s and refuses a base_url (use openai-compatible for another endpoint)", ErrProfile, ProviderXAI, XAIBaseURL)
	}
	harness, err := ParseHarness(p.Harness, c.Provider)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrProfile, err)
	}
	if harness != "" {
		c.Harness = harness
	}
	if m := strings.TrimSpace(p.Model); m != "" {
		c.OpenAIModel = m
	}
	if b := strings.TrimRight(strings.TrimSpace(p.BaseURL), "/"); b != "" {
		if err := ValidateBaseURL(b); err != nil {
			return fmt.Errorf("%w: %v", ErrProfile, err)
		}
		c.OpenAIBaseURL = b
	}
	if ref := strings.TrimSpace(p.CredentialRef); ref != "" {
		if err := c.useCredentialRef(ref); err != nil {
			return err
		}
	} else if c.Provider == ProviderOpenAICompatible {
		c.CredentialRef = ""
		c.OpenAIAPIKey = ""
		c.OpenAIAPIKeyFile = ""
	}
	if p.Account != "" {
		c.Account = p.Account
	}
	// Unconditional: re-applying a profile without them clears old values.
	c.AllotAccount = strings.TrimSpace(p.AllotAccount)
	c.AllotProvider = strings.TrimSpace(p.AllotProvider)
	s := p.Settings
	if s.ContextWindow > 0 {
		c.ContextWindow = s.ContextWindow
		c.ContextWindowSet = true
	}
	if s.CompactThreshold != nil {
		v := *s.CompactThreshold
		if v <= 0 || v > 1 {
			return fmt.Errorf("%w: settings.compact_threshold must be in (0, 1], got %v", ErrProfile, v)
		}
		c.CompactThreshold = v
	}
	if raw := string(s.MaxOutputTokens); raw != "" && raw != "null" {
		v, err := strconv.Atoi(raw)
		if err != nil || v <= 0 {
			return fmt.Errorf("%w: settings.max_output_tokens must be a positive integer, got %s", ErrProfile, raw)
		}
		c.MaxOutputTokens = v
		c.AnthropicMaxTokens = v
	}
	if s.Temperature != nil {
		c.Temperature = s.Temperature
	}
	if s.TopP != nil {
		c.TopP = s.TopP
	}
	if s.EchoReasoningContent != nil {
		c.EchoReasoningContent = *s.EchoReasoningContent
	}
	if err := applyEffortSetting(&c.ReasoningEffort, "reasoning_effort", s.ReasoningEffort); err != nil {
		return err
	}
	if err := applyEffortSetting(&c.CompactReasoningEffort, "compact_reasoning_effort", s.CompactReasoningEffort); err != nil {
		return err
	}
	c.TurnBudget = c.envTurnBudget
	// Hive stores settings unchecked: an unreadable turn budget is logged and
	// ignored (the env budget stays), as in the ACP runner, rather than
	// stopping the agent.
	if d, set, err := ParseTurnBudget(s.TurnBudget); err != nil {
		slog.Warn("settings.turn_budget ignored: " + err.Error())
	} else if set {
		c.TurnBudget = d
	}
	c.SleepAfter = c.envSleepAfter
	// Read the same way as turn_budget.
	if d, set, err := ParseSleepAfter(s.SleepAfter); err != nil {
		slog.Warn("settings.sleep_after ignored: " + err.Error())
	} else if set {
		c.SleepAfter = d
	}
	if s.ExtraBody != nil {
		if err := checkExtraBody(s.ExtraBody); err != nil {
			return fmt.Errorf("%w: settings.extra_body: %v", ErrProfile, err)
		}
		c.ExtraBody = s.ExtraBody
	}
	c.ProfileRevision = p.ProfileRevision
	return nil
}

// chatGPTRefusedSettings are the profile settings provider openai-chatgpt
// refuses (#workfort#812): the plan does not accept them, and extra_body could
// add any of them back.
var chatGPTRefusedSettings = []string{"temperature", "top_p", "max_output_tokens", "echo_reasoning_content", "extra_body"}

// checkChatGPTProfile refuses a base_url and the settings in
// chatGPTRefusedSettings for provider openai-chatgpt.
func checkChatGPTProfile(p *Profile) error {
	if strings.TrimSpace(p.BaseURL) != "" {
		return fmt.Errorf("%w: provider %s only uses %s and refuses a base_url", ErrProfile, ProviderOpenAIChatGPT, OpenAIChatGPTBaseURL)
	}
	s := p.Settings
	set := map[string]bool{
		"temperature":            s.Temperature != nil,
		"top_p":                  s.TopP != nil,
		"max_output_tokens":      len(s.MaxOutputTokens) > 0 && string(s.MaxOutputTokens) != "null",
		"echo_reasoning_content": s.EchoReasoningContent != nil,
		"extra_body":             s.ExtraBody != nil,
	}
	for _, k := range chatGPTRefusedSettings {
		if set[k] {
			return fmt.Errorf("%w: provider %s refuses settings.%s (allowed: context_window, compact_threshold, reasoning_effort, compact_reasoning_effort)", ErrProfile, ProviderOpenAIChatGPT, k)
		}
	}
	return nil
}

// useCredentialRef reads the API key for a Hive credential_ref. Provider
// openai-chatgpt reads the keeper's access token from
// <AuthShareDir>/<ref>/access-token first and falls back to <SecretsDir>/<ref>
// only when that file does not exist; every other provider reads
// <SecretsDir>/<ref>. A missing or unreadable credential is a (retryable)
// drain.ErrNoSignIn error, not ErrProfile.
func (c *Config) useCredentialRef(ref string) error {
	if !credentialRefPattern.MatchString(ref) {
		return fmt.Errorf("%w: credential_ref %q must match %s", ErrProfile, ref, credentialRefPattern)
	}
	if c.Provider == ProviderOpenAIChatGPT && c.AuthShareDir != "" {
		return c.useChatGPTCredentialRef(ref)
	}
	if c.AuthShareDir != "" && keeperAPIKeyProvider(c.Provider) {
		if used, err := c.useKeeperAPIKey(ref); used || err != nil {
			return err
		}
	}
	path := filepath.Join(c.SecretsDir, ref)
	key, err := ReadSecretFile(path)
	if err != nil {
		return keyError{fmt.Errorf("credential_ref %q: %w: %w", ref, drain.ErrNoSignIn, err)}
	}
	c.setCredential(ref, key, path)
	return nil
}

// useChatGPTCredentialRef resolves an openai-chatgpt credential_ref from the
// keeper's auth share, falling back to the secrets directory only when the
// share has no access-token file. An access-token file that exists but cannot
// be used (empty, unreadable) never falls back.
func (c *Config) useChatGPTCredentialRef(ref string) error {
	sharePath := filepath.Join(c.AuthShareDir, ref, "access-token")
	key, shareErr := ReadSecretFile(sharePath)
	if shareErr == nil {
		c.setCredential(ref, key, sharePath)
		return nil
	}
	if !errors.Is(shareErr, os.ErrNotExist) {
		return keyError{fmt.Errorf("credential_ref %q (%s): %w: %w", ref, sharePath, drain.ErrNoSignIn, shareErr)}
	}
	secretPath := filepath.Join(c.SecretsDir, ref)
	key, err := ReadSecretFile(secretPath)
	if err == nil {
		c.setCredential(ref, key, secretPath)
		return nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return keyError{fmt.Errorf("credential_ref %q (%s): %w: %w", ref, sharePath, drain.ErrNoSignIn, shareErr)}
	}
	return keyError{fmt.Errorf("credential_ref %q (%s): %w: %w", ref, secretPath, drain.ErrNoSignIn, err)}
}

// keeperAPIKeyProvider reports whether the provider may get its API key from
// the auth keeper (an account whose keeper holds the key entered in the UI).
func keeperAPIKeyProvider(provider string) bool {
	switch provider {
	case ProviderAnthropic, ProviderGoogle, ProviderOpenAICompatible, ProviderXAI:
		return true
	}
	return false
}

// useKeeperAPIKey resolves a credential_ref from the keeper's folder
// <AuthShareDir>/<ref>. used is false when there is no such folder: the key
// comes from SecretsDir then. With the folder, only its api-key file counts:
// a missing or unusable file is a missing sign-in and never falls back, so a
// deleted key is not replaced by an old secret of the same name.
func (c *Config) useKeeperAPIKey(ref string) (used bool, err error) {
	dir := filepath.Join(c.AuthShareDir, ref)
	info, statErr := os.Lstat(dir)
	switch {
	case errors.Is(statErr, os.ErrNotExist):
		return false, nil
	case statErr != nil:
		return true, keyError{fmt.Errorf("credential_ref %q (%s): %w: %w", ref, dir, drain.ErrNoSignIn, statErr)}
	case !info.IsDir():
		return false, nil
	}
	path := filepath.Join(dir, "api-key")
	key, err := ReadSecretFile(path)
	if err != nil {
		return true, keyError{fmt.Errorf("credential_ref %q (%s): %w: %w", ref, path, drain.ErrNoSignIn, err)}
	}
	c.setCredential(ref, key, path)
	return true, nil
}

func (c *Config) setCredential(ref, key, path string) {
	c.CredentialRef = ref
	c.OpenAIAPIKey = key
	c.OpenAIAPIKeyFile = path
}

func parseExtraBody(raw string) (map[string]json.RawMessage, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		return nil, fmt.Errorf("must be a JSON object: %v", err)
	}
	if err := checkExtraBody(m); err != nil {
		return nil, err
	}
	return m, nil
}

func checkExtraBody(m map[string]json.RawMessage) error {
	for _, k := range ForbiddenExtraBodyKeys {
		if _, ok := m[k]; ok {
			return fmt.Errorf("key %q cannot be overridden", k)
		}
	}
	return nil
}

// ValidateBaseURL accepts any http(s)://host[:port][/path] URL (no host/port
// allowlist, #human-needed#405).
func ValidateBaseURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		// url.Error quotes the whole URL, which may hold credentials.
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return fmt.Errorf("base URL is not a valid URL: %v", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return errors.New("base URL must use http:// or https://")
	}
	if u.Hostname() == "" {
		return errors.New("base URL must include a host")
	}
	if u.User != nil {
		return errors.New("base URL must not embed credentials")
	}
	if p := u.Port(); p != "" {
		if n, err := strconv.Atoi(p); err != nil || n < 1 || n > 65535 {
			return fmt.Errorf("base URL port %q is out of range", p)
		}
	}
	return nil
}

// HostGateway maps ADJUTANT_LOCAL_MODE to the container host gateway name:
// "docker" → host.docker.internal, "podman" → host.containers.internal, a
// literal hostname is used as given, and any other truthy value auto-detects
// Podman via /run/.containerenv.
func HostGateway(mode string) string {
	switch mode = strings.ToLower(strings.TrimSpace(mode)); mode {
	case "docker":
		return "host.docker.internal"
	case "podman", "containers":
		return "host.containers.internal"
	}
	if strings.Contains(mode, ".") {
		return mode
	}
	if _, err := os.Stat("/run/.containerenv"); err == nil {
		return "host.containers.internal"
	}
	return "host.docker.internal"
}

// RewriteLoopback replaces a loopback host (localhost, *.localhost, 127/8,
// ::1, 0.0.0.0) in rawURL with gateway, keeping scheme, port and path.
// Non-loopback or unparsable URLs are returned unchanged.
func RewriteLoopback(rawURL, gateway string) string {
	u, err := url.Parse(rawURL)
	if err != nil || gateway == "" {
		return rawURL
	}
	if !IsLoopbackHost(u.Hostname()) {
		return rawURL
	}
	if p := u.Port(); p != "" {
		u.Host = net.JoinHostPort(gateway, p)
	} else {
		u.Host = gateway
	}
	return u.String()
}

// IsLoopbackHost reports whether host names the local machine.
func IsLoopbackHost(host string) bool {
	h := strings.ToLower(strings.TrimSuffix(host, "."))
	if h == "localhost" || strings.HasSuffix(h, ".localhost") {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && (ip.IsLoopback() || ip.IsUnspecified())
}
