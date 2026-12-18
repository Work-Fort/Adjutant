// SPDX-License-Identifier: Apache-2.0

package main

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/Work-Fort/Adjutant/native/internal/hive"
)

func TestComposeSystemPromptReflectsRefreshedProvisioning(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing.md")
	before := hive.ProvisioningResponse{BasePrompts: []hive.ProvisioningBasePrompt{{ID: "bp_a", Name: "a", Content: "Old rule."}},
		TeamMemory: []hive.Document{{ID: "t1", Title: "T", Content: "Old team note."}}}
	after := hive.ProvisioningResponse{BasePrompts: []hive.ProvisioningBasePrompt{{ID: "bp_a", Name: "a", Content: "New rule."}},
		TeamMemory: []hive.Document{{ID: "t1", Title: "T", Content: "New team note."}}}

	for _, headless := range []bool{false, true} {
		old := composeSystemPrompt(missing, headless, "agent-x", before, hive.MemoryBudget{Agent: 16384, Team: 8192})
		refreshed := composeSystemPrompt(missing, headless, "agent-x", after, hive.MemoryBudget{Agent: 16384, Team: 8192})
		if !strings.Contains(old, "---\n\n## Base Prompts\n\n### a (bp_a)\n\nOld rule.") {
			t.Fatalf("headless=%v: initial prompt missing base prompts:\n%s", headless, old)
		}
		if !strings.Contains(refreshed, "New rule.") || !strings.Contains(refreshed, "New team note.") || strings.Contains(refreshed, "Old ") {
			t.Fatalf("headless=%v: refreshed prompt did not pick up changed base prompts and team memory:\n%s", headless, refreshed)
		}
	}
}
