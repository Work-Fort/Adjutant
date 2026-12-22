// SPDX-License-Identifier: Apache-2.0

package watch

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

var allowedSenderKeys = map[string]bool{
	"requested_model": true, "resolved_model": true,
	"runtime": true, "harness": true, "harness_version": true, "model": true,
	"provider": true, "adjutant_version": true, "label": true, "account": true, "profile_revision": true, "hold_target": true,
}

func decodeSender(t *testing.T, raw string) map[string]string {
	t.Helper()
	var out map[string]string
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		t.Fatalf("%v in %s", err, raw)
	}
	if len(raw) > maxMetadataTotal {
		t.Errorf("%d bytes", len(raw))
	}
	for key, value := range out {
		if !allowedSenderKeys[key] || value == "" || (key == "profile_revision" && value == "0") || (len(value) > maxMetadataValue && key != "hold_target") || !utf8.ValidString(value) {
			t.Errorf("%s = %q", key, value)
		}
	}
	return out
}

func TestSenderJSON(t *testing.T) {
	full := Metadata{Runtime: "r", Harness: "h", HarnessVersion: "1", Model: "m<1>", Provider: "p", AdjutantVersion: "v1"}
	if got, want := full.SenderJSON(), `{"adjutant_version":"v1","harness":"h","harness_version":"1","label":"h · m<1>","model":"m<1>","provider":"p","runtime":"r"}`; got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
	// Unknown values are left out, never null.
	if got, want := (Metadata{Runtime: "r"}).SenderJSON(), `{"runtime":"r"}`; got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
	if got, want := (Metadata{}).SenderJSON(), `{}`; got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
	if got, want := (Metadata{Model: "m"}).SenderJSON(), `{"label":"m","model":"m"}`; got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
	// A URL could name a host; control characters become spaces.
	got := decodeSender(t, Metadata{Harness: "h\x01x ", Model: "http://llm.internal/m"}.SenderJSON())
	if _, ok := got["model"]; ok || got["label"] != "h x" || got["harness"] != "h x" {
		t.Errorf("got %v", got)
	}
}

func TestSenderJSONLimits(t *testing.T) {
	model := strings.Repeat("🦈", 100)
	got := decodeSender(t, Metadata{Harness: "h", Model: model}.SenderJSON())
	if !strings.HasSuffix(got["model"], "…") || !strings.HasPrefix(model, strings.TrimSuffix(got["model"], "…")) {
		t.Errorf("model = %q", got["model"])
	}
	for _, char := range []string{`"`, "\x01", " ", "\xff", "é", "\\"} {
		long := "a" + strings.Repeat(char, 300) + "a"
		m := Metadata{Runtime: "adjutant-native", Provider: "openai-compatible", Harness: long, HarnessVersion: long, Model: long, AdjutantVersion: long}
		got := decodeSender(t, m.SenderJSON())
		if got["model"] == "" || got["harness"] == "" || got["runtime"] == "" {
			t.Errorf("%q: %v", char, got)
		}
	}
	// Escaped quotes overflow the budget: label goes first, then the versions.
	long := strings.Repeat(`"`, 200)
	got = decodeSender(t, Metadata{Runtime: "r", Harness: long, HarnessVersion: long, Model: long, RequestedModel: long, ResolvedModel: long, Provider: long, AdjutantVersion: long}.SenderJSON())
	if _, ok := got["label"]; ok {
		t.Errorf("label kept: %v", got)
	}
	if got["model"] == "" || got["provider"] == "" || got["harness"] == "" {
		t.Errorf("got %v", got)
	}
}

type senderFileHarness struct {
	t    *testing.T
	f    *MetadataFile
	logs []string
}

func newSenderFileHarness(t *testing.T, path string) *senderFileHarness {
	h := &senderFileHarness{t: t}
	h.f = &MetadataFile{Path: path, Logf: func(format string, args ...any) {
		h.logs = append(h.logs, fmt.Sprintf(format, args...))
	}}
	return h
}

func readSender(t *testing.T, path string) map[string]string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return decodeSender(t, strings.TrimSpace(string(data)))
}

func TestMetadataFileWrite(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state", SenderMetadataFile)
	h := newSenderFileHarness(t, path)
	m := Metadata{Runtime: "r", Harness: "h", Model: "m"}
	h.f.Write(m)
	if got := readSender(t, path); got["model"] != "m" || got["label"] != "h · m" || len(got) != 4 {
		t.Fatalf("got %v", got)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v, %v", info.Mode(), err)
	}
	if info, err := os.Stat(filepath.Dir(path)); err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("dir mode %v, %v", info.Mode(), err)
	}

	// Unchanged metadata does not touch the file.
	if err := os.WriteFile(path, []byte("marker"), 0o600); err != nil {
		t.Fatal(err)
	}
	h.f.Write(m)
	if data, _ := os.ReadFile(path); string(data) != "marker" {
		t.Fatalf("rewritten: %q", data)
	}

	// A change is written; no temporary files are left behind.
	m.Model = "n"
	h.f.Write(m)
	if got := readSender(t, path); got["model"] != "n" {
		t.Fatalf("got %v", got)
	}
	entries, _ := os.ReadDir(filepath.Dir(path))
	if len(entries) != 1 {
		t.Errorf("entries %v", entries)
	}
	if len(h.logs) != 0 {
		t.Errorf("logs %q", h.logs)
	}
}

func TestMetadataFileFailsOpen(t *testing.T) {
	dir := t.TempDir()
	blocker := filepath.Join(dir, "blocker")
	if err := os.WriteFile(blocker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	// The parent is a regular file, so every write fails.
	path := filepath.Join(blocker, SenderMetadataFile)
	h := newSenderFileHarness(t, path)
	m := Metadata{Runtime: "r"}
	h.f.Write(m)
	h.f.Write(m)
	h.f.Write(Metadata{Runtime: "s"})
	if len(h.logs) != 1 || !strings.Contains(h.logs[0], "failed") {
		t.Fatalf("logs %q", h.logs)
	}
	if err := os.Remove(blocker); err != nil {
		t.Fatal(err)
	}
	h.f.Write(m)
	if got := readSender(t, path); got["runtime"] != "r" {
		t.Fatalf("got %v", got)
	}
	if len(h.logs) != 2 || !strings.Contains(h.logs[1], "works again") {
		t.Fatalf("logs %q", h.logs)
	}
}

func TestMetadataFileNil(t *testing.T) {
	var f *MetadataFile
	f.Write(Metadata{Runtime: "r"})
	(&MetadataFile{}).Write(Metadata{Runtime: "r"})
}

func TestMetadataFileRemove(t *testing.T) {
	path := filepath.Join(t.TempDir(), SenderMetadataFile)
	h := newSenderFileHarness(t, path)
	m := Metadata{Runtime: "r"}
	h.f.Remove() // no file yet
	h.f.Write(m)
	h.f.Remove()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("not removed: %v", err)
	}
	h.f.Write(m) // unchanged, but the file is gone
	if got := readSender(t, path); got["runtime"] != "r" {
		t.Fatalf("got %v", got)
	}
	if len(h.logs) != 0 {
		t.Errorf("logs %q", h.logs)
	}
}
