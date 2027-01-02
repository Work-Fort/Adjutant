// SPDX-License-Identifier: Apache-2.0

package config

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// The profile decides the harness: a pinned binary of another harness must not
// run, also when ADJUTANT_ACP_MODE is unset (Flow removes it for a routed
// worker) and defaults to the profile's harness.
func TestApplyProfilePinnedBinary(t *testing.T) {
	tools, share, secrets := t.TempDir(), t.TempDir(), t.TempDir()
	toolsBin := func(name string) string { return filepath.Join(tools, "bin", name) }
	custom := filepath.Join(t.TempDir(), "my-agent")
	for _, f := range []string{
		toolsBin("agy"), toolsBin("claude-agent-acp"), toolsBin("claude"), toolsBin("copilot"), toolsBin("grok"), custom,
		filepath.Join(share, "ref", "antigravity-oauth-token"),
		filepath.Join(share, "ref", ".credentials.json"),
		filepath.Join(share, "ref", "auth.json"),
		filepath.Join(secrets, "ref"),
	} {
		if err := os.MkdirAll(filepath.Dir(f), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f, []byte("x"), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	for _, tc := range []struct {
		name, mode, bin, harness, want string
		keepArgs                       bool
	}{
		{"claude pin, mode unset, agy", "", toolsBin("claude-agent-acp"), "agy", toolsBin("agy"), false},
		{"claude pin, mode unset, claude", "", toolsBin("claude-agent-acp"), "claude-agent-acp", toolsBin("claude-agent-acp"), false},
		{"claude pin, mode unset, copilot", "", toolsBin("claude-agent-acp"), "copilot", toolsBin("copilot"), false},
		{"claude pin, claude mode, agy", "claude-agent-acp", toolsBin("claude-agent-acp"), "agy", toolsBin("agy"), false},
		{"claude pin, claude mode, claude", "claude-agent-acp", toolsBin("claude-agent-acp"), "claude-agent-acp", toolsBin("claude-agent-acp"), true},
		{"agy pin, claude mode, claude", "claude", toolsBin("agy"), "claude-agent-acp", toolsBin("claude-agent-acp"), false},
		{"agy pin, mode unset, agy", "", toolsBin("agy"), "agy", toolsBin("agy"), true},
		{"claude pin, mode unset, grok", "", toolsBin("claude-agent-acp"), "grok", toolsBin("grok"), false},
		{"agy pin, claude mode, grok", "claude", toolsBin("agy"), "grok", toolsBin("grok"), false},
		{"grok pin, grok mode, grok", "grok", toolsBin("grok"), "grok", toolsBin("grok"), true},
		{"grok pin, mode unset, agy", "", toolsBin("grok"), "agy", toolsBin("agy"), false},
		{"grok pin, grok mode, claude", "grok", toolsBin("grok"), "claude-agent-acp", toolsBin("claude-agent-acp"), false},
		{"grok pin, grok mode, copilot", "grok", toolsBin("grok"), "copilot", toolsBin("copilot"), false},
		{"custom binary, mode unset, agy", "", custom, "agy", custom, true},
		{"custom binary, claude mode, agy", "claude", custom, "agy", toolsBin("agy"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := map[string]string{
				"ADJUTANT_ACP_MODE":       tc.mode,
				"ADJUTANT_ACP_BIN":        tc.bin,
				"ADJUTANT_ACP_ARGS":       "--pinned",
				"ADJUTANT_TOOLS_DIR":      tools,
				"ADJUTANT_AUTH_SHARE_DIR": share,
				"ADJUTANT_SECRETS_DIR":    secrets,
				"ADJUTANT_STATE_DIR":      t.TempDir(),
			}
			cfg, err := LoadFromEnv(func(k string) string { return env[k] })
			if err != nil {
				t.Fatal(err)
			}
			if err := cfg.ApplyProfile(&Profile{Harness: tc.harness, CredentialRef: "ref"}); err != nil {
				t.Fatalf("ApplyProfile: %v", err)
			}
			if cfg.ACPBin != tc.want {
				t.Errorf("ACPBin %q, want %q", cfg.ACPBin, tc.want)
			}
			if got := slices.Equal(cfg.ACPArgs, []string{"--pinned"}); got != tc.keepArgs {
				t.Errorf("ACPArgs %q, want pinned args kept: %v", cfg.ACPArgs, tc.keepArgs)
			}
		})
	}
}
