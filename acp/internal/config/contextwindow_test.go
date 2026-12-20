// SPDX-License-Identifier: Apache-2.0

package config

import (
	"encoding/json"
	"testing"
)

func TestProfileContextWindow(t *testing.T) {
	for _, tc := range []struct {
		settings string
		want     int
		raised   bool
	}{
		{``, 0, false},
		{`{}`, 0, false},
		{`{"context_window":400000}`, 400000, false},
		{`{"context_window":400000.0}`, 400000, false},
		{`{"context_window":100000}`, 100000, false},
		{`{"context_window":99999}`, 100000, true},
		{`{"context_window":1}`, 100000, true},
		{`{"context_window":0}`, 0, false},
		{`{"context_window":-5}`, 0, false},
		{`{"context_window":1.5}`, 0, false},
		{`{"context_window":"x"}`, 0, false},
		{`{"context_window":null}`, 0, false},
		{`[1]`, 0, false},
	} {
		p := &Profile{Settings: json.RawMessage(tc.settings)}
		if got, raised := p.ContextWindow(); got != tc.want || raised != tc.raised {
			t.Errorf("%q: got %d, %v; want %d, %v", tc.settings, got, raised, tc.want, tc.raised)
		}
	}
}

func TestIgnoredKeysContextWindow(t *testing.T) {
	p := &Profile{Settings: json.RawMessage(`{"context_window":400000,"temperature":1}`)}
	if got := p.IgnoredKeys(HarnessClaude); len(got) != 1 || got[0] != "settings.temperature" {
		t.Errorf("claude: %v", got)
	}
	if got := p.IgnoredKeys(HarnessAgy); len(got) != 2 {
		t.Errorf("agy: %v", got)
	}
	bad := &Profile{Settings: json.RawMessage(`{"context_window":"x"}`)}
	if got := bad.IgnoredKeys(HarnessClaude); len(got) != 1 {
		t.Errorf("unusable value: %v", got)
	}
}
