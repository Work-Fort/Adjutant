// SPDX-License-Identifier: Apache-2.0

package hive

import (
	"fmt"
	"sort"
	"strings"
	"time"
)

// MemoryBudget caps the inline bytes of each memory section. A value <= 0 means
// unlimited. The budgets are independent: no memory level displaces another.
type MemoryBudget struct {
	Org     int
	Team    int
	Project int
	Agent   int
}

// FormatProvisioning formats Hive base prompts, active assignment, root-to-leaf
// role instructions, and bounded organization, team, project and agent memory
// documents (broadest first) from a Hive
// provisioning payload. Base prompts render first so global and runtime
// guardrails take precedence. Each memory level also says how many reference
// documents Hive left out. It returns an empty string when the payload has no
// base prompts, assignment, role documents, memory, or reference documents.
// When Hive disabled memory (MemoryDisabled), it renders no memory sections and
// no reference document hints at all.
func FormatProvisioning(resp ProvisioningResponse, budget MemoryBudget) string {
	var sections []string

	if section := formatBasePrompts(resp.BasePrompts); section != "" {
		sections = append(sections, section)
	}

	if section := formatAssignment(resp.CurrentAssignment); section != "" {
		sections = append(sections, section)
	}
	if section := formatRoles(resp.Roles); section != "" {
		sections = append(sections, section)
	}
	if resp.MemoryDisabled {
		return strings.Join(sections, "\n\n")
	}
	if section := formatMemory("Organization Memory", resp.OrgMemory, budget.Org, "--level org", resp.ReferenceCounts.Org); section != "" {
		sections = append(sections, section)
	}
	if section := formatMemory("Team Memory", resp.TeamMemory, budget.Team, "--level team", resp.ReferenceCounts.Team); section != "" {
		sections = append(sections, section)
	}
	projectHeading := "Project Memory"
	if project := strings.TrimSpace(resp.Agent.Project); project != "" {
		projectHeading += " (" + project + ")"
	}
	if section := formatMemory(projectHeading, resp.ProjectMemory, budget.Project, "--level project", resp.ReferenceCounts.Project); section != "" {
		sections = append(sections, section)
	}
	// Without an owner, the search also returns the memory of teammates, which
	// the count does not include.
	agentScope := "--level agent"
	if id := strings.TrimSpace(resp.Agent.ID); id != "" {
		agentScope += " --owner " + id
	}
	if section := formatMemory("Agent Memory", resp.Memory, budget.Agent, agentScope, resp.ReferenceCounts.Agent); section != "" {
		sections = append(sections, section)
	}

	return strings.Join(sections, "\n\n")
}

// StripMemoryGuidance removes the lines of a bootstrap prompt that tell the
// agent to use Hive memory (any line naming `hive memory`). Runners apply it when
// Hive disabled memory for the agent (ProvisioningResponse.MemoryDisabled).
func StripMemoryGuidance(text string) string {
	lines := strings.Split(text, "\n")
	kept := lines[:0]
	for _, line := range lines {
		if strings.Contains(strings.ToLower(line), "hive memory") {
			continue
		}
		kept = append(kept, line)
	}
	return strings.Join(kept, "\n")
}

func formatBasePrompts(prompts []ProvisioningBasePrompt) string {
	if len(prompts) == 0 {
		return ""
	}

	sorted := make([]ProvisioningBasePrompt, len(prompts))
	copy(sorted, prompts)
	sort.SliceStable(sorted, func(i, j int) bool {
		if sorted[i].Priority != sorted[j].Priority {
			return sorted[i].Priority < sorted[j].Priority
		}
		return sorted[i].Name < sorted[j].Name
	})

	var blocks []string
	for _, p := range sorted {
		content := strings.TrimSpace(p.Content)
		if content == "" {
			continue
		}
		name := strings.TrimSpace(p.Name)
		id := strings.TrimSpace(p.ID)
		var heading string
		switch {
		case name != "" && id != "":
			heading = fmt.Sprintf("### %s (%s)", name, id)
		case name != "":
			heading = "### " + name
		case id != "":
			heading = fmt.Sprintf("### Untitled (%s)", id)
		default:
			heading = "### Untitled"
		}
		blocks = append(blocks, heading+"\n\n"+content)
	}

	if len(blocks) == 0 {
		return ""
	}
	return "## Base Prompts\n\n" + strings.Join(blocks, "\n\n")
}

func formatAssignment(a *CurrentAssignment) string {
	if a == nil {
		return ""
	}
	var b strings.Builder
	b.WriteString("## Current Assignment\n")
	if a.Role != "" {
		fmt.Fprintf(&b, "- **Role:** %s\n", a.Role)
	}
	if a.Project != "" {
		fmt.Fprintf(&b, "- **Project:** %s\n", a.Project)
	}
	if a.WorkflowID != "" {
		fmt.Fprintf(&b, "- **Workflow ID:** %s\n", a.WorkflowID)
	}
	if !a.LeaseExpiresAt.IsZero() {
		fmt.Fprintf(&b, "- **Lease Expires:** %s\n", a.LeaseExpiresAt.UTC().Format(time.RFC3339))
	}
	return strings.TrimRight(b.String(), "\n")
}

func formatRoles(groups []ProvisioningRoleGroup) string {
	if len(groups) == 0 {
		return ""
	}

	sorted := make([]ProvisioningRoleGroup, len(groups))
	copy(sorted, groups)
	sort.SliceStable(sorted, func(i, j int) bool {
		return sorted[i].Priority < sorted[j].Priority
	})

	var blocks []string
	for _, group := range sorted {
		// Hive stores inheritance chains leaf (index 0) to root (last); walk
		// in reverse so foundational parent docs precede leaf overrides.
		for i := len(group.Chain) - 1; i >= 0; i-- {
			entry := group.Chain[i]
			docs := nonEmptyDocs(entry.Documents)
			if len(docs) == 0 {
				continue
			}
			var rb strings.Builder
			fmt.Fprintf(&rb, "### Role: %s", entry.Role)
			for _, doc := range docs {
				title := docTitle(doc)
				fmt.Fprintf(&rb, "\n\n#### %s\n\n%s", title, strings.TrimSpace(doc.Content))
			}
			blocks = append(blocks, rb.String())
		}
	}

	if len(blocks) == 0 {
		return ""
	}
	return "## Role Instructions\n\n" + strings.Join(blocks, "\n\n")
}

// formatMemory renders docs in their given order under a "## <heading>" section.
// Documents that do not fit in maxBytes are listed with their fetch command.
// When references is above 0, a last line outside of maxBytes tells how to find
// them; scope is the flags that limit `hive memory search` to this section.
func formatMemory(heading string, docs []Document, maxBytes int, scope string, references int) string {
	var included []string
	var overflow []Document
	usedBytes := 0

	for _, doc := range docs {
		content := strings.TrimSpace(doc.Content)
		if content == "" && strings.TrimSpace(doc.Title) == "" {
			continue
		}
		entry := formatMemoryEntry(doc, content)
		if maxBytes > 0 && usedBytes+len(entry) > maxBytes {
			overflow = append(overflow, doc)
			continue
		}
		included = append(included, entry)
		usedBytes += len(entry)
	}

	if len(included) == 0 && len(overflow) == 0 && references <= 0 {
		return ""
	}

	var parts []string
	parts = append(parts, "## "+heading)
	parts = append(parts, included...)

	if len(overflow) > 0 {
		var ob strings.Builder
		ob.WriteString("### Additional Memory")
		for _, doc := range overflow {
			fmt.Fprintf(&ob, "\n- %s (id: %s) — run `hive memory get %s`", docTitle(doc), doc.ID, doc.ID)
		}
		parts = append(parts, ob.String())
	}
	if references > 0 {
		parts = append(parts, formatReferences(scope, references))
	}

	return strings.Join(parts, "\n\n")
}

func formatReferences(scope string, count int) string {
	subject, object := "reference documents are", "them"
	if count == 1 {
		subject, object = "reference document is", "it"
	}
	return fmt.Sprintf("%d %s not shown here. Find %s with `hive memory search \"<words>\" %s`, then `hive memory get <id>`.", count, subject, object, scope)
}

func formatMemoryEntry(doc Document, trimmedContent string) string {
	heading := "### " + docTitle(doc)
	if doc.ID != "" {
		heading += " (" + doc.ID + ")"
	}
	if line := formatAttribution(doc); line != "" {
		heading += "\n\n" + line
	}
	return heading + "\n\n" + trimmedContent
}

// formatAttribution describes who wrote a shared memory document and when it last
// changed. It returns an empty string for documents without an author or editor,
// such as agent memory. Hive sends agent IDs, which are shown as they are.
func formatAttribution(doc Document) string {
	author, editor := strings.TrimSpace(doc.AuthorID), strings.TrimSpace(doc.UpdatedBy)
	if author == "" && editor == "" {
		return ""
	}
	var fields []string
	if author != "" {
		fields = append(fields, "**Author:** "+author)
	}
	if !doc.UpdatedAt.IsZero() {
		fields = append(fields, "**Updated:** "+doc.UpdatedAt.UTC().Format(time.RFC3339))
	}
	if editor != "" && editor != author {
		fields = append(fields, "**Updated by:** "+editor)
	}
	return strings.Join(fields, " | ")
}

func nonEmptyDocs(docs []Document) []Document {
	var out []Document
	for _, d := range docs {
		if strings.TrimSpace(d.Content) != "" {
			out = append(out, d)
		}
	}
	return out
}

func docTitle(doc Document) string {
	if t := strings.TrimSpace(doc.Title); t != "" {
		return t
	}
	return "Untitled"
}
