// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Work-Fort/Adjutant/acp/internal/config"
	"github.com/Work-Fort/Adjutant/acp/internal/statefile"
)

// sessionStateFile is the file under ADJUTANT_STATE_DIR that names the live ACP
// session, for the next boot to continue it with session/load.
const sessionStateFile = "session-state.json"

// sessionState is the content of sessionStateFile. A session is continued only
// with the same harness, account, workspace and context window.
type sessionState struct {
	SessionID     string `json:"session_id"`
	Harness       string `json:"harness"`
	Account       string `json:"account"`
	Workspace     string `json:"workspace"`
	ContextWindow int    `json:"context_window"`
	// Bootstrapped tells that a turn with the bootstrap prompt completed.
	Bootstrapped bool      `json:"bootstrapped"`
	UpdatedAt    time.Time `json:"updated_at"`
}

// sessionStore keeps sessionStateFile. A nil sessionStore, which Flow workers
// have, does nothing.
type sessionStore struct {
	path string
	logf func(string, ...any)
}

func newSessionStore(cfg config.Config, logf func(string, ...any)) *sessionStore {
	if cfg.WorkerMode() || strings.TrimSpace(cfg.StateDir) == "" {
		return nil
	}
	return &sessionStore{path: filepath.Join(cfg.StateDir, sessionStateFile), logf: logf}
}

func sessionStateOf(cfg config.Config) sessionState {
	return sessionState{
		Harness:       cfg.Harness(),
		Account:       cfg.Account,
		Workspace:     cfg.Workspace,
		ContextWindow: cfg.ClaudeContextWindow,
	}
}

// save records session id of cfg.
func (s *sessionStore) save(cfg config.Config, id string, bootstrapped bool) {
	if s == nil || id == "" {
		return
	}
	st := sessionStateOf(cfg)
	st.SessionID, st.Bootstrapped, st.UpdatedAt = id, bootstrapped, time.Now().UTC().Truncate(time.Second)
	data, err := json.Marshal(st)
	if err == nil {
		err = statefile.Write(s.path, data)
	}
	if err != nil {
		s.logf("saving the ACP session failed; a restart may not continue it: %v", err)
	}
}

// load returns the session to continue with cfg. The record of a session that
// cfg cannot continue is removed.
func (s *sessionStore) load(cfg config.Config) (sessionState, bool) {
	if s == nil {
		return sessionState{}, false
	}
	data, err := os.ReadFile(s.path)
	if errors.Is(err, fs.ErrNotExist) {
		return sessionState{}, false
	}
	var st sessionState
	if err == nil {
		err = json.Unmarshal(data, &st)
	}
	if err != nil || st.SessionID == "" {
		s.clear("the saved session cannot be read")
		return sessionState{}, false
	}
	want := sessionStateOf(cfg)
	want.SessionID, want.Bootstrapped, want.UpdatedAt = st.SessionID, st.Bootstrapped, st.UpdatedAt
	if st != want {
		s.clear("the harness, account, workspace or context window changed")
		return sessionState{}, false
	}
	return st, true
}

// clear forgets the session, so that the next one is new.
func (s *sessionStore) clear(why string) {
	if s == nil {
		return
	}
	switch err := os.Remove(s.path); {
	case err == nil:
		s.logf("the saved ACP session is dropped: %s", why)
	case !errors.Is(err, fs.ErrNotExist):
		s.logf("removing the saved ACP session failed: %v", err)
	}
}
