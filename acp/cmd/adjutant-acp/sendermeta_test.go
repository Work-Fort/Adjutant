// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Work-Fort/Adjutant/acp/internal/watch"
)

// A worker cannot publish metadata on its shared Sharkfin identity, so it
// writes the resolved metadata of the session to the file that the Sharkfin
// CLI puts on each message, before each turn.
func TestWorkerWritesSenderMetadataFile(t *testing.T) {
	h := newWorkerHarness(t, "meta", map[string]string{"ADJUTANT_PROVIDER": "anthropic"})
	path := filepath.Join(h.root, "state", watch.SenderMetadataFile)
	// What an earlier run in the same state directory left there.
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"model":"stale"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if code := runWithArgs(t, "--work-item", "wi_e2e"); code != 0 {
		t.Fatalf("exit code %d, want 0", code)
	}
	h.assertNoSharkfin(t) // no "sharkfin metadata set"

	lines := strings.Split(strings.TrimSpace(readLog(t, h.promptLog+".meta")), "\n")
	if len(lines) != 4 {
		t.Fatalf("meta log %q", lines)
	}
	if want := "init " + path + " missing"; lines[0] != want {
		t.Errorf("at initialize %q, want %q", lines[0], want)
	}
	for i, model := range []string{"opus-y", "claude-sonnet-5-5", "fallback"} {
		fields := strings.SplitN(lines[i+1], " ", 3)
		if len(fields) != 3 || fields[1] != path {
			t.Fatalf("prompt %d: %q", i+1, lines[i+1])
		}
		var m map[string]string
		if err := json.Unmarshal([]byte(fields[2]), &m); err != nil {
			t.Fatalf("prompt %d: %v in %q", i+1, err, fields[2])
		}
		want := map[string]string{
			"runtime":          "adjutant-acp",
			"harness":          "claude-agent-acp",
			"harness_version":  "1.2.3",
			"model":            model,
			"provider":         "anthropic",
			"adjutant_version": m["adjutant_version"],
			"label":            "claude-agent-acp · " + model,
		}
		if i == 1 {
			want["resolved_model"] = model
		}
		if m["adjutant_version"] == "" {
			delete(want, "adjutant_version")
		}
		if len(m) != len(want) {
			t.Errorf("prompt %d: %v", i+1, m)
		}
		for k, v := range want {
			if m[k] != v {
				t.Errorf("prompt %d: %s = %q, want %q", i+1, k, m[k], v)
			}
		}
	}
}

// Persistent agents publish with "sharkfin metadata set" and do not get the file.
func TestDaemonHasNoSenderMetadataFile(t *testing.T) {
	t.Setenv(watch.SenderMetadataEnv, "")
	_ = os.Unsetenv(watch.SenderMetadataEnv)
	d := newProfileDaemon(t, claudeProfile("opus-y", "claude", 4), nil)
	d.start()
	d.waitMetadata("claude-agent-acp 1.2.3 opus-y anthropic")
	d.requireNoEnv("fake-acp", watch.SenderMetadataEnv)
}

func TestSenderEmptyAckThenReport(t *testing.T) {
	const request = "claude-fable-5-2"
	h, _ := dispatchWorker(t, "meta", strings.Replace(dispatchB, "opus-b", request, 1), nil)
	if code := runWithArgs(t, "--work-item", "wi_e2e"); code != 0 {
		t.Fatal(code)
	}
	lines := strings.Split(strings.TrimSpace(readLog(t, h.promptLog+".meta")), "\n")
	if len(lines) != 4 {
		t.Fatal(lines)
	}
	snapshot := func(line string) map[string]string {
		t.Helper()
		fields := strings.SplitN(line, " ", 3)
		if len(fields) != 3 {
			t.Fatal(line)
		}
		var m map[string]string
		if err := json.Unmarshal([]byte(fields[2]), &m); err != nil {
			t.Fatal(err)
		}
		if m["requested_model"] != request {
			t.Fatal(m)
		}
		return m
	}
	first := snapshot(lines[1])
	_, model := first["model"]
	_, resolved := first["resolved_model"]
	if model || resolved || first["label"] != first["harness"] {
		t.Error(first)
	}
	mid := snapshot(lines[2])
	if mid["model"] != "claude-sonnet-5-5" || mid["resolved_model"] != mid["model"] {
		t.Error(mid)
	}
}
