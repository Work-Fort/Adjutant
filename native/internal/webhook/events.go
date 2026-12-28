// SPDX-License-Identifier: Apache-2.0

package webhook

import (
	"math"
	"path/filepath"
	"strings"
	"time"

	adjutantv1 "github.com/Work-Fort/Proto/gen/go/workfort/adjutant/v1"
	commonv1 "github.com/Work-Fort/Proto/gen/go/workfort/common/v1"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Default label keys.
const (
	LabelAgent         = "agent"
	LabelProject       = "project"
	LabelWorkItem      = "work_item"
	LabelFlowInstance  = "flow_instance"
	LabelFlowWorkerRun = "flow_worker_run"
	LabelFlowTeamID    = "flow_team_id"
	LabelFlowProjectID = "flow_project_id"
)

// FlowAttribution is what Flow recorded for this worker attempt when it
// spawned it. It is for attribution only, never for deduplication or
// permissions, and is never derived from the workspace or current ownership.
type FlowAttribution struct {
	WorkerRunID string // FLOW_WORKER_RUN_ID
	TeamID      string // FLOW_TEAM_ID
	ProjectID   string // FLOW_PROJECT_ID
}

// FlowAttributionFromEnv reads the attribution from the FLOW_* variables.
func FlowAttributionFromEnv(getenv func(string) string) FlowAttribution {
	return FlowAttribution{
		WorkerRunID: getenv("FLOW_WORKER_RUN_ID"),
		TeamID:      getenv("FLOW_TEAM_ID"),
		ProjectID:   getenv("FLOW_PROJECT_ID"),
	}
}

// DefaultLabels returns the labels put on every event: agent (the configured
// ADJUTANT_AGENT_NAME), project (the workspace directory name, never a path),
// work_item, flow_instance and the Flow attribution (flow_worker_run,
// flow_team_id, flow_project_id). Values are trimmed; empty ones are left out.
func DefaultLabels(agentName, workspace, workItem, flowInstance string, flow FlowAttribution) map[string]string {
	labels := map[string]string{}
	add := func(k, v string) {
		if v = strings.TrimSpace(v); v != "" {
			labels[k] = v
		}
	}
	add(LabelAgent, agentName)
	add(LabelProject, ProjectName(workspace))
	add(LabelWorkItem, workItem)
	add(LabelFlowInstance, flowInstance)
	add(LabelFlowWorkerRun, flow.WorkerRunID)
	add(LabelFlowTeamID, flow.TeamID)
	add(LabelFlowProjectID, flow.ProjectID)
	return labels
}

// ProjectName returns the last element of workspace, reduced to letters,
// digits, '.', '_' and '-', or "" when there is none. It never returns a path.
func ProjectName(workspace string) string {
	workspace = strings.TrimSpace(workspace)
	if workspace == "" {
		return ""
	}
	base := filepath.Base(filepath.Clean(workspace))
	if base == "." || base == ".." || base == string(filepath.Separator) {
		return ""
	}
	var b strings.Builder
	for _, r := range base {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '_', r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	name := strings.Trim(b.String(), "-.")
	if len(name) > 128 {
		name = name[:128]
	}
	return name
}

// Tokens are a turn's token counts with the semantics of usage/*.jsonl:
// cached input tokens are part of Input, reasoning tokens part of Output.
// nil means not reported.
type Tokens struct {
	Input       *int
	Output      *int
	Total       *int
	CachedInput *int
	Reasoning   *int
}

// Turn describes a finished turn.
type Turn struct {
	AgentID         string
	AgentName       string
	Runtime         string // "adjutant-acp", "adjutant-native"
	Harness         string
	HarnessVersion  string
	Provider        string
	Account         string
	Model           string
	SessionID       string
	TurnID          string // a new ID when empty
	Status          string // "ok", "cancelled", "timeout", "error"
	Error           string // redacted; dropped when Status is "ok"
	Started         time.Time
	Finished        time.Time
	Tokens          *Tokens
	AdjutantVersion string
}

// TurnFinished queues a turn.finished event for t. It never blocks.
func (e *Emitter) TurnFinished(t Turn) {
	if !e.Wants(EventTurnFinished) {
		return
	}
	id := NewEventID()
	if t.Finished.IsZero() {
		t.Finished = e.now()
	}
	if t.TurnID == "" {
		t.TurnID = id
	}
	ev := TurnFinishedEvent(id, t, e.labels)
	e.emit(EventTurnFinished, id, t.Finished, ev)
}

// TurnFinishedEvent builds the turn.finished payload of event id.
func TurnFinishedEvent(id string, t Turn, labels map[string]string) *adjutantv1.TurnFinished {
	ev := &adjutantv1.TurnFinished{
		Meta:            meta(id, t.AgentName),
		AgentId:         t.AgentID,
		AgentName:       t.AgentName,
		Runtime:         t.Runtime,
		Harness:         t.Harness,
		HarnessVersion:  t.HarnessVersion,
		Provider:        t.Provider,
		Account:         t.Account,
		Model:           t.Model,
		SessionId:       t.SessionID,
		TurnId:          t.TurnID,
		Status:          t.Status,
		Labels:          mergeLabels(labels),
		AdjutantVersion: t.AdjutantVersion,
	}
	if ev.Status == "" {
		ev.Status = "ok"
	}
	if ev.Status != "ok" {
		ev.Error = t.Error
	}
	if !t.Finished.IsZero() {
		ev.FinishedAt = timestamppb.New(t.Finished)
	}
	if !t.Started.IsZero() {
		ev.StartedAt = timestamppb.New(t.Started)
		if !t.Finished.IsZero() && !t.Finished.Before(t.Started) {
			ev.Duration = durationpb.New(t.Finished.Sub(t.Started))
		}
	}
	if t.Tokens != nil {
		ev.Tokens = &adjutantv1.TokenCounts{
			InputTokens:       count(t.Tokens.Input),
			OutputTokens:      count(t.Tokens.Output),
			TotalTokens:       count(t.Tokens.Total),
			CachedInputTokens: count(t.Tokens.CachedInput),
			ReasoningTokens:   count(t.Tokens.Reasoning),
		}
	}
	return ev
}

// State describes the runner after a state change.
type State struct {
	AgentID         string
	AgentName       string
	Runtime         string
	PreviousState   string
	State           string
	Reason          string
	Since           time.Time
	OccurredAt      time.Time
	Ready           bool
	Healthy         bool
	UnhealthyReason string
	UnhealthySince  time.Time
	UnhealthyDetail string // redacted
	ProfileRevision int64
	AwaitingSignIn  bool
	BootError       string // redacted
	AdjutantVersion string
	// BackgroundTaskCount is the number of running background tasks at the
	// change; nil when the runner cannot tell. Names are never sent.
	BackgroundTaskCount *int
}

// AgentStateChanged queues an agent.state_changed event for s. It never blocks.
func (e *Emitter) AgentStateChanged(s State) {
	if !e.Wants(EventAgentStateChanged) {
		return
	}
	id := NewEventID()
	if s.OccurredAt.IsZero() {
		s.OccurredAt = e.now()
	}
	e.emit(EventAgentStateChanged, id, s.OccurredAt, AgentStateChangedEvent(id, s, e.labels))
}

// AgentStateChangedEvent builds the agent.state_changed payload of event id.
func AgentStateChangedEvent(id string, s State, labels map[string]string) *adjutantv1.AgentStateChanged {
	ev := &adjutantv1.AgentStateChanged{
		Meta:            meta(id, s.AgentName),
		AgentId:         s.AgentID,
		AgentName:       s.AgentName,
		Runtime:         s.Runtime,
		PreviousState:   s.PreviousState,
		State:           s.State,
		Ready:           s.Ready,
		Healthy:         s.Healthy,
		AwaitingSignIn:  s.AwaitingSignIn,
		BootError:       s.BootError,
		Reason:          s.Reason,
		Labels:          mergeLabels(labels),
		AdjutantVersion: s.AdjutantVersion,
	}
	if s.ProfileRevision > 0 {
		ev.ProfileRevision = uint32(min(s.ProfileRevision, math.MaxUint32))
	}
	if !s.Healthy {
		ev.UnhealthyReason = s.UnhealthyReason
		ev.UnhealthyDetail = s.UnhealthyDetail
		if !s.UnhealthySince.IsZero() {
			ev.UnhealthySince = timestamppb.New(s.UnhealthySince)
		}
	}
	if !s.Since.IsZero() {
		ev.Since = timestamppb.New(s.Since)
	}
	if !s.OccurredAt.IsZero() {
		ev.OccurredAt = timestamppb.New(s.OccurredAt)
	}
	if s.BackgroundTaskCount != nil {
		// The proto has no field for it (yet): it goes in the free-form metadata.
		if md, err := structpb.NewStruct(map[string]any{"background_task_count": float64(max(*s.BackgroundTaskCount, 0))}); err == nil {
			ev.Metadata = md
		}
	}
	return ev
}

// meta returns the EventMeta of event id; metadata.event_id repeats the
// webhook-id header so a stored body can be deduplicated too.
func meta(id, subject string) *commonv1.EventMeta {
	m := &commonv1.EventMeta{Source: Source, Subject: subject}
	if md, err := structpb.NewStruct(map[string]any{"event_id": id}); err == nil {
		m.Metadata = md
	}
	return m
}

func mergeLabels(labels map[string]string) map[string]string {
	if len(labels) == 0 {
		return nil
	}
	out := make(map[string]string, len(labels))
	for k, v := range labels {
		out[k] = v
	}
	return out
}

func count(n *int) *uint32 {
	if n == nil {
		return nil
	}
	v := uint32(min(max(*n, 0), math.MaxUint32))
	return &v
}
