// SPDX-License-Identifier: Apache-2.0

package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestParseTurnBudget(t *testing.T) {
	for _, tc := range []struct {
		raw     string
		want    time.Duration
		set, ok bool
	}{
		{"", 0, false, true},
		{"null", 0, false, true},
		{`"20m"`, 20 * time.Minute, true, true},
		{`"1h30m"`, 90 * time.Minute, true, true},
		{"15", 15 * time.Minute, true, true},
		{`"15"`, 15 * time.Minute, true, true},
		{"0", 0, true, true},
		{`"soon"`, 0, true, false},
		{`"-5m"`, 0, true, false},
		{"true", 0, true, false},
		{"{", 0, true, false},
	} {
		d, set, err := ParseTurnBudget(json.RawMessage(tc.raw))
		if d != tc.want || set != tc.set || (err == nil) != tc.ok {
			t.Errorf("%q: %v %t %v, want %v %t ok=%t", tc.raw, d, set, err, tc.want, tc.set, tc.ok)
		}
	}
}

func TestProfileTurnBudget(t *testing.T) {
	p := &Profile{Settings: json.RawMessage(`{"turn_budget":"25m","temperature":1}`)}
	if d, set, err := p.TurnBudget(); d != 25*time.Minute || !set || err != nil {
		t.Fatalf("%v %t %v", d, set, err)
	}
	if got := p.IgnoredKeys(HarnessClaude); len(got) != 1 || got[0] != "settings.temperature" {
		t.Errorf("a usable turn_budget is not ignored: %v", got)
	}
	bad := &Profile{Settings: json.RawMessage(`{"turn_budget":"soon"}`)}
	if got := bad.IgnoredKeys(HarnessAgy); len(got) != 1 || got[0] != "settings.turn_budget" {
		t.Errorf("an unusable turn_budget is ignored: %v", got)
	}
	if _, set, _ := (*Profile)(nil).TurnBudget(); set {
		t.Error("nil profile")
	}
}

// settings.turn_budget wins over ADJUTANT_TURN_BUDGET, and a later profile
// without it restores the env value.
func TestApplyProfileTurnBudget(t *testing.T) {
	tools := t.TempDir()
	bin := filepath.Join(tools, "bin", "copilot")
	if err := os.MkdirAll(filepath.Dir(bin), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := loadCopilot(t, map[string]string{"ADJUTANT_TOOLS_DIR": tools, "ADJUTANT_TURN_BUDGET": "40m"})
	if cfg.TurnBudget != 40*time.Minute || cfg.TurnWrapup != 3*time.Minute {
		t.Fatalf("env: budget %v, wrap-up %v", cfg.TurnBudget, cfg.TurnWrapup)
	}
	for _, tc := range []struct {
		settings string
		want     time.Duration
	}{
		{`{"turn_budget":"20m"}`, 20 * time.Minute},
		{`{}`, 40 * time.Minute},
		{`{"turn_budget":0}`, 0},
		{`{"turn_budget":"soon"}`, 40 * time.Minute},
	} {
		if err := cfg.ApplyProfile(&Profile{Harness: "copilot", Settings: json.RawMessage(tc.settings)}); err != nil {
			t.Fatalf("%s: %v", tc.settings, err)
		}
		if cfg.TurnBudget != tc.want {
			t.Errorf("%s: budget %v, want %v", tc.settings, cfg.TurnBudget, tc.want)
		}
	}
}
