// SPDX-License-Identifier: Apache-2.0

package config

import (
	"slices"
	"testing"
)

func TestSetsModel(t *testing.T) {
	for _, tc := range []struct {
		mode, model string
		want        bool
	}{
		{HarnessAgy, "default", false},
		{HarnessAgy, "gemini-x", true},
		{HarnessAgy, "Default", true},
		{HarnessAgy, "", false},
		{HarnessClaude, "default", true},
	} {
		c := Config{ACPMode: tc.mode, Model: tc.model}
		if got := c.SetsModel(); got != tc.want {
			t.Errorf("%s %q: %v", tc.mode, tc.model, got)
		}
	}
	if m := (Config{ACPMode: HarnessAgy, Model: "default"}).ModelEnv(); !slices.Contains(m, "AGY_CLI_MODEL") {
		t.Errorf("ModelEnv %v", m)
	}
}
