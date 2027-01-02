// SPDX-License-Identifier: Apache-2.0

package config

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/Work-Fort/Adjutant/native/internal/network"
)

// ErrVsockRun marks a configuration that may not use a vsock:// base URL.
var ErrVsockRun = errors.New("vsock:// base URL refused")

// Names (compared in upper case) an isolated vsock run refuses when they hold
// a value: credentials and keys (the host holds them), TLS and Git settings,
// proxies, the WorkFort services and every outbound hook. A guest that names
// none of them has nothing to send anywhere but the vsock endpoint.
var (
	vsockForbiddenExact = []string{
		"ADJUTANT_CREDENTIAL_REF", "ADJUTANT_AUTH_SHARE_DIR", "ADJUTANT_TOOL_CREDENTIALS_DIR",
		"ADJUTANT_SECRETS_DIR", network.ProxyFileEnv,
		"ADJUTANT_PROMPT_DONE_HOOK", "ADJUTANT_LOCAL_MODE", "ADJUTANT_OPENAI_PLAN_USAGE",
		"ADJUTANT_REMOTE_DEVICES_FILE",
		"GIT_ASKPASS", "SSH_ASKPASS", "GIT_SSH", "GIT_SSH_COMMAND", "GIT_PROXY_COMMAND", "GIT_CONFIG_COUNT",
		"GH_TOKEN", "GITHUB_TOKEN", "OPENAI_API_KEY", "ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN",
		"GOOGLE_API_KEY", "GEMINI_API_KEY", "CLAUDE_CODE_OAUTH_TOKEN",
	}
	vsockForbiddenPrefix = []string{
		"HIVE_", "FLOW_", "SHARKFIN_", "COMBINE_", "NEXUS_", "STARPORT_", "ALLOT_",
		"ADJUTANT_TLS_", "ADJUTANT_GIT_", "ADJUTANT_WEBHOOK_", "ADJUTANT_AUTH_KEEPER",
		"GIT_SSL_", "GIT_CONFIG_KEY_", "GIT_CONFIG_VALUE_", "GIT_CONFIG_PARAMETERS",
	}
	vsockForbiddenSuffix = []string{
		"_PROXY", "_API_KEY", "_API_KEY_FILE", "_TOKEN", "_TOKEN_FILE", "_CREDENTIALS_FILE",
	}
)

// VsockEnvForbidden reports whether an isolated vsock run refuses the
// environment variable name (in any case) when it holds a value.
func VsockEnvForbidden(name string) bool {
	n := strings.ToUpper(strings.TrimSpace(name))
	if slices.Contains(vsockForbiddenExact, n) {
		return true
	}
	if slices.ContainsFunc(vsockForbiddenPrefix, func(p string) bool { return strings.HasPrefix(n, p) }) {
		return true
	}
	if slices.ContainsFunc(vsockForbiddenSuffix, func(s string) bool { return strings.HasSuffix(n, s) }) {
		return true
	}
	// ADJUTANT_<PROVIDER>_TLS_* (client certificates, keys and CAs).
	return strings.HasPrefix(n, "ADJUTANT_") && strings.Contains(n, "_TLS_")
}

// baseURLEnv are the variables that can hold the inference base URL.
var baseURLEnv = []string{"ADJUTANT_NATIVE_BASE_URL", "ADJUTANT_OPENAI_BASE_URL", "ADJUTANT_ANTHROPIC_BASE_URL", "ADJUTANT_GOOGLE_BASE_URL", "ADJUTANT_XAI_BASE_URL"}

// environLookup looks names up in an os.Environ-style list; the last entry of
// a name wins, as with os.Getenv.
func environLookup(environ []string) func(string) (string, bool) {
	return func(name string) (string, bool) {
		var v string
		var found bool
		for _, kv := range environ {
			if k, val, ok := strings.Cut(kv, "="); ok && k == name {
				v, found = val, true
			}
		}
		return v, found
	}
}

// UsesVsock reports whether any base URL variable of environ (os.Environ()
// form) is a vsock:// URL.
func UsesVsock(environ []string) bool {
	lookup := environLookup(environ)
	return slices.ContainsFunc(baseURLEnv, func(name string) bool {
		v, _ := lookup(name)
		return network.IsVsockURL(v)
	})
}

// CheckVsockRun fails closed when environ (os.Environ() form) asks for the
// vsock transport outside an isolated run. standalonePrompt is true only for
// `adjutant-native --prompt-file`; every other mode (daemon, Flow worker,
// models, --check, the auth keeper) is refused. It scans every variable of
// environ case-insensitively and refuses credentials, keys, TLS and Git
// settings, proxies, the WorkFort services and hooks (VsockEnvForbidden). It
// reads only environ: call it before any file, network or device is touched.
// Without a vsock:// base URL it returns nil.
func CheckVsockRun(environ []string, standalonePrompt bool) error {
	if !UsesVsock(environ) {
		return nil
	}
	lookup := environLookup(environ)
	// Check the raw values: Load trims spaces and trailing slashes before
	// Finalize sees the URL, so a sloppy value would otherwise pass.
	var set []string
	for _, name := range baseURLEnv {
		v, _ := lookup(name)
		if network.IsVsockURL(v) {
			if _, err := network.ParseVsockURL(v); err != nil {
				return fmt.Errorf("%w: %s: %w", ErrVsockRun, name, err)
			}
		}
		if strings.TrimSpace(v) != "" {
			set = append(set, name)
		}
	}
	if len(set) > 1 {
		return fmt.Errorf("%w: set only one of %s (a vsock:// run has exactly one base URL)", ErrVsockRun, strings.Join(set, ", "))
	}
	if !standalonePrompt {
		return fmt.Errorf("%w: only a standalone adjutant-native --prompt-file run may use it", ErrVsockRun)
	}
	set = nil
	for _, kv := range environ {
		name, v, _ := strings.Cut(kv, "=")
		if strings.TrimSpace(v) != "" && VsockEnvForbidden(name) && !slices.Contains(set, name) {
			set = append(set, name)
		}
	}
	if len(set) > 0 {
		slices.Sort(set)
		return fmt.Errorf("%w: unset %s (credentials, proxies, Git, hooks and WorkFort services stay outside an isolated run)", ErrVsockRun, strings.Join(set, ", "))
	}
	return nil
}

// finalizeVsock checks a configuration with a vsock:// base URL and sets its
// canonical form, vsock://2:<port>/v1.
func (c *Config) finalizeVsock() error {
	port, err := network.ParseVsockURL(c.OpenAIBaseURL)
	if err != nil {
		return err
	}
	if c.Provider != ProviderOpenAICompatible {
		return fmt.Errorf("%w: ADJUTANT_PROVIDER must be openai-compatible", ErrVsockRun)
	}
	if c.Harness == "" {
		c.Harness = HarnessOpenAILoop
	}
	if c.Harness != HarnessOpenAILoop && c.Harness != HarnessResponsesLoop {
		return fmt.Errorf("%w: the harness must be openai-loop or responses-loop", ErrVsockRun)
	}
	switch {
	case c.MaxOutputTokens <= 0:
		return fmt.Errorf("%w: set ADJUTANT_MAX_OUTPUT_TOKENS to a positive output cap", ErrVsockRun)
	case c.ExtraBody != nil:
		return fmt.Errorf("%w: ADJUTANT_EXTRA_BODY must be unset", ErrVsockRun)
	case c.OpenAIAPIKey != "" || c.OpenAIAPIKeyFile != "" || c.CredentialRef != "":
		return fmt.Errorf("%w: it is keyless; the credentials stay on the host", ErrVsockRun)
	case c.OpenAITLS.CertFile != "" || c.OpenAITLS.KeyFile != "":
		return fmt.Errorf("%w: it uses no TLS client certificate", ErrVsockRun)
	case c.PlanUsage:
		return fmt.Errorf("%w: ADJUTANT_OPENAI_PLAN_USAGE does not apply", ErrVsockRun)
	case c.HiveURL != "":
		return fmt.Errorf("%w: HIVE_URL must be unset", ErrVsockRun)
	case c.Webhook.Enabled():
		return fmt.Errorf("%w: ADJUTANT_WEBHOOK_URLS must be unset", ErrVsockRun)
	case c.LocalMode != "":
		return fmt.Errorf("%w: ADJUTANT_LOCAL_MODE must be unset", ErrVsockRun)
	}
	c.OpenAIBaseURL = network.CanonicalVsockURL(port)
	return nil
}
