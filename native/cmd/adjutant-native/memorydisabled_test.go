// SPDX-License-Identifier: Apache-2.0

package main

import (
	"strings"
	"testing"

	"github.com/Work-Fort/Adjutant/native/internal/hive"
)

func TestComposeSystemPromptMemoryDisabled(t *testing.T) {
	prov := hive.ProvisioningResponse{
		TeamMemory:      []hive.Document{{ID: "doc_t", Title: "Team", Content: "team fact"}},
		ReferenceCounts: hive.ReferenceCounts{Team: 2},
		BasePrompts:     []hive.ProvisioningBasePrompt{{Name: "guard", Content: "Be careful."}},
	}

	on := composeSystemPrompt("../../bootstrap.md", false, "acp-dev", prov, hive.MemoryBudget{})
	for _, want := range []string{"`hive memory get <id>`", "`hive get-provisioning`", "## Team Memory", "team fact", "reference documents are not shown"} {
		if !strings.Contains(on, want) {
			t.Errorf("memory on: missing %q", want)
		}
	}

	prov.MemoryDisabled = true
	off := composeSystemPrompt("../../bootstrap.md", false, "acp-dev", prov, hive.MemoryBudget{})
	for _, want := range []string{"Agent identity: acp-dev", "`hive get-provisioning`", "Be careful."} {
		if !strings.Contains(off, want) {
			t.Errorf("memory off: missing %q", want)
		}
	}
	for _, unwanted := range []string{"hive memory", "Memory", "team fact", "reference document"} {
		if strings.Contains(off, unwanted) {
			t.Errorf("memory off: unexpected %q in:\n%s", unwanted, off)
		}
	}
}
