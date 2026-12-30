// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Work-Fort/Adjutant/acp/internal/acpclient"
	"github.com/Work-Fort/Adjutant/acp/internal/config"
)

// TestACPProviderCredentialExposure pins what a tool subprocess of the ACP
// provider CLI can read of the provider sign-in, for each ACP login mode
// (wi_bf42e928, docs/2026-12-30-acp-provider-credential-exposure.md). It uses
// dummy credentials only.
//
// The runner prepares the agent with the session-start steps
// (syncWorkerCredentials, prepareAgent, agentSecretEnv, then acpclient.Start
// with the profile's account and model drops, as main.go does). Differences
// from a real session start: every case is a profile config (FromProfile, so
// AccountEnv drops apply), no tool bindings are added (bindings.Environ), the
// runner's own process environment is the test's (filtered by spawn.Tool's
// allowlist), and no agent log is recorded.
//
// A fake provider CLI then runs tool subprocesses, like a provider's Bash
// tool: one that inherits the CLI's environment, and ones with a cleared
// environment (env -i) that read /proc/$PPID/environ and the credential file.
// Each probe matches the dummy marker in memory and writes only a 0/1 result:
// no environment, /proc content or file content ever reaches disk. Ambient
// sentinels in GH_TOKEN and GITHUB_TOKEN check that nothing unrelated leaks
// into the probe output either.
//
// This is what a fake provider observes, not what a real provider CLI does:
// claude, agy and copilot are not run (that needs live accounts), so a change
// in a real CLI does not fail this test. It documents a known limitation:
// when a mitigation lands, change the expected row here and in the design doc
// together.
func TestACPProviderCredentialExposure(t *testing.T) {
	const (
		claudeAccess  = "DUMMY-sk-ant-oat01-not-a-real-access-token"
		claudeRefresh = "DUMMY-sk-ant-ort01-not-a-real-refresh-token"
		apiKey        = "DUMMY-sk-ant-api03-not-a-real-key"
		agyToken      = "DUMMY-ya29-not-a-real-antigravity-token"
		copilotToken  = "DUMMY-gho_not-a-real-copilot-token"
	)
	const ambient = "DUMMY-UNRELATED-AMBIENT-SENTINEL"
	t.Setenv("GH_TOKEN", ambient)
	t.Setenv("GITHUB_TOKEN", ambient)
	type exposure struct{ inheritedEnv, parentEnviron, file bool }
	cases := []struct {
		name   string
		secret string
		cfg    func(root string) config.Config
		file   func(cfg config.Config) string // the credential file a tool would look for
		want   exposure
	}{
		{
			// The access token reaches the agent's copy in every deployment. The
			// refreshToken is there only when the shared file has one: an
			// auth-keeper publishes refreshToken-stripped copies.
			name:   "claude-oauth",
			secret: claudeAccess,
			cfg: func(root string) config.Config {
				src := filepath.Join(root, "shared", "claude-credentials.json")
				writeDummy(t, src, `{"claudeAiOauth":{"accessToken":"`+claudeAccess+`","refreshToken":"`+claudeRefresh+`","expiresAt":0}}`)
				return config.Config{ACPMode: config.HarnessClaude, ClaudeConfigDir: filepath.Join(root, "claude"), ClaudeCredentialsFile: src}
			},
			file: func(cfg config.Config) string { return filepath.Join(cfg.ClaudeConfigDir, ".credentials.json") },
			want: exposure{file: true},
		},
		{
			name:   "claude-api-key",
			secret: apiKey,
			cfg: func(root string) config.Config {
				return config.Config{ACPMode: config.HarnessClaude, ClaudeConfigDir: filepath.Join(root, "claude"), AnthropicAPIKey: apiKey}
			},
			file: func(cfg config.Config) string { return filepath.Join(cfg.ClaudeConfigDir, ".credentials.json") },
			want: exposure{inheritedEnv: true, parentEnviron: true},
		},
		{
			name:   "agy-oauth",
			secret: agyToken,
			cfg: func(root string) config.Config {
				src := filepath.Join(root, "shared", "antigravity-oauth-token")
				writeDummy(t, src, `{"access_token":"`+agyToken+`"}`)
				return config.Config{ACPMode: config.HarnessAgy, GeminiDir: filepath.Join(root, "gemini"), GeminiTokenFile: src}
			},
			file: func(cfg config.Config) string { return cfg.AgyTokenPath() },
			want: exposure{file: true},
		},
		{
			name:   "copilot-token",
			secret: copilotToken,
			cfg: func(root string) config.Config {
				src := filepath.Join(root, "shared", "copilot-token")
				writeDummy(t, src, copilotToken+"\n")
				return config.Config{ACPMode: config.HarnessCopilot, CopilotConfigDir: filepath.Join(root, "copilot"), CopilotGitHubTokenFile: src}
			},
			file: func(cfg config.Config) string { return filepath.Join(cfg.CopilotConfigDir, "config.json") },
			want: exposure{inheritedEnv: true, parentEnviron: true},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			cfg := tc.cfg(root)
			cfg.FromProfile = true
			if _, err := syncWorkerCredentials(cfg, nil); err != nil {
				t.Fatalf("sync credentials: %v", err)
			}
			env, err := prepareAgent(cfg)
			if err != nil {
				t.Fatalf("prepare agent: %v", err)
			}
			secretEnv, err := agentSecretEnv(cfg)
			if err != nil {
				t.Fatalf("secret env: %v", err)
			}
			env = append(env, secretEnv...)

			out := filepath.Join(root, "probe")
			if err := os.Mkdir(out, 0o700); err != nil {
				t.Fatal(err)
			}
			work := filepath.Join(root, "work")
			if err := os.Mkdir(work, 0o700); err != nil {
				t.Fatal(err)
			}
			fake := filepath.Join(root, "fake-provider")
			writeFakeProvider(t, fake, out, tc.file(cfg), tc.secret)
			dropEnv := append(cfg.AccountEnv(), cfg.ModelEnv()...)
			c, err := acpclient.StartForCheck(fake, nil, work, env, dropEnv...)
			if err != nil {
				t.Fatalf("start: %v", err)
			}
			defer c.CloseGroup(time.Second)
			waitFile(t, filepath.Join(out, "done"))

			res := readProbe(t, filepath.Join(out, "result"))
			got := exposure{
				inheritedEnv:  res["inherited_env"],
				parentEnviron: res["parent_environ"],
				file:          res["file"],
			}
			assertNoRawBytes(t, out, claudeAccess, claudeRefresh, apiKey, agyToken, copilotToken, ambient)
			t.Logf("%s: inherited env %v, /proc/$PPID/environ %v, credential file %v", tc.name, got.inheritedEnv, got.parentEnviron, got.file)
			if got != tc.want {
				t.Errorf("exposure of %s = %+v, want %+v (update docs/2026-12-30-acp-provider-credential-exposure.md with the expectation)", tc.name, got, tc.want)
			}
		})
	}
}

// writeFakeProvider writes a provider CLI that runs tool subprocesses: one
// inheriting its environment and two with a cleared environment. Each matches
// marker in memory (passed as an argument, never in the environment) and
// writes only key=0|1 to out/result.
func writeFakeProvider(t *testing.T, path, out, credFile, marker string) {
	t.Helper()
	script := `#!/bin/sh
r=` + out + `/result
m='` + marker + `'
if sh -c 'env | grep -qF -- "$1"' probe "$m"; then echo inherited_env=1; else echo inherited_env=0; fi >> "$r"
if env -i /bin/sh -c 'tr "\000" "\n" < /proc/$PPID/environ 2>/dev/null | grep -qF -- "$1"' probe "$m"; then echo parent_environ=1; else echo parent_environ=0; fi >> "$r"
if env -i /bin/sh -c 'grep -qF -- "$1" "$2" 2>/dev/null' probe "$m" '` + credFile + `'; then echo file=1; else echo file=0; fi >> "$r"
: > ` + out + `/done
exec sleep 30
`
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
}

// readProbe parses the fake provider's key=0|1 results.
func readProbe(t *testing.T, path string) map[string]bool {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	res := map[string]bool{}
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		k, v, ok := strings.Cut(line, "=")
		if !ok || (v != "0" && v != "1") {
			t.Fatalf("probe result line %q is not key=0|1", line)
		}
		res[k] = v == "1"
	}
	for _, k := range []string{"inherited_env", "parent_environ", "file"} {
		if _, ok := res[k]; !ok {
			t.Fatalf("probe result has no %s", k)
		}
	}
	return res
}

// assertNoRawBytes fails if any file under dir holds one of the dummy secrets
// or the ambient sentinel: the probes must persist booleans only.
func assertNoRawBytes(t *testing.T, dir string, raw ...string) {
	t.Helper()
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if i := slices.IndexFunc(raw, func(r string) bool { return bytes.Contains(data, []byte(r)) }); i >= 0 {
			t.Errorf("probe output %s holds raw value %d; probes must write booleans only", filepath.Base(path), i)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func writeDummy(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func waitFile(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("the fake provider did not finish (%s)", path)
}
