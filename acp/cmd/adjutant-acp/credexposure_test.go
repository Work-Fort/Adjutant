// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Work-Fort/Adjutant/acp/internal/acpclient"
	"github.com/Work-Fort/Adjutant/acp/internal/auth"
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
// The test body runs in a re-executed helper process with an explicit minimal
// synthetic environment (fixed system PATH, temporary HOME and TMPDIR; TestMain
// adds its empty temp folders, and the helper sets the ambient sentinels): the runner's environment is the helper's, so nothing
// from the developer's or CI's environment (other providers' settings,
// authenticated proxies) reaches the provider CLI. The parent sets an
// allowlisted synthetic sentinel (HTTPS_PROXY, OPENAI_API_KEY) and the helper
// checks it is absent from its own environment and from the provider CLI's.
// Production spawn code is unchanged.
//
// This is what a fake provider observes, not what a real provider CLI does:
// claude, agy, copilot and grok are not run (that needs live accounts), so a change
// in a real CLI does not fail this test. It documents a known limitation:
// when a mitigation lands, change the expected row here and in the design doc
// together.
func TestACPProviderCredentialExposure(t *testing.T) {
	if os.Getenv(credExposureHelperEnv) != "1" {
		runCredExposureHelper(t)
		return
	}
	tmp := os.Getenv("TMPDIR")
	for _, kv := range os.Environ() {
		name, value, _ := strings.Cut(kv, "=")
		if strings.Contains(kv, credExposureParentSentinel) {
			t.Fatalf("helper environment holds the parent sentinel (in %s)", name)
		}
		switch {
		case slices.Contains(credExposureHelperNames, name):
		case slices.Contains(credExposureTestMainDirs, name) && tmp != "" && strings.HasPrefix(value, tmp+string(filepath.Separator)):
		default:
			t.Fatalf("helper environment has %s, which neither the parent nor TestMain set", name)
		}
	}
	// TestMain unsets GH_TOKEN and GITHUB_TOKEN: set the ambient sentinels here.
	t.Setenv("GH_TOKEN", credExposureAmbient)
	t.Setenv("GITHUB_TOKEN", credExposureAmbient)
	const (
		claudeAccess  = "DUMMY-sk-ant-oat01-not-a-real-access-token"
		claudeRefresh = "DUMMY-sk-ant-ort01-not-a-real-refresh-token"
		apiKey        = "DUMMY-sk-ant-api03-not-a-real-key"
		agyToken      = "DUMMY-ya29-not-a-real-antigravity-token"
		copilotToken  = "DUMMY-gho_not-a-real-copilot-token"
		grokAccess    = "DUMMY-not-a-real-grok-access-token"
		grokRefresh   = "DUMMY-not-a-real-grok-refresh-token"
		xaiKey        = "DUMMY-xai-not-a-real-key"
	)
	const ambient = credExposureAmbient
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
		{
			// As the auth-keeper publishes it: without the refresh token.
			name:   "grok-oauth",
			secret: grokAccess,
			cfg: func(root string) config.Config {
				published, err := auth.StripGrokCredentials([]byte(grokSignIn(grokAccess, grokRefresh, time.Hour)))
				if err != nil || bytes.Contains(published, []byte(grokRefresh)) {
					t.Fatalf("published sign-in: %v", err)
				}
				src := filepath.Join(root, "shared", "auth.json")
				writeDummy(t, src, string(published))
				return config.Config{ACPMode: config.HarnessGrok, GrokConfigDir: filepath.Join(root, "grok"), GrokAuthFile: src}
			},
			file: func(cfg config.Config) string { return cfg.GrokAuthPath() },
			want: exposure{file: true},
		},
		{
			// Only without a profile and without a shared sign-in.
			name:   "grok-api-key",
			secret: xaiKey,
			cfg: func(root string) config.Config {
				return config.Config{ACPMode: config.HarnessGrok, GrokConfigDir: filepath.Join(root, "grok"), XAIAPIKey: xaiKey}
			},
			file: func(cfg config.Config) string { return cfg.GrokAuthPath() },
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
			writeFakeProvider(t, fake, out, tc.file(cfg), tc.secret, credExposureParentSentinel)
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
			if res["parent_sentinel"] {
				t.Errorf("the provider CLI's environment holds the parent sentinel: the helper is not isolated")
			}
			assertNoRawBytes(t, out, claudeAccess, claudeRefresh, apiKey, agyToken, copilotToken, grokAccess, grokRefresh, xaiKey, ambient, credExposureParentSentinel)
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
func writeFakeProvider(t *testing.T, path, out, credFile, marker, sentinel string) {
	t.Helper()
	script := `#!/bin/sh
r=` + out + `/result
m='` + marker + `'
s='` + sentinel + `'
if env | grep -qF -- "$s"; then echo parent_sentinel=1; else echo parent_sentinel=0; fi >> "$r"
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
	for i, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		k, v, ok := strings.Cut(line, "=")
		if !ok || (v != "0" && v != "1") {
			// The line is not printed: a broken probe could have written raw input.
			t.Fatalf("probe result line %d is not key=0|1", i+1)
		}
		res[k] = v == "1"
	}
	for _, k := range []string{"parent_sentinel", "inherited_env", "parent_environ", "file"} {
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

const (
	credExposureHelperEnv      = "ADJUTANT_CREDEXPOSURE_HELPER"
	credExposureAmbient        = "DUMMY-UNRELATED-AMBIENT-SENTINEL"
	credExposureParentSentinel = "DUMMY-PARENT-ENV-SENTINEL-MUST-NOT-REACH-HELPER"
)

// credExposureHelperNames is the environment the parent gives the helper.
var credExposureHelperNames = []string{"PATH", "HOME", "TMPDIR", credExposureHelperEnv}

// credExposureTestMainDirs are the empty temp folders TestMain sets, under
// the helper's TMPDIR.
var credExposureTestMainDirs = []string{"ADJUTANT_AUTH_SHARE_DIR", "ADJUTANT_SECRETS_DIR", "ADJUTANT_STATE_DIR"}

// runCredExposureHelper re-executes this test in a helper process whose
// environment is exactly credExposureHelperNames (plus TestMain's temp
// folders), with allowlisted synthetic
// sentinels set in the parent only.
func runCredExposureHelper(t *testing.T) {
	t.Setenv("HTTPS_PROXY", "http://user:"+credExposureParentSentinel+"@proxy.invalid:3128")
	t.Setenv("OPENAI_API_KEY", credExposureParentSentinel)
	root := t.TempDir()
	home := filepath.Join(root, "home")
	tmp := filepath.Join(root, "tmp")
	for _, d := range []string{home, tmp} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestACPProviderCredentialExposure$", "-test.v", "-test.count=1")
	cmd.Env = []string{
		"PATH=/usr/bin:/bin",
		"HOME=" + home,
		"TMPDIR=" + tmp,
		credExposureHelperEnv + "=1",
	}
	out, err := cmd.CombinedOutput()
	if bytes.Contains(out, []byte(credExposureParentSentinel)) {
		t.Errorf("helper output holds the parent sentinel (output not shown)")
	} else {
		t.Logf("helper output:\n%s", out)
	}
	if err != nil {
		t.Fatalf("helper: %v", err)
	}
	if !bytes.Contains(out, []byte("--- PASS: TestACPProviderCredentialExposure")) {
		t.Fatalf("the helper did not run the test")
	}
	assertNoRawBytes(t, root, credExposureParentSentinel)
}
