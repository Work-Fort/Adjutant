// SPDX-License-Identifier: Apache-2.0

package watch

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func decodeMetadata(t *testing.T, raw string) map[string]*string {
	t.Helper()
	var out map[string]*string
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		t.Fatalf("%v in %s", err, raw)
	}
	if len(raw) > maxMetadataTotal {
		t.Errorf("%d bytes", len(raw))
	}
	for key, value := range out {
		if value != nil && ((len(*value) > maxMetadataValue && key != "hold_target") || !utf8.ValidString(*value) || *value == "") {
			t.Errorf("%s = %q", key, *value)
		}
	}
	return out
}

func TestMetadataJSON(t *testing.T) {
	full := Metadata{Runtime: "r", Harness: "h", HarnessVersion: "1", Model: "m<1>", Provider: "p", AdjutantVersion: "v1"}
	if got, want := full.json(), `{"account":null,"adjutant_version":"v1","harness":"h","harness_version":"1","hold_target":null,"label":"h · m<1>","model":"m<1>","profile_revision":null,"provider":"p","requested_model":null,"resolved_model":null,"runtime":"r"}`; got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
	// Unknown values are removed, not left as they were.
	if got, want := (Metadata{Runtime: "r"}).json(), `{"account":null,"adjutant_version":null,"harness":null,"harness_version":null,"hold_target":null,"label":null,"model":null,"profile_revision":null,"provider":null,"requested_model":null,"resolved_model":null,"runtime":"r"}`; got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
	// A URL could name a host.
	if got := (Metadata{Harness: "h", Model: "http://llm.internal/m"}).json(); strings.Contains(got, "internal") || !strings.Contains(got, `"label":"h"`) {
		t.Errorf("got %s", got)
	}
}

func TestMetadataLimits(t *testing.T) {
	for offset := range 4 { // a cut at every position within a character
		model := strings.Repeat("x", offset) + strings.Repeat("🦈", 100)
		got := decodeMetadata(t, Metadata{Harness: "h", Model: model}.json())
		for key, whole := range map[string]string{"model": model, "label": "h · " + model} {
			value := got[key]
			if value == nil || !strings.HasSuffix(*value, "…") || !strings.HasPrefix(whole, strings.TrimSuffix(*value, "…")) || len(*value) < maxMetadataValue-3 {
				t.Errorf("%s = %v", key, value)
			}
		}
	}
	if got := decodeMetadata(t, Metadata{Model: strings.Repeat("x", 128)}.json()); *got["model"] != strings.Repeat("x", 128) {
		t.Errorf("a value of 128 bytes was changed: %q", *got["model"])
	}
	for _, char := range []string{`"`, "\x01", " ", "\xff", "é"} {
		long := "a" + strings.Repeat(char, 300) + "a"
		got := decodeMetadata(t, Metadata{Runtime: "adjutant-native", Provider: "openai-compatible", Harness: long, HarnessVersion: long, Model: long, RequestedModel: long, ResolvedModel: long, AdjutantVersion: long}.json())
		if got["model"] == nil || got["harness"] == nil || len(got) != 12 {
			t.Errorf("%q: %v", char, got)
		}
	}
}

type metadataHarness struct {
	*stateHarness
	p    *MetadataPublisher
	logs []string
}

func newMetadataHarness(t *testing.T) *metadataHarness {
	t.Helper()
	h := &metadataHarness{stateHarness: &stateHarness{t: t, dir: t.TempDir()}}
	bin := filepath.Join(h.dir, "sharkfin")
	if err := os.WriteFile(bin, []byte(strings.Replace(fakeStateCLI, `"set-state"`, `"metadata"`, 1)), 0o755); err != nil {
		t.Fatal(err)
	}
	h.p = &MetadataPublisher{SharkfinBin: bin, Logf: func(format string, args ...any) {
		h.logs = append(h.logs, fmt.Sprintf(format, args...))
	}}
	return h
}

func (h *metadataHarness) require(calls, logs int) {
	h.t.Helper()
	data, _ := os.ReadFile(filepath.Join(h.dir, "started"))
	if got := strings.Count(string(data), "\n"); got != calls || len(h.logs) != logs {
		h.t.Fatalf("%d calls, want %d; %d logs, want %d: %q", got, calls, len(h.logs), logs, h.logs)
	}
}

func TestPublishOnlyChanges(t *testing.T) {
	h := newMetadataHarness(t)
	a, b := Metadata{Runtime: "r", Model: "a"}, Metadata{Runtime: "r", Model: "b"}
	h.p.Publish(t.Context(), a)
	h.p.Publish(t.Context(), a)
	h.require(1, 0)
	h.wait("calls", "metadata set --json "+a.json())
	h.p.Publish(t.Context(), b)
	h.p.Publish(t.Context(), a)
	h.require(3, 0)

	var none *MetadataPublisher
	none.Publish(t.Context(), a)
}

func TestPublishRetriesAfterFailure(t *testing.T) {
	for _, mode := range []string{"fail", "expired"} {
		t.Run(mode, func(t *testing.T) { testPublishRetriesAfterFailure(t, mode) })
	}
}

func testPublishRetriesAfterFailure(t *testing.T, mode string) {
	h := newMetadataHarness(t)
	a, b := Metadata{Model: "a"}, Metadata{Model: "b"}
	h.p.Publish(t.Context(), a)
	h.mode(mode)
	h.p.Publish(t.Context(), b)
	h.p.Publish(t.Context(), b)
	h.require(3, 1) // one warning
	h.mode("")
	// The failed call may have arrived, so a is not known to be there.
	h.p.Publish(t.Context(), a)
	h.require(4, 2)
	h.p.Publish(t.Context(), a)
	h.require(4, 2)
}

func TestPublishStopsWhenUnsupported(t *testing.T) {
	t.Setenv("SHARKFIN_IDENTITY", "probe-id")
	for _, mode := range []string{"oldcli", "oldserver", "forbidden"} {
		h := newMetadataHarness(t)
		h.mode(mode)
		h.p.Publish(t.Context(), Metadata{Model: "a"})
		h.p.Publish(t.Context(), Metadata{Model: "b"})
		h.require(1, 1)
		hint := `most likely used identity "probe-id" (SHARKFIN_IDENTITY)`
		if strings.Contains(h.logs[0], hint) != (mode == "forbidden") {
			t.Fatalf("%s: logs %q: identity hint only for a policy refusal", mode, h.logs)
		}
	}
}

func TestPublishIsBounded(t *testing.T) {
	h := newMetadataHarness(t)
	h.mode("hang")
	start := time.Now()
	h.p.Publish(t.Context(), Metadata{Model: "a"})
	if d := time.Since(start); d < 1500*time.Millisecond || d > 4*time.Second {
		t.Fatalf("took %s, want about 2s", d)
	}
	h.require(1, 1)

	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	start = time.Now()
	h.p.Publish(ctx, Metadata{Model: "a"})
	h.p.Publish(ctx, Metadata{Model: "a"})
	if d := time.Since(start); d > 1500*time.Millisecond {
		t.Fatalf("a shutdown waited %s", d)
	}
	h.require(2, 1)
}

func TestModelSnapshots(t *testing.T) {
	const target = "claude-fable-5-2"
	m := Metadata{RequestedModel: target}
	for _, id := range []string{target, "claude-opus-5-5", "claude-sonnet-5-5", "gpt-5.5", "gemini-2.5-pro"} {
		m.Model, m.ResolvedModel = id, VersionedModel(id)
		before := m.SenderJSON()
		for _, alias := range []string{"opus", "sonnet", "fable", "unknown", "claude-opus-latest"} {
			m.Model, m.ResolvedModel = alias, VersionedModel(alias)
			got := decodeSender(t, m.SenderJSON())
			if got["model"] != alias || got["requested_model"] != target || got["resolved_model"] != "" {
				t.Fatal(got)
			}
			if v, ok := decodeMetadata(t, m.json())["resolved_model"]; !ok || v != nil {
				t.Fatal(m.json())
			}
		}
		if got := decodeSender(t, before); got["resolved_model"] != id || got["requested_model"] != target {
			t.Fatal(got)
		}
	}
}

func TestAccountMetadata(t *testing.T) {
	m := Metadata{Runtime: "r", Harness: "h", Model: "claude-opus-5-5", Provider: "anthropic", Account: "claude-work"}
	if got := decodeMetadata(t, m.json())["account"]; got == nil || *got != "claude-work" {
		t.Fatalf("account = %v", got)
	}
	// A switch is published before the next send; the old snapshot is unchanged.
	before := m.SenderJSON()
	m.Account = "claude-personal"
	if got := decodeSender(t, m.SenderJSON())["account"]; got != "claude-personal" {
		t.Fatalf("after switch: %q", got)
	}
	if got := decodeSender(t, before)["account"]; got != "claude-work" {
		t.Fatalf("old snapshot changed: %q", got)
	}
	// Unknown, or anything that is not a plain account name (an email, a
	// token, a URL), is cleared in presence and left out of messages.
	for _, account := range []string{"", "  ", "kaz@example.com", "http://host/x", "sk-ant xyz", "a/b", strings.Repeat("a", maxMetadataValue+1), "-x"} {
		m.Account = account
		if v, ok := decodeMetadata(t, m.json())["account"]; !ok || v != nil {
			t.Errorf("%q: presence %s", account, m.json())
		}
		if _, ok := decodeSender(t, m.SenderJSON())["account"]; ok {
			t.Errorf("%q: sender %s", account, m.SenderJSON())
		}
	}
	for _, account := range []string{"claude-work", "chatgpt_work", "acct.2", " claude-work "} {
		m.Account = account
		if got := decodeSender(t, m.SenderJSON())["account"]; got != strings.TrimSpace(account) {
			t.Errorf("%q: got %q", account, got)
		}
	}
}

// profile_revision is a decimal string; an unknown revision is cleared in
// presence and left out of messages, never "" or "0".
func TestProfileRevisionMetadata(t *testing.T) {
	m := Metadata{Runtime: "r", Account: "claude-work", ProfileRevision: 13}
	if got := decodeMetadata(t, m.json())["profile_revision"]; got == nil || *got != "13" {
		t.Fatalf("presence profile_revision = %v", got)
	}
	if got := decodeSender(t, m.SenderJSON())["profile_revision"]; got != "13" {
		t.Fatalf("sender profile_revision = %q", got)
	}
	if !strings.Contains(m.SenderJSON(), `"profile_revision":"13"`) {
		t.Fatalf("not a string: %s", m.SenderJSON())
	}
	for _, revision := range []int64{0, -1} {
		m.ProfileRevision = revision
		if v, ok := decodeMetadata(t, m.json())["profile_revision"]; !ok || v != nil {
			t.Errorf("%d: presence %s", revision, m.json())
		}
		if _, ok := decodeSender(t, m.SenderJSON())["profile_revision"]; ok {
			t.Errorf("%d: sender %s", revision, m.SenderJSON())
		}
	}
}

// Two workers on one Sharkfin identity each write their own file with their
// own account, and a snapshot written before a later change keeps its
// account: a retry sends what the file had when the message was generated.
func TestSenderFilesPerWorker(t *testing.T) {
	dir := t.TempDir()
	a := &MetadataFile{Path: dir + "/a/" + SenderMetadataFile}
	b := &MetadataFile{Path: dir + "/b/" + SenderMetadataFile}
	a.Write(Metadata{Runtime: "r", Account: "claude-work", ProfileRevision: 3})
	b.Write(Metadata{Runtime: "r", Account: "claude-personal"})
	read := func(f *MetadataFile) map[string]string {
		t.Helper()
		data, err := os.ReadFile(f.Path)
		if err != nil {
			t.Fatal(err)
		}
		return decodeSender(t, strings.TrimSpace(string(data)))
	}
	generated := read(a)
	if generated["account"] != "claude-work" || generated["profile_revision"] != "3" {
		t.Fatalf("a: %v", generated)
	}
	if got := read(b); got["account"] != "claude-personal" || got["profile_revision"] != "" {
		t.Fatalf("b: %v", got)
	}
	// a's account changes between generating a message and its retry.
	a.Write(Metadata{Runtime: "r", Account: "claude-other", ProfileRevision: 4})
	if generated["account"] != "claude-work" || generated["profile_revision"] != "3" {
		t.Fatalf("generated snapshot changed: %v", generated)
	}
	if got := read(a); got["account"] != "claude-other" {
		t.Fatalf("a after change: %v", got)
	}
	if got := read(b); got["account"] != "claude-personal" {
		t.Fatalf("b changed with a: %v", got)
	}
}

// hold_target is Flow's hold target of the run, taken as given only when it
// is <agent|worker>:<id>; anything else is cleared in presence and left out of
// messages, never repaired.
func TestHoldTargetMetadata(t *testing.T) {
	for _, target := range []string{"worker:wkr_wi_1", "agent:adjutant-lead", "agent:a.b_c-D9", "worker:" + strings.Repeat("x", 128)} {
		m := Metadata{Runtime: "r", Account: "claude-work", HoldTarget: target}
		if got := decodeMetadata(t, m.json())["hold_target"]; got == nil || *got != target {
			t.Errorf("%q: presence %s", target, m.json())
		}
		sender := decodeSender(t, m.SenderJSON())
		if sender["hold_target"] != target || sender["account"] != "claude-work" {
			t.Errorf("%q: sender %s", target, m.SenderJSON())
		}
	}
	for _, target := range []string{"", "worker:", "worker:*", "agent:*", "worker:a:b", "agent:x:y", "worker:" + strings.Repeat("x", 129),
		"vm:abc", "attempt:att_1", "spawn:sp_1", "Worker:a", "worker :a", " worker:a", "worker:a ", "worker:a b", "worker:a/b", "worker:é", "worker:a\n", "wkr_wi_1"} {
		m := Metadata{Runtime: "r", HoldTarget: target}
		if v, ok := decodeMetadata(t, m.json())["hold_target"]; !ok || v != nil {
			t.Errorf("%q: presence %s", target, m.json())
		}
		if _, ok := decodeSender(t, m.SenderJSON())["hold_target"]; ok {
			t.Errorf("%q: sender %s", target, m.SenderJSON())
		}
	}
	// Snapshots without a hold target are as before.
	if got, want := (Metadata{Runtime: "r", Account: "claude-work"}).SenderJSON(), `{"account":"claude-work","runtime":"r"}`; got != want {
		t.Errorf("got %s, want %s", got, want)
	}
}

// Each worker's file names its own hold target.
func TestSenderFileHoldTarget(t *testing.T) {
	dir := t.TempDir()
	a := &MetadataFile{Path: dir + "/a/" + SenderMetadataFile}
	b := &MetadataFile{Path: dir + "/b/" + SenderMetadataFile}
	a.Write(Metadata{Runtime: "r", HoldTarget: "worker:wkr_wi_a"})
	b.Write(Metadata{Runtime: "r"})
	for f, want := range map[*MetadataFile]string{a: `{"hold_target":"worker:wkr_wi_a","runtime":"r"}`, b: `{"runtime":"r"}`} {
		data, err := os.ReadFile(f.Path)
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.TrimSpace(string(data)); got != want {
			t.Errorf("%s: %s, want %s", f.Path, got, want)
		}
	}
}

func TestMetadataFileMode(t *testing.T) {
	cases := []struct {
		name string
		mode os.FileMode
		want os.FileMode
	}{
		{"default private", 0, 0o600},
		{"split UID group-readable", 0o640, 0o640},
	}
	for _, c := range cases {
		f := &MetadataFile{Path: filepath.Join(t.TempDir(), SenderMetadataFile), Mode: c.mode}
		f.Write(Metadata{Runtime: "claude"})
		fi, err := os.Stat(f.Path)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if got := fi.Mode().Perm(); got != c.want {
			t.Errorf("%s: mode %o, want %o", c.name, got, c.want)
		}
	}
}
