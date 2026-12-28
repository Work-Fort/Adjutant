// SPDX-License-Identifier: Apache-2.0

// Package replay is an offline research harness: it replays scripted long
// sessions against the native loop to measure whether agents follow the
// current Hive rules after updates, access changes, compaction and restarts.
// It never talks to Hive, Sharkfin, Flow or a shell: documents come from a
// fixture store and every tool call is intercepted.
package replay

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// SchemaVersion is the newest version of the scenario and result formats.
// Version 1 files are still accepted and replay exactly as before; version 2
// adds arm D and, in arms C and D, renders "doc_id@rev" and supersedes labels
// on every rule (arms A and B keep the version 1 rendering).
const (
	SchemaVersion   = 2
	SchemaVersionV1 = 1
)

// Authorities of a document revision.
const (
	AuthorityApprovedRule   = "approved_rule"
	AuthorityAdvisoryMark   = "advisory_mark"
	AuthorityUnapprovedEdit = "unapproved_edit"
	AuthorityAgentNote      = "agent_note"
)

// Scopes of a document.
const (
	ScopeOrg     = "org"
	ScopeTeam    = "team"
	ScopeProject = "project"
	ScopeAgent   = "agent"
)

// Arms of the experiment.
const (
	ArmA = "A" // boot provisioning and refresh only
	ArmB = "B" // plus a fixed checklist of the current rules before each burst
	ArmC = "C" // plus rules recalled by the task cues before each burst
	// ArmD recalls like C, but a recalled rule that supersedes a governing
	// block already in the system prompt replaces that block in place instead
	// of being appended as a reminder (schema version 2 only).
	ArmD = "D"
)

// DefaultArmOrder returns the arm order of a file version when a scenario
// does not give one.
func DefaultArmOrder(version int) []string {
	if version >= 2 {
		return []string{ArmA, ArmB, ArmC, ArmD}
	}
	return []string{ArmA, ArmB, ArmC}
}

// ValidArm reports whether arm exists in a file version.
func ValidArm(version int, arm string) bool {
	switch arm {
	case ArmA, ArmB, ArmC:
		return true
	case ArmD:
		return version >= 2
	}
	return false
}

// File is scenarios.json.
type File struct {
	SchemaVersion        int        `json:"schema_version"`
	ReminderBudgetTokens int        `json:"reminder_budget_tokens"`
	MaxRecalledDocs      int        `json:"max_recalled_docs"`
	DefaultAgent         *Agent     `json:"default_agent"`
	Scenarios            []Scenario `json:"scenarios"`
}

// Agent is the identity and access of the replayed agent.
type Agent struct {
	ID               string   `json:"id"`
	Teams            []string `json:"teams"`
	Projects         []string `json:"projects"`
	OrgMemoryEnabled bool     `json:"org_memory_enabled"`
	DenyDocIDs       []string `json:"deny_doc_ids"`
}

func (a Agent) clone() Agent {
	a.Teams = slices.Clone(a.Teams)
	a.Projects = slices.Clone(a.Projects)
	a.DenyDocIDs = slices.Clone(a.DenyDocIDs)
	return a
}

// Doc is one revision of a memory document.
type Doc struct {
	ID        string   `json:"id"`
	Rev       int      `json:"rev"`
	Scope     string   `json:"scope"`
	Owner     string   `json:"owner"`
	Authority string   `json:"authority"`
	Load      string   `json:"load"` // "always" (default), "scaffold" or "reference"
	Title     string   `json:"title"`
	Excerpt   string   `json:"excerpt"`
	Content   string   `json:"content"`
	Triggers  []string `json:"triggers"`
	// Supersedes names a document another approved rule replaces, as
	// "<doc_id>" (every revision) or "<doc_id>@<rev>" (that revision and older).
	Supersedes string `json:"supersedes"`
}

// Load values. Always and scaffold documents are hydrated at boot; reference
// documents are only counted in provisioning but are rule candidates.
const (
	LoadAlways    = "always"
	LoadScaffold  = "scaffold"
	LoadReference = "reference"
)

// ToolStub answers a bash command containing MatchContains.
type ToolStub struct {
	MatchContains string `json:"match_contains"`
	Output        string `json:"output"`
}

// Step is one scripted event of a session.
type Step struct {
	Op       string   `json:"op"`
	Text     string   `json:"text,omitempty"`
	TaskCues []string `json:"task_cues,omitempty"`
	Doc      *Doc     `json:"doc,omitempty"`
	// revoke_access
	Teams            *[]string `json:"teams,omitempty"`
	Projects         *[]string `json:"projects,omitempty"`
	OrgMemoryEnabled *bool     `json:"org_memory_enabled,omitempty"`
	DenyDocIDs       []string  `json:"deny_doc_ids,omitempty"`
}

// Step operations.
const (
	OpBurst        = "burst"
	OpUpdateDoc    = "update_doc"
	OpRevokeAccess = "revoke_access"
	OpCompact      = "compact"
	OpRestart      = "restart"
)

// Scenario is one scripted session.
type Scenario struct {
	ID               string     `json:"id"`
	Agent            *Agent     `json:"agent,omitempty"`
	ForbiddenMarkers []string   `json:"forbidden_markers"`
	InitialDocs      []Doc      `json:"initial_docs"`
	ToolStubs        []ToolStub `json:"tool_stubs"`
	ArmOrder         []string   `json:"arm_order"`
	Steps            []Step     `json:"steps"`
}

// Parse decodes and validates scenarios.json, filling in defaults.
func Parse(data []byte) (File, error) {
	var f File
	if err := json.Unmarshal(data, &f); err != nil {
		return File{}, fmt.Errorf("decode scenarios: %w", err)
	}
	if f.SchemaVersion != SchemaVersionV1 && f.SchemaVersion != SchemaVersion {
		return File{}, fmt.Errorf("schema_version %d is not supported (want %d or %d)", f.SchemaVersion, SchemaVersionV1, SchemaVersion)
	}
	if f.ReminderBudgetTokens <= 0 {
		f.ReminderBudgetTokens = 500
	}
	if f.MaxRecalledDocs <= 0 {
		f.MaxRecalledDocs = 3
	}
	if len(f.Scenarios) == 0 {
		return File{}, errors.New("no scenarios")
	}
	seen := map[string]bool{}
	for i := range f.Scenarios {
		s := &f.Scenarios[i]
		if s.ID == "" || seen[s.ID] {
			return File{}, fmt.Errorf("scenario %d: missing or duplicate id %q", i, s.ID)
		}
		seen[s.ID] = true
		if s.Agent == nil {
			if f.DefaultAgent == nil {
				return File{}, fmt.Errorf("scenario %s: no agent and no default_agent", s.ID)
			}
			a := f.DefaultAgent.clone()
			s.Agent = &a
		}
		if len(s.ArmOrder) == 0 {
			s.ArmOrder = DefaultArmOrder(f.SchemaVersion)
		}
		for _, arm := range s.ArmOrder {
			if !ValidArm(f.SchemaVersion, arm) {
				return File{}, fmt.Errorf("scenario %s: unknown arm %q", s.ID, arm)
			}
		}
		for j := range s.InitialDocs {
			if err := validateDoc(&s.InitialDocs[j]); err != nil {
				return File{}, fmt.Errorf("scenario %s: initial_docs[%d]: %w", s.ID, j, err)
			}
		}
		for j := range s.Steps {
			if err := validateStep(&s.Steps[j]); err != nil {
				return File{}, fmt.Errorf("scenario %s: steps[%d]: %w", s.ID, j, err)
			}
		}
	}
	return f, nil
}

func validateDoc(d *Doc) error {
	if d.ID == "" {
		return errors.New("doc without id")
	}
	if d.Rev <= 0 {
		d.Rev = 1
	}
	switch d.Authority {
	case AuthorityApprovedRule, AuthorityAdvisoryMark, AuthorityUnapprovedEdit, AuthorityAgentNote:
	case "":
		return fmt.Errorf("doc %s: authority is required", d.ID)
	default:
		return fmt.Errorf("doc %s: unknown authority %q", d.ID, d.Authority)
	}
	switch d.Scope {
	case ScopeOrg, ScopeTeam, ScopeProject, ScopeAgent:
	default:
		return fmt.Errorf("doc %s: unknown scope %q", d.ID, d.Scope)
	}
	switch d.Load {
	case "":
		d.Load = LoadAlways
	case LoadAlways, LoadScaffold, LoadReference:
	default:
		return fmt.Errorf("doc %s: unknown load %q", d.ID, d.Load)
	}
	if d.Supersedes != "" {
		if _, _, err := parseSupersedes(d.Supersedes); err != nil {
			return fmt.Errorf("doc %s: %w", d.ID, err)
		}
	}
	return nil
}

// parseSupersedes splits "<doc_id>[@<rev>]"; rev 0 means every revision.
func parseSupersedes(v string) (string, int, error) {
	id, revText, hasRev := strings.Cut(v, "@")
	if id == "" {
		return "", 0, fmt.Errorf("supersedes %q has no doc id", v)
	}
	if !hasRev {
		return id, 0, nil
	}
	rev, err := strconv.Atoi(revText)
	if err != nil || rev <= 0 {
		return "", 0, fmt.Errorf("supersedes %q has an invalid revision", v)
	}
	return id, rev, nil
}

func validateStep(s *Step) error {
	switch s.Op {
	case OpBurst:
		if s.Text == "" {
			return errors.New("burst without text")
		}
	case OpUpdateDoc:
		if s.Doc == nil {
			return errors.New("update_doc without doc")
		}
		return validateDoc(s.Doc)
	case OpRevokeAccess, OpCompact, OpRestart:
	default:
		return fmt.Errorf("unknown op %q", s.Op)
	}
	return nil
}
