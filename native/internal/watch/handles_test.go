// SPDX-License-Identifier: Apache-2.0

package watch

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestResolveHandle(t *testing.T) {
	tests := []struct {
		name        string
		agentName   string
		override    string
		overrideSet bool
		want        string
	}{
		{name: "simple project openai", agentName: "agent-sharkfin-openai", want: "sharkfin"},
		{name: "simple project antigravity", agentName: "agent-adjutant-antigravity", want: "adjutant"},
		{name: "hyphenated project", agentName: "agent-kazatronics-showrunner-openai", want: "kazatronics-showrunner"},
		{name: "role suffix skipped", agentName: "agent-kazatronics-showrunner-openai-editor", want: ""},
		{name: "standalone non-agent", agentName: "adjutant-native", want: ""},
		{name: "missing project prefix", agentName: "agent-openai", want: ""},
		{name: "unknown runtime", agentName: "agent-foo-bar", want: ""},
		{name: "override replaces derived", agentName: "agent-kazatronics-showrunner-openai-editor", override: "editor", overrideSet: true, want: "editor"},
		{name: "explicit empty override skips", agentName: "agent-sharkfin-openai", override: "", overrideSet: true, want: ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := ResolveHandle(tc.agentName, tc.override, tc.overrideSet); got != tc.want {
				t.Fatalf("ResolveHandle(%q, %q, %v) = %q, want %q", tc.agentName, tc.override, tc.overrideSet, got, tc.want)
			}
		})
	}
}

func TestClaimHandleCLI(t *testing.T) {
	dir := t.TempDir()
	logFile := filepath.Join(dir, "invocations.log")
	stub := filepath.Join(dir, "sharkfin")
	script := `#!/bin/sh
printf '%s\n' "$*" >> "` + logFile + `"
MODE=$(cat "$(dirname "$0")/mode" 2>/dev/null) # runner helpers get no test env (spawn.Runner)
case "${MODE:-ok}" in
  ok)
    printf '{"slug":"%s","holder":"agent-adjutant-native","changed":true}\n' "$3"
    exit 0
    ;;
  404)
    printf 'handle request failed (404): not found\n' >&2
    exit 1
    ;;
  403)
    printf 'handle request failed (403): forbidden\n' >&2
    exit 1
    ;;
  unknown)
    printf 'Error: unknown command "handle" for "sharkfin"\n' >&2
    exit 1
    ;;
esac
`
	if err := os.WriteFile(stub, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	var logs []string
	logf := func(format string, args ...any) { logs = append(logs, fmt.Sprintf(format, args...)) }

	setMode := func(m string) {
		if err := os.WriteFile(filepath.Join(dir, "mode"), []byte(m), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	setMode("ok")
	if !ClaimHandle(context.Background(), stub, "adjutant", logf) {
		t.Fatal("expected ClaimHandle=true on exit 0")
	}

	for _, mode := range []string{"404", "403", "unknown"} {
		setMode(mode)
		if ClaimHandle(context.Background(), stub, "adjutant", logf) {
			t.Fatalf("expected ClaimHandle=false for mode=%s", mode)
		}
	}

	ClaimHandle(context.Background(), stub, "", logf)

	raw, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 4 {
		t.Fatalf("expected 4 invocations, got %d (%q)", len(lines), string(raw))
	}
	for i, line := range lines {
		if line != "handle claim adjutant --format json" {
			t.Fatalf("unexpected CLI invocation %d: %q", i, line)
		}
	}
}
