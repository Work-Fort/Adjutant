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
		{name: "simple project claude", agentName: "agent-sharkfin-claude", want: "sharkfin"},
		{name: "simple project antigravity", agentName: "agent-adjutant-antigravity", want: "adjutant"},
		{name: "hyphenated project", agentName: "agent-kazatronics-showrunner-claude", want: "kazatronics-showrunner"},
		{name: "role suffix skipped", agentName: "agent-kazatronics-showrunner-claude-editor", want: ""},
		{name: "standalone non-agent", agentName: "adjutant-acp", want: ""},
		{name: "missing project prefix", agentName: "agent-claude", want: ""},
		{name: "unknown runtime", agentName: "agent-foo-bar", want: ""},
		{name: "override replaces derived", agentName: "agent-kazatronics-showrunner-claude-editor", override: "editor", overrideSet: true, want: "editor"},
		{name: "explicit empty override skips", agentName: "agent-sharkfin-claude", override: "", overrideSet: true, want: ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := ResolveHandle(tc.agentName, tc.override, tc.overrideSet); got != tc.want {
				t.Fatalf("ResolveHandle(%q, %q, %v) = %q, want %q", tc.agentName, tc.override, tc.overrideSet, got, tc.want)
			}
		})
	}
}

func TestClaimAndReleaseHandleCLI(t *testing.T) {
	dir := t.TempDir()
	logFile := filepath.Join(dir, "invocations.log")
	stub := filepath.Join(dir, "sharkfin")
	script := `#!/bin/sh
printf '%s\n' "$*" >> "` + logFile + `"
case "${MODE:-ok}" in
  ok)
    printf '{"slug":"%s","holder":"agent-adjutant-claude","changed":true}\n' "$3"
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

	t.Setenv("MODE", "ok")
	if !ClaimHandle(context.Background(), stub, "adjutant", logf) {
		t.Fatal("expected ClaimHandle=true on exit 0")
	}
	ReleaseHandle(stub, "adjutant", logf)

	for _, mode := range []string{"404", "403", "unknown"} {
		t.Setenv("MODE", mode)
		if ClaimHandle(context.Background(), stub, "adjutant", logf) {
			t.Fatalf("expected ClaimHandle=false for mode=%s", mode)
		}
		ReleaseHandle(stub, "adjutant", logf)
	}

	// Empty handle is a clean no-op without invoking binary.
	ClaimHandle(context.Background(), stub, "", logf)
	ReleaseHandle(stub, "", logf)

	raw, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 8 {
		t.Fatalf("expected 8 invocations, got %d (%q)", len(lines), string(raw))
	}
	if lines[0] != "handle claim adjutant --format json" || lines[1] != "handle release adjutant --format json" {
		t.Fatalf("unexpected CLI invocations: %v", lines[:2])
	}
}
