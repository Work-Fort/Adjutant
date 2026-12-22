// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Work-Fort/Adjutant/native/internal/config"
	"github.com/Work-Fort/Adjutant/native/internal/watch"
)

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// bashToolCall answers with a call of the bash tool.
func bashToolCall(w http.ResponseWriter, command string) {
	args, _ := json.Marshal(map[string]string{"command": command})
	call, _ := json.Marshal(string(args))
	w.Header().Set(answeredHeader, "1")
	_, _ = fmt.Fprintf(w, `{"choices":[{"message":{"role":"assistant","tool_calls":[{"id":"c1","type":"function","function":{"name":"bash","arguments":%s}}]}}]}`, call)
}

// A worker cannot publish metadata on its shared Sharkfin identity, so its
// bash commands get a file with it, which the Sharkfin CLI puts on each message.
func TestWorkerExportsSenderMetadataFile(t *testing.T) {
	var out string
	w, code, _, logs := runItemWorker(t, nil, func(n int, setStep func(string), rw http.ResponseWriter, _ *http.Request) {
		switch n {
		case 1:
			out = filepath.Join(filepath.Dir(os.Getenv("ADJUTANT_STATE_DIR")), "meta.out")
			bashToolCall(rw, `{ printf '%s\n' "$SHARKFIN_SENDER_METADATA_FILE"; cat "$SHARKFIN_SENDER_METADATA_FILE"; } > `+shellQuote(out))
		case 2:
			setStep("stp_df_local_review")
		}
	})
	if code != 0 || !strings.Contains(lastLine(logs), handedIn) {
		t.Fatalf("exit code %d after %d turns; log:\n%s", code, len(w.prompts), logs)
	}
	path, body, _ := strings.Cut(readFile(t, out), "\n")
	if want := filepath.Join(w.dir, "state", watch.SenderMetadataFile); path != want {
		t.Errorf("%s = %q, want %q", watch.SenderMetadataEnv, path, want)
	}
	var m map[string]string
	if err := json.Unmarshal([]byte(body), &m); err != nil {
		t.Fatalf("%v in %q", err, body)
	}
	if m["runtime"] != "adjutant-native" || m["model"] != "m" || m["requested_model"] != "m" || m["provider"] == "" || m["harness"] == "" || m["label"] != m["harness"]+" · m" {
		t.Errorf("metadata %v", m)
	}
	allowed := map[string]bool{"runtime": true, "harness": true, "harness_version": true, "model": true, "requested_model": true, "provider": true, "adjutant_version": true, "label": true, "account": true}
	for key, value := range m {
		if value == "" || !allowed[key] {
			t.Errorf("empty %s", key)
		}
	}
	if _, ok := m["harness_version"]; ok {
		t.Errorf("harness_version %v", m)
	}
	if strings.Contains(body, "null") {
		t.Errorf("null in %s", body)
	}
}

// Persistent agents (Leads) also get the sender metadata file: Sharkfin does
// not copy presence into a message's account. It holds the current snapshot
// and follows a profile reload before the next turn.
func TestDaemonExportsSenderMetadataFile(t *testing.T) {
	t.Setenv(watch.SenderMetadataEnv, "")
	_ = os.Unsetenv(watch.SenderMetadataEnv)
	h, hive, _ := profileDaemon(t, nativeAccountProfile(5, "claude-work", "gpt-5.5", "key"))
	h.start()
	h.waitFor("the boot report", func() bool { return hive.reported() == "5" })
	path := filepath.Join(h.state, watch.SenderMetadataFile)
	snapshot := func() map[string]string {
		t.Helper()
		var m map[string]string
		if err := json.Unmarshal([]byte(readFile(t, path)), &m); err != nil {
			t.Fatal(err)
		}
		return m
	}
	h.deliver("1.msg", "first message")
	h.waitPrompts(1)
	if m := snapshot(); m["account"] != "claude-work" || m["profile_revision"] != "5" || m["model"] != "gpt-5.5" {
		t.Fatalf("first: %v", m)
	}
	hive.setProfile(nativeAccountProfile(6, "claude-personal", "m2", "key2"))
	h.deliver("2.msg", "second message")
	h.waitPrompts(2)
	if m := snapshot(); m["account"] != "claude-personal" || m["profile_revision"] != "6" || m["model"] != "m2" {
		t.Fatalf("after reload: %v", m)
	}
}

// The account in use: the applied profile's (for a worker the dispatch
// profile, which replaces the Hive one), then its Allot account, then
// ALLOT_ACCOUNT. The revision only of a Hive profile, never "0".
func TestMetadataIdentity(t *testing.T) {
	env := func(allot string) func(string) string {
		return func(k string) string {
			if k == "ALLOT_ACCOUNT" {
				return allot
			}
			return ""
		}
	}
	for _, c := range []struct {
		name     string
		cfg      config.Config
		allot    string
		account  string
		revision int64
	}{
		{"hive profile", config.Config{Account: "claude-work", ProfileRevision: 13}, "allot-x", "claude-work", 13},
		{"dispatch account wins, no revision", config.Config{Dispatched: true, Account: "claude-personal", ProfileRevision: 13}, "allot-x", "claude-personal", 0},
		{"dispatch without account: Allot slug", config.Config{Dispatched: true, AllotAccount: "allot-y"}, "allot-x", "allot-y", 0},
		{"dispatch without account: ALLOT_ACCOUNT", config.Config{Dispatched: true}, "allot-x", "allot-x", 0},
		{"unknown", config.Config{}, "", "", 0},
	} {
		account, revision := metadataIdentity(c.cfg, env(c.allot))
		if account != c.account || revision != c.revision {
			t.Errorf("%s: %q %d, want %q %d", c.name, account, revision, c.account, c.revision)
		}
	}
}

// FLOW_HOLD_TARGET is read once at startup and put on the snapshot as
// hold_target; an invalid one is left out.
func TestWorkerSenderMetadataHoldTarget(t *testing.T) {
	for target, want := range map[string]string{"worker:wkr_wi_1": "worker:wkr_wi_1", "worker:a:b": "", "": ""} {
		var out string
		w, code, _, logs := runItemWorker(t, map[string]string{"FLOW_HOLD_TARGET": target}, func(n int, setStep func(string), rw http.ResponseWriter, _ *http.Request) {
			switch n {
			case 1:
				out = filepath.Join(filepath.Dir(os.Getenv("ADJUTANT_STATE_DIR")), "meta.out")
				bashToolCall(rw, `cat "$SHARKFIN_SENDER_METADATA_FILE" > `+shellQuote(out))
			case 2:
				setStep("stp_df_local_review")
			}
		})
		if code != 0 || !strings.Contains(lastLine(logs), handedIn) {
			t.Fatalf("%q: exit code %d after %d turns; log:\n%s", target, code, len(w.prompts), logs)
		}
		var m map[string]string
		if err := json.Unmarshal([]byte(readFile(t, out)), &m); err != nil {
			t.Fatal(err)
		}
		if got, ok := m["hold_target"]; got != want || ok != (want != "") || m["runtime"] != "adjutant-native" {
			t.Errorf("%q: metadata %v, want hold_target %q", target, m, want)
		}
	}
}

func TestReadHoldTarget(t *testing.T) {
	for in, want := range map[string]string{"worker:wkr_wi_1": "worker:wkr_wi_1", "agent:adjutant-lead": "agent:adjutant-lead", "": "", "agent:*": "", "spawn:x": ""} {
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
	if got := runnerMetadata().HoldTarget; got != "agent:adjutant-lead" {
		t.Errorf("runner: %q", got)
	}
	if got := modelMetadata(config.Config{}, "m").HoldTarget; got != "agent:adjutant-lead" {
		t.Errorf("model: %q", got)
	}
}
