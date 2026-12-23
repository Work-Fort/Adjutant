// SPDX-License-Identifier: Apache-2.0

package config

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"strings"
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
}

// settings.sleep_after wins over ADJUTANT_SLEEP_AFTER, a later profile without
// it restores the env value, and an unusable one is logged and ignored, never
// a profile error.
func TestApplyProfileSleepAfter(t *testing.T) {
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	vars := map[string]string{"ADJUTANT_OPENAI_BASE_URL": "http://x/v1", "ADJUTANT_OPENAI_MODEL": "m"}
	if cfg, err := envLoader(vars); err != nil || cfg.SleepAfter != 0 {
		t.Fatalf("default %v %v", cfg.SleepAfter, err)
	}
	vars["ADJUTANT_SLEEP_AFTER"] = "1h"
	cfg, err := envLoader(vars)
	if err != nil || cfg.SleepAfter != time.Hour {
		t.Fatalf("env %v %v", cfg.SleepAfter, err)
	}
	for _, tc := range []struct {
		settings string
		want     time.Duration
		warn     bool
	}{
		{`{"sleep_after":"20m"}`, 20 * time.Minute, false},
		{`{}`, time.Hour, false},
		{`{"sleep_after":15}`, 15 * time.Minute, false},
		{`{"sleep_after":"0"}`, 0, false},
		{`{"sleep_after":"later"}`, time.Hour, true},
		{`{"sleep_after":-5}`, time.Hour, true},
	} {
		logs.Reset()
		var p Profile
		if err := json.Unmarshal([]byte(`{"settings":`+tc.settings+`}`), &p); err != nil {
			t.Fatal(err)
		}
		if err := cfg.ApplyProfile(&p); err != nil {
			t.Fatalf("%s: %v", tc.settings, err)
		}
		if cfg.SleepAfter != tc.want {
			t.Errorf("%s: sleep_after %v, want %v", tc.settings, cfg.SleepAfter, tc.want)
		}
		if warned := strings.Contains(logs.String(), "settings.sleep_after ignored: settings.sleep_after"); warned != tc.warn {
			t.Errorf("%s: warning %t in %q", tc.settings, warned, logs.String())
		}
	}
}
