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
