// SPDX-License-Identifier: Apache-2.0

package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// credentialEnvPrefixes are the process variables that can carry a credential
// or point at one; config tests never inherit them from the host.
var credentialEnvPrefixes = []string{"ADJUTANT_", "ALLOT_", "CLAUDE_", "COPILOT_", "ANTHROPIC_", "HIVE_"}

var credentialEnvNames = []string{"GH_TOKEN", "GITHUB_TOKEN"}

// testHarnessEnvPrefixes are test-harness markers that look like runner
// variables but carry no credential. ADJUTANT_TLSTEST_CHILD tells a re-executed
// test binary that it is the child (internal/tlstest); clearing it makes every
// child spawn another one, without end.
var testHarnessEnvPrefixes = []string{"ADJUTANT_TLSTEST_"}

func isCredentialEnv(name string) bool {
	for _, p := range testHarnessEnvPrefixes {
		if strings.HasPrefix(name, p) {
			return false
		}
	}
	for _, p := range credentialEnvPrefixes {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	for _, n := range credentialEnvNames {
		if name == n {
			return true
		}
	}
	return false
}

// TestMain points the default credential and state paths at a temp root and
// clears credential variables, so no test in this package reads the host's
// /run/workfort-auth, /run/secrets or /state, even one that forgets to set
// them.
func TestMain(m *testing.M) {
	os.Exit(runIsolated(m))
}

func runIsolated(m *testing.M) int {
	root, err := os.MkdirTemp("", "adjutant-config-test-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer os.RemoveAll(root)
	for _, kv := range os.Environ() {
		if name, _, _ := strings.Cut(kv, "="); isCredentialEnv(name) {
			os.Unsetenv(name)
		}
	}
	setDefaultPaths(root)
	return m.Run()
}

func setDefaultPaths(root string) {
	defaultSecretsDir = filepath.Join(root, "run", "secrets")
	defaultAuthShareDir = filepath.Join(root, "run", "workfort-auth")
	defaultStateDir = filepath.Join(root, "state")
}

// clearCredentialEnv unsets every credential variable for the test and
// restores them afterwards.
func clearCredentialEnv(t *testing.T) {
	t.Helper()
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		if isCredentialEnv(name) {
			t.Setenv(name, "") // registers the restore
			os.Unsetenv(name)
		}
	}
}

// isolateHostPaths gives the test its own temp root for the default secrets,
// sign-in share and state paths and clears credential variables. It returns
// the root; the defaults are <root>/run/secrets, <root>/run/workfort-auth and
// <root>/state.
func isolateHostPaths(t *testing.T) string {
	t.Helper()
	clearCredentialEnv(t)
	secrets, share, state := defaultSecretsDir, defaultAuthShareDir, defaultStateDir
	t.Cleanup(func() { defaultSecretsDir, defaultAuthShareDir, defaultStateDir = secrets, share, state })
	root := t.TempDir()
	setDefaultPaths(root)
	return root
}

// simulateHostSignIn isolates the test's host paths and creates
// <default auth share>/<ref>/<name> for each ref inside the test's temp root,
// as on a Lead or worker VM where the sign-in share exists.
func simulateHostSignIn(t *testing.T, name string, creds map[string]string) {
	t.Helper()
	isolateHostPaths(t)
	for ref, value := range creds {
		dir := filepath.Join(defaultAuthShareDir, ref)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(value+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// TestSimulatedHostSignInIsSeen proves the simulation is real: a config that
// keeps the default sign-in share reads the simulated token, so tests that set
// their own share are shown not to depend on the host.
func TestSimulatedHostSignInIsSeen(t *testing.T) {
	simulateHostSignIn(t, "github-token", map[string]string{"copilot-token": "ghp-host-share"})
	tools := t.TempDir()
	if err := os.MkdirAll(filepath.Join(tools, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tools, "bin", "copilot"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"ADJUTANT_ACP_MODE": "copilot", "ADJUTANT_TOOLS_DIR": tools, "ADJUTANT_SECRETS_DIR": t.TempDir()}
	cfg, err := LoadFromEnv(func(k string) string { return env[k] })
	if err != nil {
		t.Fatalf("load with the default share: %v", err)
	}
	if err := cfg.ApplyProfile(&Profile{Harness: "copilot", CredentialRef: "copilot-token"}); err != nil {
		t.Fatalf("ApplyProfile: %v", err)
	}
	token, err := cfg.CopilotToken()
	if cfg.AuthShareDir != defaultAuthShareDir || err != nil || token != "ghp-host-share" {
		t.Fatalf("default share not used: share=%q err=%v token_from_share=%v", cfg.AuthShareDir, err, token == "ghp-host-share")
	}
}

func TestDefaultPathsNeverPointAtHost(t *testing.T) {
	cfg, err := LoadFromEnv(func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	for name, p := range map[string]string{"SecretsDir": cfg.SecretsDir, "AuthShareDir": cfg.AuthShareDir, "StateDir": cfg.StateDir} {
		if !strings.HasPrefix(p, os.TempDir()) {
			t.Errorf("%s = %q, want a path under the test temp root", name, p)
		}
	}
}

func TestConfigPrintRedactsSecrets(t *testing.T) {
	const apiKey, ghToken, xaiKey, hiveToken, hookKey = "sk-ant-secret-api-key", "ghp-secret-token", "xai-secret-key", "hive-secret-token", "hook-secret-key"
	cfg := Config{AnthropicAPIKey: apiKey, CopilotGitHubToken: ghToken, XAIAPIKey: xaiKey, HiveToken: hiveToken, Model: "visible-model"}
	cfg.Webhook.Key = []byte(hookKey)
	secrets := []string{apiKey, ghToken, xaiKey, hiveToken, hookKey, fmt.Sprint([]byte(hookKey))}
	for _, verb := range []string{"%v", "%+v", "%#v", "%s"} {
		for _, v := range []any{cfg, &cfg} {
			out := fmt.Sprintf(verb, v)
			for _, secret := range secrets {
				if strings.Contains(out, secret) {
					t.Errorf("%s printed a secret", verb)
				}
			}
			if !strings.Contains(out, "visible-model") || !strings.Contains(out, redactedValue) {
				t.Errorf("%s: want the model and %s in the output", verb, redactedValue)
			}
		}
	}
	if cfg.AnthropicAPIKey != apiKey || cfg.CopilotGitHubToken != ghToken || cfg.HiveToken != hiveToken || string(cfg.Webhook.Key) != hookKey {
		t.Error("printing changed the Config")
	}
	out := cfg.LogValue().String()
	for _, secret := range secrets {
		if strings.Contains(out, secret) {
			t.Error("LogValue leaked a secret")
		}
	}
}
