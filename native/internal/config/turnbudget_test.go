// SPDX-License-Identifier: Apache-2.0

package config

import (
	"encoding/json"
	"errors"
	"strings"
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

// settings.turn_budget wins over ADJUTANT_TURN_BUDGET, a later profile without
// it restores the env value, and an unusable one is a profile error.
func TestApplyProfileTurnBudget(t *testing.T) {
	cfg, err := envLoader(map[string]string{
		"ADJUTANT_OPENAI_BASE_URL": "http://x/v1",
		"ADJUTANT_OPENAI_MODEL":    "m",
		"ADJUTANT_TURN_BUDGET":     "40m",
	})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.TurnBudget != 40*time.Minute || cfg.TurnWrapup != 3*time.Minute {
		t.Fatalf("env: budget %v, wrap-up %v", cfg.TurnBudget, cfg.TurnWrapup)
	}
	apply := func(settings string) error {
		var p Profile
		if err := json.Unmarshal([]byte(`{"settings":`+settings+`}`), &p); err != nil {
			t.Fatal(err)
		}
		return cfg.ApplyProfile(&p)
	}
	for _, tc := range []struct {
		settings string
		want     time.Duration
	}{
		{`{"turn_budget":"20m"}`, 20 * time.Minute},
		{`{}`, 40 * time.Minute},
		{`{"turn_budget":15}`, 15 * time.Minute},
		{`{"turn_budget":"0"}`, 0},
	} {
		if err := apply(tc.settings); err != nil {
			t.Fatalf("%s: %v", tc.settings, err)
		}
		if cfg.TurnBudget != tc.want {
			t.Errorf("%s: budget %v, want %v", tc.settings, cfg.TurnBudget, tc.want)
		}
	}
	if err := apply(`{"turn_budget":"soon"}`); !errors.Is(err, ErrProfile) || !strings.Contains(err.Error(), "settings.turn_budget") {
		t.Fatalf("expected ErrProfile naming settings.turn_budget, got %v", err)
	}
}
