// SPDX-License-Identifier: Apache-2.0

package config

import (
	"os"
	"path/filepath"
)

// GrokAuthName is the Grok Build CLI's sign-in file, in GROK_HOME and in a
// shared credential folder.
const GrokAuthName = "auth.json"

// GrokAuthPath is where the Grok Build CLI reads its sign-in.
func (c Config) GrokAuthPath() string { return filepath.Join(c.GrokConfigDir, GrokAuthName) }

// GrokSubscription reports whether the Grok Build CLI must run on a
// subscription sign-in: always, unless the environment gave an API key.
func (c Config) GrokSubscription() bool { return c.XAIAPIKey == "" }

func isGrokProvider(p string) bool { return p == ProviderGrok || p == HarnessGrok }

// GrokProgram is the Grok Build CLI: GROK_EXECUTABLE, else the one in the tools
// folder, in PATH or in /usr/local/bin. An explicit ADJUTANT_ACP_BIN wins over
// it in grok mode.
func (c Config) GrokProgram() string {
	if c.grokExec != "" {
		return c.grokExec
	}
	fallback := c.grokPath
	if fallback == "" {
		fallback = "/usr/local/bin/" + HarnessGrok
	}
	return resolveToolsBinary(c.ToolsDir, HarnessGrok, fallback)
}

// GrokExplicit is GROK_EXECUTABLE as set, "" if it is not set.
func (c Config) GrokExplicit() string { return c.grokExec }

// GrokConnector is the binary and the arguments of the Grok Build CLI's ACP
// server, whatever the mode is. An explicit ADJUTANT_ACP_BIN is kept only in
// grok mode.
func (c Config) GrokConnector() (bin string, args []string) {
	if c.ACPMode == HarnessGrok && c.explicit.bin != "" {
		return c.explicit.bin, grokArgs()
	}
	return c.GrokProgram(), grokArgs()
}

// grokArgs are the arguments of the ACP server. --no-leader keeps the session
// in this process: xAI can switch on a shared background process, which would
// outlive a change of the account.
func grokArgs() []string { return []string{"agent", "--no-leader", "stdio"} }

// GrokAccountEnv lists the variables that sign the Grok Build CLI in, or send
// its sign-in to another server. None of them reaches a child unless the runner
// sets it (spawn's allowlist has no GROK_ and no XAI_ variable).
func GrokAccountEnv() []string {
	return []string{
		"XAI_API_KEY", "GROK_CODE_XAI_API_KEY", "GROK_DEPLOYMENT_KEY", "GROK_EXTRA_AUTH_KEY",
		"GROK_AUTH", "GROK_AUTH_PATH", "GROK_AUTH_PROVIDER_COMMAND",
		"GROK_OIDC_ISSUER", "GROK_OIDC_CLIENT_ID", "GROK_OAUTH2_ISSUER", "GROK_OAUTH2_CLIENT_ID",
		"GROK_CLI_CHAT_PROXY_BASE_URL", "GROK_XAI_API_BASE_URL", "GROK_MODELS_BASE_URL",
	}
}

// findInPath returns the first executable file called name in the absolute
// folders of path, or "".
func findInPath(path, name string) string {
	for _, dir := range filepath.SplitList(path) {
		if !filepath.IsAbs(dir) {
			continue
		}
		candidate := filepath.Join(dir, name)
		if info, err := os.Stat(candidate); err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0o111 != 0 {
			return candidate
		}
	}
	return ""
}
