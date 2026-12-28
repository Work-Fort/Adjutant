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

// vsockForbiddenEnv are the variables that must be unset (or blank) when the
// base URL is vsock://: credentials (the host holds them), proxies, and the
// WorkFort services and outputs an isolated run must not reach.
var vsockForbiddenEnv = []string{
	"ADJUTANT_OPENAI_API_KEY", "ADJUTANT_OPENAI_API_KEY_FILE",
	"ADJUTANT_NATIVE_API_KEY", "ADJUTANT_NATIVE_API_KEY_FILE",
	"ADJUTANT_ANTHROPIC_API_KEY", "ADJUTANT_ANTHROPIC_API_KEY_FILE",
	"ADJUTANT_GOOGLE_API_KEY_FILE",
	"ADJUTANT_CREDENTIAL_REF", "ADJUTANT_AUTH_SHARE_DIR", "ADJUTANT_TOOL_CREDENTIALS_DIR",
	"ADJUTANT_TLS_CERT", "ADJUTANT_TLS_KEY",
	"ADJUTANT_OPENAI_TLS_CERT", "ADJUTANT_OPENAI_TLS_KEY",
	"ADJUTANT_NATIVE_TLS_CERT", "ADJUTANT_NATIVE_TLS_KEY",
	network.ProxyFileEnv,
	"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY",
	"HIVE_URL", "FLOW_URL", "FLOW_WORK_ITEM_ID",
	"SHARKFIN_URL", "SHARKFIN_DAEMON",
	"ADJUTANT_WEBHOOK_URLS", "ADJUTANT_LOCAL_MODE",
	"ADJUTANT_OPENAI_PLAN_USAGE", "ADJUTANT_AUTH_KEEPER",
}

// baseURLEnv are the variables that can hold the inference base URL.
var baseURLEnv = []string{"ADJUTANT_NATIVE_BASE_URL", "ADJUTANT_OPENAI_BASE_URL", "ADJUTANT_ANTHROPIC_BASE_URL", "ADJUTANT_GOOGLE_BASE_URL"}

// UsesVsock reports whether any base URL variable of the environment is a
// vsock:// URL.
func UsesVsock(lookup func(string) (string, bool)) bool {
	return slices.ContainsFunc(baseURLEnv, func(name string) bool {
		v, _ := lookup(name)
		return network.IsVsockURL(v)
	})
}

// CheckVsockRun fails closed when the environment asks for the vsock
// transport outside an isolated run. standalonePrompt is true only for
// `adjutant-native --prompt-file`; every other mode (daemon, Flow worker,
// models, --check, the auth keeper) is refused. Credentials, proxy settings,
// Hive, Flow, Sharkfin and webhooks are refused too. Without a vsock:// base
// URL it returns nil.
func CheckVsockRun(lookup func(string) (string, bool), standalonePrompt bool) error {
	if !UsesVsock(lookup) {
		return nil
	}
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
	for _, name := range vsockForbiddenEnv {
		for _, n := range []string{name, strings.ToLower(name)} {
			if v, ok := lookup(n); ok && strings.TrimSpace(v) != "" && !slices.Contains(set, n) {
				set = append(set, n)
			}
		}
	}
	if len(set) > 0 {
		return fmt.Errorf("%w: unset %s (credentials, proxies and WorkFort services stay outside an isolated run)", ErrVsockRun, strings.Join(set, ", "))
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
