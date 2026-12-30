// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"path/filepath"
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
// The runner prepares the agent exactly as a session start does
// (syncWorkerCredentials, prepareAgent, agentSecretEnv, acpclient.Start). A
// fake provider CLI then runs two tool subprocesses, like a provider's Bash
// tool: one that inherits the CLI's environment, and one with a scrubbed
// environment (env -i) that reads /proc/$PPID/environ and the credential file.
//
// The provider CLI and its tools share one UID whether or not the UID split
// is active (both are spawn.Tool children, UID 1000), so the result is the
// same in this unprivileged test as in the image. This test documents a known
// limitation: when a mitigation lands, change the expected row here and in the
// design doc together.
func TestACPProviderCredentialExposure(t *testing.T) {
	const (
		claudeAccess  = "DUMMY-sk-ant-oat01-not-a-real-access-token"
		claudeRefresh = "DUMMY-sk-ant-ort01-not-a-real-refresh-token"
		apiKey        = "DUMMY-sk-ant-api03-not-a-real-key"
		agyToken      = "DUMMY-ya29-not-a-real-antigravity-token"
		copilotToken  = "DUMMY-gho_not-a-real-copilot-token"
	)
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
			writeFakeProvider(t, fake, out, tc.file(cfg))
			c, err := acpclient.StartForCheck(fake, nil, work, env)
			if err != nil {
				t.Fatalf("start: %v", err)
			}
			defer c.CloseGroup(time.Second)
			waitFile(t, filepath.Join(out, "done"))

			got := exposure{
				inheritedEnv:  fileHas(t, filepath.Join(out, "inherited-env"), tc.secret),
				parentEnviron: fileHas(t, filepath.Join(out, "parent-environ"), tc.secret),
				file:          fileHas(t, filepath.Join(out, "file"), tc.secret),
			}
			t.Logf("%s: inherited env %v, /proc/$PPID/environ %v, credential file %v", tc.name, got.inheritedEnv, got.parentEnviron, got.file)
			if got != tc.want {
				t.Errorf("exposure of %s = %+v, want %+v (update docs/2026-12-30-acp-provider-credential-exposure.md with the expectation)", tc.name, got, tc.want)
			}
		})
	}
}

// writeFakeProvider writes a provider CLI that runs two tool subprocesses: one
// inheriting its environment and one with a scrubbed environment.
func writeFakeProvider(t *testing.T, path, out, credFile string) {
	t.Helper()
	script := `#!/bin/sh
sh -c 'env' > ` + out + `/inherited-env 2>/dev/null
env -i /bin/sh -c 'tr "\000" "\n" < /proc/$PPID/environ; :' > ` + out + `/parent-environ 2>/dev/null
env -i /bin/sh -c 'cat "$1" 2>/dev/null; :' probe '` + credFile + `' > ` + out + `/file
: > ` + out + `/done
exec sleep 30
`
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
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

func fileHas(t *testing.T, path, secret string) bool {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Contains(string(data), secret)
}
