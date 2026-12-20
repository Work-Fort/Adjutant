// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Work-Fort/Adjutant/acp/internal/config"
)

func TestModelsRoundReportsSizesAndLeavesOutFailed(t *testing.T) {
	h := newFakeCatalog()
	var asked [][]string
	r := reporter(h, knownAnswer, nil, &asked)
	r.sizes = func(_ context.Context, ids []string) map[string]int {
		if strings.Join(ids, " ") != "claude-haiku-4-5 claude-haiku-5-5 claude-opus-5-5" {
			t.Errorf("ids: %v", ids)
		}
		return map[string]int{"claude-opus-5-5": 1000000, "claude-haiku-4-5": 200000}
	}
	if err := r.round(context.Background(), "claude", true, false, os.Stderr); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(h.puts[0].Models)
	want := `[{"id":"claude-haiku-4-5","display_name":"Haiku 4.5","context_window":200000},{"id":"claude-haiku-5-5","display_name":"Haiku 5.5"},{"id":"claude-opus-5-5","display_name":"Opus 5.5","context_window":1000000}]`
	if string(b) != want {
		t.Errorf("put: %s", b)
	}
}

// fakeClaude answers get_context_usage like Claude Code: the size depends on
// --model, "bad" fails, and the environment is logged.
func fakeClaude(t *testing.T) (bin, log string) {
	t.Helper()
	dir := t.TempDir()
	log = filepath.Join(dir, "log")
	bin = filepath.Join(dir, "claude")
	script := `#!/bin/sh
model=""
while [ $# -gt 0 ]; do [ "$1" = "--model" ] && model="$2"; shift; done
echo "$model|$CLAUDE_CONFIG_DIR|$CLAUDE_CODE_AUTO_COMPACT_WINDOW|$CLAUDE_CODE_OAUTH_TOKEN|$ANTHROPIC_API_KEY" >> ` + log + `
read line
case "$model" in
bad) echo '{"type":"control_response","response":{"subtype":"error","request_id":"size","error":"nope"}}';;
none) echo '{"type":"control_response","response":{"subtype":"success","request_id":"size","response":{}}}';;
small) echo '{"type":"system"}'; echo '{"type":"control_response","response":{"subtype":"success","request_id":"size","response":{"rawMaxTokens":200000,"maxTokens":150000}}}';;
*) echo '{"type":"control_response","response":{"subtype":"success","request_id":"size","response":{"rawMaxTokens":1000000}}}';;
esac
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin, log
}

func TestClaudeModelSizes(t *testing.T) {
	bin, logFile := fakeClaude(t)
	t.Setenv("CLAUDE_CODE_AUTO_COMPACT_WINDOW", "400000")
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "oauth")
	t.Setenv("ANTHROPIC_API_KEY", "key")
	realCfg := filepath.Join(t.TempDir(), "real")
	t.Setenv("CLAUDE_CONFIG_DIR", realCfg)
	got := claudeModelSizes(config.Config{ClaudeCodeExecutable: bin})(context.Background(), []string{"big", "small", "bad", "none"})
	if len(got) != 2 || got["big"] != 1000000 || got["small"] != 200000 {
		t.Errorf("sizes: %v", got)
	}
	b, _ := os.ReadFile(logFile)
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	if len(lines) != 4 {
		t.Fatalf("log: %s", b)
	}
	for _, l := range lines {
		f := strings.Split(l, "|")
		if f[1] == "" || f[1] == realCfg || f[2] != "" || f[3] != "" || f[4] != "" {
			t.Errorf("not isolated: %q", l)
		}
		if _, err := os.Stat(f[1]); err == nil {
			t.Errorf("config folder %s is left", f[1])
		}
	}
}

func TestClaudeModelSizesMissingBinary(t *testing.T) {
	got := claudeModelSizes(config.Config{ClaudeCodeExecutable: "/nonexistent/claude"})(context.Background(), []string{"x"})
	if len(got) != 0 {
		t.Errorf("sizes: %v", got)
	}
}

// A size reader that blocks until its context ends must not cost the report.
func TestModelsRoundSizesNeverCostTheReport(t *testing.T) {
	h := newFakeCatalog()
	var asked [][]string
	r := reporter(h, knownAnswer, nil, &asked)
	r.sizes = func(ctx context.Context, _ []string) map[string]int {
		<-ctx.Done()
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := r.round(ctx, "claude", true, false, os.Stderr); err != nil {
		t.Fatal(err)
	}
	if len(h.puts) != 1 {
		t.Fatalf("puts: %d", len(h.puts))
	}
	for _, m := range h.puts[0].Models {
		if m.ContextWindow != nil {
			t.Errorf("%s has a size", m.ID)
		}
	}
}

// The sizes are read once per pass, and again in the next pass.
func TestModelRoundsReadSizesOncePerPass(t *testing.T) {
	h := newFakeCatalog()
	var asked [][]string
	r := reporter(h, knownAnswer, nil, &asked)
	reads := 0
	r.sizes = func(_ context.Context, ids []string) map[string]int {
		reads += len(ids)
		out := map[string]int{}
		for _, id := range ids {
			out[id] = 1000000
		}
		return out
	}
	modelRounds(context.Background(), r, []string{"claude", "claude"}, true, false, 0, time.Minute, os.Stderr)
	if reads != 3 || len(h.puts) != 2 {
		t.Errorf("reads %d, puts %d", reads, len(h.puts))
	}
	if h.puts[1].Models[0].ContextWindow == nil {
		t.Error("second account lacks the sizes")
	}
	modelRounds(context.Background(), r, []string{"claude"}, true, false, 0, time.Minute, os.Stderr)
	if reads != 6 {
		t.Errorf("next pass must read again: %d", reads)
	}
}

// A read that ends with its context leaves no process behind.
func TestReadClaudeModelSizeKillsOnTimeout(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "claude")
	pidf := filepath.Join(dir, "pid")
	os.WriteFile(bin, []byte("#!/bin/sh\necho $$ > "+pidf+"\nsleep 60 &\nwait\n"), 0o755)
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	if _, err := readClaudeModelSize(ctx, config.Config{ClaudeCodeExecutable: bin}, "m"); err == nil {
		t.Fatal("expected error")
	}
	b, _ := os.ReadFile(pidf)
	if processRunsText(strings.TrimSpace(string(b))) {
		t.Error("process is left")
	}
}
