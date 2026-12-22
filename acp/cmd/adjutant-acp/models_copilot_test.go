// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Work-Fort/Adjutant/acp/internal/acpclient"
	"github.com/Work-Fort/Adjutant/acp/internal/config"
)

// fakeCopilotACP answers initialize and session/new like `copilot --acp`, and
// writes down how it was started.
const fakeCopilotACP = `#!/usr/bin/env bash
{ echo "ARGS=$*"; echo "TOKEN=$COPILOT_GITHUB_TOKEN"; echo "GH=$GH_TOKEN"; echo "HOME_SET=$([ -d "$COPILOT_HOME" ] && echo yes)"; } > "$FAKE_LOG.env"
while IFS= read -r line; do
  id=$(printf '%s' "$line" | sed -n 's/.*"id":\([0-9]*\).*/\1/p')
  method=$(printf '%s' "$line" | sed -n 's/.*"method":"\([^"]*\)".*/\1/p')
  case "$method" in
    initialize) printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1}}\n' "$id" ;;
    session/new)
      if [ -n "$FAKE_LEGACY" ]; then
        printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"s1","models":{"currentModelId":"gpt-5","availableModels":[{"modelId":"gpt-5","name":"GPT-5"},{"modelId":"claude-sonnet-4.5","name":"Claude Sonnet 4.5"}]}}}\n' "$id"
      else
        printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"s1","configOptions":[{"id":"model","category":"model","currentValue":"gpt-5","options":[{"value":"gpt-5","name":"GPT-5"},{"value":"claude-sonnet-4.5","name":"Claude Sonnet 4.5"}]}]}}\n' "$id"
      fi ;;
  esac
done
`

const copilotTestToken = "gho_testtoken123"

// copilotEnv installs the fake Copilot CLI in a tools folder and returns the
// config that finds it and its log file.
func copilotEnv(t *testing.T) (config.Config, string) {
	t.Helper()
	logFile := fakeModelsEnv(t)
	tools := t.TempDir()
	if err := os.MkdirAll(filepath.Join(tools, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tools, "bin", "copilot"), []byte(fakeCopilotACP), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ADJUTANT_TOOLS_DIR", tools)
	t.Setenv("GH_TOKEN", "gho_otheraccount")
	t.Setenv("FAKE_LEGACY", "")
	cfg, err := config.LoadFromLookup(os.LookupEnv)
	if err != nil {
		t.Fatal(err)
	}
	return cfg, logFile
}

// shareToken writes a sign-in as the keeper publishes it and returns its path.
func shareToken(t *testing.T, token string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "copilot-ref", "github-token")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func copilotCatalog() *fakeCatalog {
	h := newFakeCatalog()
	h.kinds["copilot"] = "github-copilot"
	return h
}

// After a sign-in, the models of the Copilot CLI's session are reported for
// the github-copilot account, with the account's own token.
func TestCopilotModelsReportedAfterSignIn(t *testing.T) {
	for _, legacy := range []string{"", "1"} {
		cfg, logFile := copilotEnv(t)
		t.Setenv("FAKE_LEGACY", legacy)
		h := copilotCatalog()
		r, err := newModelReporter(cfg)
		if err != nil {
			t.Fatal(err)
		}
		r.hive, r.keeper = h, true
		r.ask = func(context.Context, []string) (acpclient.ProviderModels, error) {
			t.Error("claude-agent-acp asked for a Copilot account")
			return acpclient.ProviderModels{}, nil
		}
		token := shareToken(t, copilotTestToken)
		r.copilotToken = func(a string) string {
			if a == "copilot" {
				return token
			}
			return ""
		}
		if err := r.round(context.Background(), "copilot", true, false, io.Discard); err != nil {
			t.Fatalf("legacy %q: %v", legacy, err)
		}
		if len(h.puts) != 1 || h.puts[0].Account != "copilot" || !h.puts[0].Complete {
			t.Fatalf("legacy %q: puts %+v", legacy, h.puts)
		}
		b, _ := json.Marshal(h.puts[0].Models)
		want := `[{"id":"claude-sonnet-4.5","display_name":"Claude Sonnet 4.5"},{"id":"gpt-5","display_name":"GPT-5"}]`
		if string(b) != want {
			t.Errorf("legacy %q: sent %s, want %s", legacy, b, want)
		}
		env, _ := os.ReadFile(logFile + ".env")
		for _, line := range []string{"TOKEN=" + copilotTestToken, "GH=\n", "HOME_SET=yes", "ARGS=--acp --stdio --available-tools "} {
			if !strings.Contains(string(env)+"\n", line) {
				t.Errorf("legacy %q: started with %q, want %q", legacy, env, line)
			}
		}
	}
}

// No token yet: nothing is asked and nothing is sent.
func TestCopilotModelsNoTokenNoPush(t *testing.T) {
	cases := map[string]func(t *testing.T) string{
		"unknown":      func(*testing.T) string { return "" },
		"not on share": func(t *testing.T) string { return filepath.Join(t.TempDir(), "ref", "github-token") },
		"empty":        func(t *testing.T) string { return shareToken(t, "") },
		"not a token":  func(t *testing.T) string { return shareToken(t, "hello") },
	}
	for name, file := range cases {
		t.Run(name, func(t *testing.T) {
			h := copilotCatalog()
			path := file(t)
			asked := 0
			r := modelReporter{hive: h, keeper: true,
				ask: func(context.Context, []string) (acpclient.ProviderModels, error) {
					asked++
					return knownAnswer, nil
				},
				askCopilot: func(context.Context, string) (acpclient.ProviderModels, error) {
					asked++
					return knownAnswer, nil
				},
				copilotToken: func(string) string { return path },
			}
			err := r.round(context.Background(), "copilot", true, false, io.Discard)
			if err == nil || len(h.puts) != 0 || asked != 0 {
				t.Fatalf("err %v, puts %d, asked %d", err, len(h.puts), asked)
			}
			if strings.Contains(err.Error(), "hello") {
				t.Errorf("the file's content is in the error: %v", err)
			}
		})
	}
	// The command has no sign-ins: it reports no Copilot account.
	h := copilotCatalog()
	r := modelReporter{hive: h, ask: func(context.Context, []string) (acpclient.ProviderModels, error) { return knownAnswer, nil }}
	if err := r.round(context.Background(), "copilot", true, false, io.Discard); err == nil || len(h.puts) != 0 {
		t.Fatalf("command: %v, puts %d", err, len(h.puts))
	}
	// A session without models: nothing made up is sent.
	h = copilotCatalog()
	path := shareToken(t, copilotTestToken)
	r = modelReporter{hive: h, keeper: true,
		askCopilot: func(context.Context, string) (acpclient.ProviderModels, error) {
			return acpclient.ProviderModels{}, nil
		},
		copilotToken: func(string) string { return path },
	}
	if err := r.round(context.Background(), "copilot", true, false, io.Discard); err == nil || len(h.puts) != 0 {
		t.Fatalf("no models: %v, puts %d", err, len(h.puts))
	}
}

// Claude accounts are still asked through claude-agent-acp, never the Copilot
// CLI.
func TestCopilotModelsClaudeUnchanged(t *testing.T) {
	h := copilotCatalog()
	var asked [][]string
	r := reporter(h, knownAnswer, nil, &asked)
	r.keeper = true
	r.askCopilot = func(context.Context, string) (acpclient.ProviderModels, error) {
		t.Error("the Copilot CLI was asked for a Claude account")
		return acpclient.ProviderModels{}, nil
	}
	r.copilotToken = func(string) string { return shareToken(t, copilotTestToken) }
	if err := r.round(context.Background(), "claude", true, false, io.Discard); err != nil {
		t.Fatal(err)
	}
	if len(asked) != 1 || len(h.puts) != 1 || h.puts[0].Account != "claude" {
		t.Fatalf("asked %v, puts %+v", asked, h.puts)
	}
	b, _ := json.Marshal(h.puts[0].Models)
	if !strings.Contains(string(b), "claude-opus-5-5") {
		t.Errorf("sent %s", b)
	}
}
