// SPDX-License-Identifier: Apache-2.0

// Package usagelog records token counts and plan limits separately under
// ADJUTANT_STATE_DIR.
package usagelog

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Work-Fort/Adjutant/native/internal/llm"
)

// Dir is the directory of the log files below the state directory.
const Dir = "usage"

// Entry is one line of the log. Cached tokens are part of the input tokens,
// reasoning tokens part of the output tokens. Counts that the provider did not
// report are absent.
type Entry struct {
	Time            time.Time `json:"time"`
	ResponseID      string    `json:"response_id,omitempty"`
	SessionID       string    `json:"session_id"`
	Provider        string    `json:"provider"`
	Account         string    `json:"account,omitempty"`
	Model           string    `json:"model"`
	InputTokens     *int      `json:"input_tokens,omitempty"`
	CachedTokens    *int      `json:"cached_input_tokens,omitempty"`
	OutputTokens    *int      `json:"output_tokens,omitempty"`
	ReasoningTokens *int      `json:"reasoning_tokens,omitempty"`
	// CompactionInputTokens and CompactionOutputTokens are those of a
	// provider-side compaction step before the response (billed on top of
	// input_tokens / output_tokens); absent without one.
	CompactionInputTokens  *int `json:"compaction_input_tokens,omitempty"`
	CompactionOutputTokens *int `json:"compaction_output_tokens,omitempty"`
	Attribution
}

// Attribution says who and what a line belongs to, as known when it was
// written. The names are those of workfort.allot.v1.UsageAttribution. Unknown
// values are absent, never guessed. It is not proof of identity: never use it
// for authorization.
type Attribution struct {
	AgentID         string `json:"agent_id,omitempty"` // Hive's stable agent ID, never a name
	Runtime         string `json:"runtime,omitempty"`
	FlowTeamID      string `json:"flow_team_id,omitempty"`
	FlowProjectID   string `json:"flow_project_id,omitempty"`
	FlowInstanceID  string `json:"flow_instance_id,omitempty"`
	FlowWorkItemID  string `json:"flow_work_item_id,omitempty"`
	FlowWorkerRunID string `json:"flow_worker_run_id,omitempty"`
	TurnID          string `json:"turn_id,omitempty"` // that of the turn.finished webhook; absent outside a turn
}

// AttributionFromEnv returns the attribution of runtime with what Flow set in
// the FLOW_* variables, trimmed.
func AttributionFromEnv(runtime string, getenv func(string) string) Attribution {
	get := func(name string) string { return strings.TrimSpace(getenv(name)) }
	return Attribution{
		Runtime:         runtime,
		FlowTeamID:      get("FLOW_TEAM_ID"),
		FlowProjectID:   get("FLOW_PROJECT_ID"),
		FlowInstanceID:  get("FLOW_INSTANCE_ID"),
		FlowWorkItemID:  get("FLOW_WORK_ITEM_ID"),
		FlowWorkerRunID: get("FLOW_WORKER_RUN_ID"),
	}
}

// Log appends to one file per UTC month.
type Log struct {
	stateDir string
	base     Entry
	logf     func(format string, args ...any)
	now      func() time.Time
}

// New returns a Log with a new session ID.
func New(stateDir, provider, account, model string, logf func(string, ...any)) *Log {
	return &Log{
		stateDir: stateDir,
		base:     Entry{SessionID: rand.Text(), Provider: provider, Account: account, Model: model},
		logf:     logf,
		now:      time.Now,
	}
}

// SessionID returns the session_id of the log's entries.
func (l *Log) SessionID() string { return l.base.SessionID }

// Retarget sets the provider, account and model of later entries, after the
// runner switched to another profile. The session ID stays.
func (l *Log) Retarget(provider, account, model string) {
	l.base.Provider, l.base.Account, l.base.Model = provider, account, model
}

// SetAttribution sets the attribution of later entries.
func (l *Log) SetAttribution(a Attribution) { l.base.Attribution = a }

// SetAgentID sets the agent ID of later entries, after Hive's provisioning was
// fetched again. Empty leaves it out.
func (l *Log) SetAgentID(id string) { l.base.AgentID = strings.TrimSpace(id) }

// SetTurnID sets the turn ID of later entries. Empty, for calls outside a
// turn, leaves it out.
func (l *Log) SetTurnID(id string) { l.base.TurnID = id }

// Append records resp. A failure is only logged.
func (l *Log) Append(resp llm.ChatResponse) {
	e := l.base
	e.Time = l.now().UTC()
	if resp.PlanLimit != nil {
		// Keep limits out of token-only readers, even when a failed stream
		// also reports billable usage.
		event := struct {
			Entry
			llm.PlanLimit
		}{e, *resp.PlanLimit}
		if err := write(filepath.Join(l.stateDir, "limits"), e.Time, event); err != nil {
			l.logf("plan limit not recorded: %v", err)
		}
		if !resp.Usage.Reported {
			return
		}
	}
	e.ResponseID = resp.ID
	if u := resp.Usage; u.Reported {
		e.InputTokens, e.OutputTokens = &u.PromptTokens, &u.CompletionTokens
		e.CachedTokens, e.ReasoningTokens = u.CachedTokens, u.ReasoningTokens
		if u.CompactionPromptTokens > 0 || u.CompactionCompletionTokens > 0 {
			e.CompactionInputTokens, e.CompactionOutputTokens = &u.CompactionPromptTokens, &u.CompactionCompletionTokens
		}
	}
	if err := write(filepath.Join(l.stateDir, Dir), e.Time, e); err != nil {
		l.logf("token usage not recorded: %v", err)
	}
}

func write(dir string, at time.Time, e any) error {
	line, err := json.Marshal(e)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(dir, at.Format("2006-01")+".jsonl"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(append(line, '\n')) // one write, so that lines of two runners never mix
	return errors.Join(err, f.Close())
}
