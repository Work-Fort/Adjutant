// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Work-Fort/Adjutant/acp/internal/config"
)

// metadata returns the metadata published to Sharkfin, as
// "harness harness_version model provider" with "-" for removed keys.
func (h *daemonHarness) metadata() []string {
	h.t.Helper()
	var out []string
	for _, line := range strings.Split(strings.TrimSpace(readFile(h.t, h.stateLog+".metadata")), "\n") {
		if line == "" {
			continue
		}
		var m map[string]*string
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			h.t.Fatalf("%v in %q", err, line)
		}
		if len(m) != 12 || m["runtime"] == nil || *m["runtime"] != "adjutant-acp" {
			h.t.Fatalf("metadata %s", line)
		}
		var values []string
		for _, key := range []string{"harness", "harness_version", "model", "provider"} {
			if m[key] == nil {
				values = append(values, "-")
			} else {
				values = append(values, *m[key])
			}
		}
		out = append(out, strings.Join(values, " "))
	}
	return out
}

// metadataAccounts returns the account of each published update, "-" for null.
func (h *daemonHarness) metadataAccounts() []string {
	h.t.Helper()
	var out []string
	for _, line := range strings.Split(strings.TrimSpace(readFile(h.t, h.stateLog+".metadata")), "\n") {
		if line == "" {
			continue
		}
		var m map[string]*string
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			h.t.Fatalf("%v in %q", err, line)
		}
		v, ok := m["account"]
		switch {
		case !ok:
			h.t.Fatalf("no account key in %s", line) // null clears a stale one
		case v == nil:
			out = append(out, "-")
		default:
			out = append(out, *v)
		}
	}
	return out
}

func (h *daemonHarness) waitMetadata(want ...string) {
	h.t.Helper()
	h.waitFor("metadata "+strings.Join(want, ", "), func() bool {
		return strings.Join(h.metadata(), ", ") == strings.Join(want, ", ")
	})
}

const noSession = "- - - -"

// The profile names the model "Gemini X"; the agent calls it gemini-x.
func TestMetadataIsWhatTheAgentConfirmed(t *testing.T) {
	d := newProfileDaemon(t, agyProfile("gemini", 2), map[string]string{"ADJUTANT_PROVIDER": "anthropic"})
	d.write("auth/gemini/antigravity-oauth-token", "SHARED-TOKEN-gemini")
	d.start()
	d.waitMetadata("agy 1.2.3 gemini-x google")
	if got := strings.Join(d.metadataAccounts(), ","); got != "google-work" {
		t.Errorf("accounts %s", got)
	}
	// The account name is published; its credential ref and token are not.
	raw := readFile(t, d.stateLog+".metadata")
	for _, private := range []string{`"gemini"`, "SHARED"} {
		if strings.Contains(raw, private) {
			t.Errorf("published %s: %s", private, raw)
		}
	}
}

func TestMetadataWithoutProfile(t *testing.T) {
	d := newProfileDaemon(t, "null", map[string]string{"ADJUTANT_ACP_MODE": "claude"})
	d.start()
	d.waitMetadata("claude-agent-acp 1.2.3 default anthropic")
	if got := strings.Join(d.metadataAccounts(), ","); got != "-" {
		t.Errorf("unknown account published as %s", got)
	}
}

// An account switch (Hive auto_switch or a profile edit) restarts the session;
// the account is updated before the next turn, and older updates keep theirs.
func TestMetadataFollowsAccountSwitch(t *testing.T) {
	d := newProfileDaemon(t, claudeProfile("opus-y", "claude", 4), nil)
	d.start()
	d.waitReady(4)
	d.turn("first")
	d.waitFor("turn", func() bool { return d.turnsDone() == 1 })
	snapshot := readFile(t, d.stateLog+".metadata")
	if got := strings.Join(d.metadataAccounts(), ","); got != "claude-personal" {
		t.Fatalf("accounts %s", got)
	}
	d.hive.set(strings.Replace(claudeProfile("opus-y", "claude", 5), `"claude-personal"`, `"claude-work"`, 1))
	d.turn("second")
	d.waitFor("turn", func() bool { return d.turnsDone() == 2 })
	after := readFile(t, d.stateLog+".metadata")
	if !strings.HasPrefix(after, snapshot) {
		t.Fatalf("older updates changed:\n%s\n%s", snapshot, after)
	}
	accounts := d.metadataAccounts()
	if got := accounts[len(accounts)-1]; got != "claude-work" {
		t.Fatalf("accounts %v", accounts)
	}
	for _, a := range accounts[1:] {
		if a == "claude-personal" {
			t.Fatalf("stale account after the switch: %v", accounts)
		}
	}
}

// A model that the agent changed during a turn is published without waiting for
// another turn. Turns without a change publish nothing.
func TestMetadataFollowsModelChange(t *testing.T) {
	d := newProfileDaemon(t, claudeProfile("opus-y", "claude", 4), nil)
	d.start()
	d.waitMetadata("claude-agent-acp 1.2.3 opus-y anthropic")
	turn := func(name string, n int) {
		d.deliver(name, "hello")
		d.waitFor("turn", func() bool { return d.turnsDone() == n })
	}
	turn("1.msg", 1)
	d.write("update", `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s","update":{"sessionUpdate":"config_option_update","configOptions":[{"id":"model","currentValue":"fallback"}]}}}`+"\n")
	turn("2.msg", 2)
	raw := readFile(t, d.stateLog+".metadata")
	if !strings.Contains(raw, `"requested_model":"opus-y","resolved_model":null`) {
		t.Fatal(raw)
	}
	d.waitMetadata("claude-agent-acp 1.2.3 opus-y anthropic", "claude-agent-acp 1.2.3 fallback anthropic")
}

// The model of a profile that cannot be used is never shown, and what an
// earlier run published is removed.
func TestMetadataWithUnusableProfile(t *testing.T) {
	for _, model := range []string{"bad-model", "m"} {
		ref := map[string]string{"bad-model": "claude", "m": "nope"}[model]
		d := newProfileDaemon(t, claudeProfile(model, ref, 5), nil)
		d.start()
		d.waitFor("error", func() bool { return d.status().Error != "" })
		d.waitMetadata(noSession)
		d.hive.set(claudeProfile("opus-y", "claude", 6))
		d.waitReady(6)
		d.waitMetadata(noSession, "claude-agent-acp 1.2.3 opus-y anthropic")
		d.sigterm(5 * time.Second)
	}
}

func TestMetadataFailureIsRetriedBeforeTheNextTurn(t *testing.T) {
	d := newProfileDaemon(t, claudeProfile("opus-y", "claude", 4), nil)
	fail := d.stateLog + ".fail"
	if err := os.WriteFile(fail, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	const want = "claude-agent-acp 1.2.3 opus-y anthropic"
	d.start()
	d.waitMetadata(want)
	d.waitFor("warning", func() bool { return strings.Contains(d.logs.String(), "publishing the agent metadata failed") })
	if err := os.Remove(fail); err != nil {
		t.Fatal(err)
	}
	d.deliver("1.msg", "hello")
	d.waitPrompts(1)
	d.waitMetadata(want, want)
}

func TestMetadataDowngradeAndReselection(t *testing.T) {
	d := newProfileDaemon(t, claudeProfile("claude-fable-5-2", "claude", 4), nil)
	d.start()
	d.waitReady(4)
	d.write("update", `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s","update":{"sessionUpdate":"config_option_update","configOptions":[{"id":"model","currentValue":"claude-sonnet-5-5"}]}}}`+"\n")
	d.turn("first")
	d.waitFor("fallback", func() bool { return d.turnsDone() == 1 })
	snapshot := readFile(t, d.stateLog+".metadata")
	if !strings.Contains(snapshot, `"requested_model":"claude-fable-5-2","resolved_model":"claude-sonnet-5-5"`) {
		t.Fatal(snapshot)
	}
	d.write("update", "")
	d.hive.set(claudeProfile("opus", "claude", 5))
	d.turn("second")
	after := readFile(t, d.stateLog+".metadata")
	if !strings.HasPrefix(after, snapshot) || !strings.Contains(strings.TrimPrefix(after, snapshot), `"requested_model":"opus","resolved_model":null`) {
		t.Fatal(after)
	}
}

func TestMetadataEmptyAckThenReport(t *testing.T) {
	d := newProfileDaemon(t, claudeProfile("claude-fable-5-2", "claude", 4), nil)
	d.write("empty-ack", "")
	d.start()
	d.waitReady(4)
	d.write("update", `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s","update":{"sessionUpdate":"config_option_update","configOptions":[{"id":"model","currentValue":"claude-sonnet-5-5"}]}}}`+"\n")
	d.turn("first")
	d.waitFor("report", func() bool { return d.turnsDone() == 1 })
	raw := readFile(t, d.stateLog+".metadata")
	first, second, _ := strings.Cut(raw, "\n")
	if !strings.Contains(first, `"label":"claude-agent-acp","model":null`) || !strings.Contains(first, `"requested_model":"claude-fable-5-2","resolved_model":null`) {
		t.Error(first)
	}
	if !strings.Contains(second, `"model":"claude-sonnet-5-5"`) || !strings.Contains(second, `"requested_model":"claude-fable-5-2","resolved_model":"claude-sonnet-5-5"`) {
		t.Fatal(raw)
	}
}

// The account in use: the applied profile's (for a worker the dispatch
// profile, which replaces the Hive one), then its Allot account, then
// ALLOT_ACCOUNT. The revision only of a Hive profile, never "0".
func TestSessionIdentity(t *testing.T) {
	env := func(allot string) func(string) string {
		return func(k string) string {
			if k == "ALLOT_ACCOUNT" {
				return allot
			}
			return ""
		}
	}
	hiveProfile := config.Config{FromProfile: true, Account: "claude-work", ProfileRevision: 13}
	for _, c := range []struct {
		name  string
		cfg   config.Config
		allot string
		want  profileIdentity
	}{
		{"hive profile", hiveProfile, "allot-x", profileIdentity{"claude-work", 13}},
		{"dispatch account wins, no revision", config.Config{FromProfile: true, Dispatched: true, Account: "claude-personal", ProfileRevision: 13}, "allot-x", profileIdentity{"claude-personal", 0}},
		{"dispatch without account: Allot slug", config.Config{FromProfile: true, Dispatched: true, AllotAccount: "allot-y"}, "allot-x", profileIdentity{"allot-y", 0}},
		{"dispatch without account: ALLOT_ACCOUNT", config.Config{FromProfile: true, Dispatched: true}, "allot-x", profileIdentity{"allot-x", 0}},
		{"unknown", config.Config{}, "", profileIdentity{}},
		{"env config has no revision", config.Config{ProfileRevision: 7}, "", profileIdentity{}},
	} {
		if got := sessionIdentity(c.cfg, env(c.allot)); got != c.want {
			t.Errorf("%s: %+v, want %+v", c.name, got, c.want)
		}
	}
}

// A persistent agent publishes its hold target in presence next to the
// account; an invalid one is cleared with null.
func TestMetadataHoldTargetInPresence(t *testing.T) {
	for target, want := range map[string]string{"agent:adjutant-lead": "agent:adjutant-lead", "agent:a:b": "", "": ""} {
		t.Run(target, func(t *testing.T) {
			d := newProfileDaemon(t, "null", map[string]string{"ADJUTANT_ACP_MODE": "claude", "FLOW_HOLD_TARGET": target})
			d.start()
			d.waitMetadata("claude-agent-acp 1.2.3 default anthropic")
			for _, line := range strings.Split(strings.TrimSpace(readFile(t, d.stateLog+".metadata")), "\n") {
				var m map[string]*string
				if err := json.Unmarshal([]byte(line), &m); err != nil {
					t.Fatalf("%v in %q", err, line)
				}
				v, ok := m["hold_target"]
				if !ok || (want == "" && v != nil) || (want != "" && (v == nil || *v != want)) {
					t.Errorf("%q: %s", target, line)
				}
			}
		})
	}
}
