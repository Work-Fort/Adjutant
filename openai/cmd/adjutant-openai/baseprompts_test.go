// SPDX-License-Identifier: Apache-2.0

package main

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/Work-Fort/Adjutant/openai/internal/hive"
)

func TestComposeSystemPromptReflectsRefreshedBasePrompts(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing.md")
	before := hive.ProvisioningResponse{BasePrompts: []hive.ProvisioningBasePrompt{{ID: "bp_a", Name: "a", Content: "Old rule."}}}
	after := hive.ProvisioningResponse{BasePrompts: []hive.ProvisioningBasePrompt{{ID: "bp_a", Name: "a", Content: "New rule."}}}

	for _, headless := range []bool{false, true} {
		old := composeSystemPrompt(missing, headless, "agent-x", before, 16384)
		refreshed := composeSystemPrompt(missing, headless, "agent-x", after, 16384)
		if !strings.Contains(old, "---\n\n## Base Prompts\n\n### a (bp_a)\n\nOld rule.") {
			t.Fatalf("headless=%v: initial prompt missing base prompts:\n%s", headless, old)
		}
		if !strings.Contains(refreshed, "New rule.") || strings.Contains(refreshed, "Old rule.") {
			t.Fatalf("headless=%v: refreshed prompt did not pick up changed base prompts:\n%s", headless, refreshed)
		}
	}
}
