// SPDX-License-Identifier: Apache-2.0

package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestParseSleepAfter(t *testing.T) {
	for _, tc := range []struct {
		raw     string
		want    time.Duration
		set, ok bool
	}{
		{"", 0, false, true},
		{"null", 0, false, true},
		{`"30m"`, 30 * time.Minute, true, true},
		{"45", 45 * time.Minute, true, true},
		{"0", 0, true, true},
		{`"later"`, 0, true, false},
		{`"-1m"`, 0, true, false},
	} {
		d, set, err := ParseSleepAfter(json.RawMessage(tc.raw))
		if d != tc.want || set != tc.set || (err == nil) != tc.ok {
			t.Errorf("%q: %v %t %v, want %v %t ok=%t", tc.raw, d, set, err, tc.want, tc.set, tc.ok)
		}
	}
	if _, _, err := ParseSleepAfter(json.RawMessage(`"later"`)); err == nil || err.Error()[:len("settings.sleep_after")] != "settings.sleep_after" {
		t.Errorf("error names another key: %v", err)
	}
}

func TestProfileSleepAfter(t *testing.T) {
	p := &Profile{Settings: json.RawMessage(`{"sleep_after":"30m","temperature":1}`)}
	if d, set, err := p.SleepAfter(); d != 30*time.Minute || !set || err != nil {
		t.Fatalf("%v %t %v", d, set, err)
	}
	if got := p.IgnoredKeys(HarnessClaude); len(got) != 1 || got[0] != "settings.temperature" {
		t.Errorf("a usable sleep_after is not ignored: %v", got)
	}
	bad := &Profile{Settings: json.RawMessage(`{"sleep_after":"later"}`)}
	if got := bad.IgnoredKeys(HarnessAgy); len(got) != 1 || got[0] != "settings.sleep_after" {
		t.Errorf("an unusable sleep_after is ignored: %v", got)
	}
}

// settings.sleep_after wins over ADJUTANT_SLEEP_AFTER, a later profile without
// it restores the env value, and an unusable one is ignored, never an error.
func TestApplyProfileSleepAfter(t *testing.T) {
	tools := t.TempDir()
	bin := filepath.Join(tools, "bin", "copilot")
	if err := os.MkdirAll(filepath.Dir(bin), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if cfg := loadCopilot(t, map[string]string{"ADJUTANT_TOOLS_DIR": tools}); cfg.SleepAfter != 0 {
		t.Fatalf("default %v", cfg.SleepAfter)
	}
	cfg := loadCopilot(t, map[string]string{"ADJUTANT_TOOLS_DIR": tools, "ADJUTANT_SLEEP_AFTER": "1h"})
	if cfg.SleepAfter != time.Hour {
		t.Fatalf("env: %v", cfg.SleepAfter)
	}
	for _, tc := range []struct {
		settings string
		want     time.Duration
	}{
		{`{"sleep_after":"20m"}`, 20 * time.Minute},
		{`{}`, time.Hour},
		{`{"sleep_after":0}`, 0},
		{`{"sleep_after":"later"}`, time.Hour},
	} {
		if err := cfg.ApplyProfile(&Profile{Harness: "copilot", Settings: json.RawMessage(tc.settings)}); err != nil {
			t.Fatalf("%s: %v", tc.settings, err)
		}
		if cfg.SleepAfter != tc.want {
			t.Errorf("%s: sleep_after %v, want %v", tc.settings, cfg.SleepAfter, tc.want)
		}
	}
}
