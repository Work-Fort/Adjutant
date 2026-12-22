// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Work-Fort/Adjutant/acp/internal/config"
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

// Persistent agents (Leads) also get the sender metadata file: Sharkfin does
// not copy presence into a message's account. It holds the snapshot of the
// current session and follows a profile reload before the next turn.
func TestDaemonExportsSenderMetadataFile(t *testing.T) {
	t.Setenv(watch.SenderMetadataEnv, "")
	_ = os.Unsetenv(watch.SenderMetadataEnv)
	t.Setenv("ALLOT_ACCOUNT", "")
	d := newProfileDaemon(t, claudeProfile("opus-y", "claude", 4), nil)
	d.start()
	d.waitReady(4)
	var path string
	for _, line := range strings.Split(d.file("fake-acp.env"), "\n") {
		if v, ok := strings.CutPrefix(line, watch.SenderMetadataEnv+"="); ok {
			path = v
		}
	}
	if path == "" {
		t.Fatalf("the agent has no %s", watch.SenderMetadataEnv)
	}
	snapshot := func() map[string]string {
		t.Helper()
		var m map[string]string
		if err := json.Unmarshal([]byte(readLog(t, path)), &m); err != nil {
			t.Fatal(err)
		}
		return m
	}
	d.turn("first")
	d.waitFor("turn", func() bool { return d.turnsDone() == 1 })
	if m := snapshot(); m["account"] != "claude-personal" || m["profile_revision"] != "4" || m["model"] != "opus-y" {
		t.Fatalf("first: %v", m)
	}
	d.hive.set(strings.Replace(claudeProfile("opus-y", "claude", 5), `"claude-personal"`, `"claude-work"`, 1))
	d.turn("second")
	d.waitFor("turn", func() bool { return d.turnsDone() == 2 })
	if m := snapshot(); m["account"] != "claude-work" || m["profile_revision"] != "5" {
		t.Fatalf("after reload: %v", m)
	}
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

// A worker started on a Flow dispatch profile names that profile's account on
// each message it sends.
func TestWorkerSenderMetadataNamesDispatchAccount(t *testing.T) {
	share := filepath.Join(t.TempDir(), "auth")
	if err := os.MkdirAll(filepath.Join(share, "claude"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(share, "claude", ".credentials.json"), []byte(`{"token":"t"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ADJUTANT_AUTH_SHARE_DIR", share)
	h := newWorkerHarness(t, "meta", map[string]string{
		"ADJUTANT_PROVIDER":       "anthropic",
		config.DispatchProfileEnv: `{"account":"claude-work","runtime":"adjutant-acp","harness":"claude-agent-acp","provider":"anthropic","model":"opus-y","credential_ref":"claude"}`,
	})
	if code := runWithArgs(t, "--work-item", "wi_e2e"); code != 0 {
		t.Fatalf("exit code %d, want 0", code)
	}
	lines := strings.Split(strings.TrimSpace(readLog(t, h.promptLog+".meta")), "\n")
	if len(lines) < 2 {
		t.Fatalf("meta log %q", lines)
	}
	for i, line := range lines[1:] {
		fields := strings.SplitN(line, " ", 3)
		var m map[string]string
		if len(fields) != 3 || json.Unmarshal([]byte(fields[2]), &m) != nil {
			t.Fatalf("prompt %d: %q", i+1, line)
		}
		if m["account"] != "claude-work" {
			t.Errorf("prompt %d: account %q in %v", i+1, m["account"], m)
		}
	}
}

// FLOW_HOLD_TARGET is read once at startup and put on every snapshot as
// hold_target; an invalid one is left out.
func TestWorkerSenderMetadataHoldTarget(t *testing.T) {
	for target, want := range map[string]string{"worker:wkr_wi_e2e": "worker:wkr_wi_e2e", "worker:*": "", "": ""} {
		h := newWorkerHarness(t, "meta", map[string]string{"ADJUTANT_PROVIDER": "anthropic", "FLOW_HOLD_TARGET": target})
		path := filepath.Join(h.root, "state", watch.SenderMetadataFile)
		if code := runWithArgs(t, "--work-item", "wi_e2e"); code != 0 {
			t.Fatalf("%q: exit code %d, want 0", target, code)
		}
		lines := strings.Split(strings.TrimSpace(readLog(t, h.promptLog+".meta")), "\n")
		if len(lines) < 2 {
			t.Fatalf("%q: meta log %q", target, lines)
		}
		for _, line := range lines[1:] {
			fields := strings.SplitN(line, " ", 3)
			if len(fields) != 3 || fields[1] != path {
				t.Fatalf("%q: %q", target, line)
			}
			var m map[string]string
			if err := json.Unmarshal([]byte(fields[2]), &m); err != nil {
				t.Fatalf("%q: %v in %q", target, err, fields[2])
			}
			if got, ok := m["hold_target"]; got != want || ok != (want != "") {
				t.Errorf("%q: hold_target %q (present %v), want %q", target, got, ok, want)
			}
		}
	}
}

func TestReadHoldTarget(t *testing.T) {
	for in, want := range map[string]string{"worker:wkr_wi_1": "worker:wkr_wi_1", "agent:adjutant-lead": "agent:adjutant-lead", "": "", "worker:a:b": "", "vm:x": ""} {
		if got := readHoldTarget(func(k string) string {
			if k == "FLOW_HOLD_TARGET" {
				return in
			}
			return ""
		}); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
	old := holdTarget
	t.Cleanup(func() { holdTarget = old })
	holdTarget = "agent:adjutant-lead"
	if got := agentMetadata(nil, "", "", profileIdentity{}).HoldTarget; got != "agent:adjutant-lead" {
		t.Errorf("without a session: %q", got)
	}
}
