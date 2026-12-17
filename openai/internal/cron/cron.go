// SPDX-License-Identifier: Apache-2.0

// Package cron wakes the agent on schedules it sets itself. The runner owns the
// timer, so nothing waits in the agent: when a schedule fires, the runner queues
// a notice with the saved prompt.
//
// The agent uses the `adjutant cron` CLI (see RunCLI), which talks to the runner
// over the control socket. With FLOW_URL set, Flow keeps the schedules instead
// and the CLI calls Flow's schedule API; the runner then gets the firings as
// wakes (see package flowclient) and runs no timer of its own.
package cron

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Work-Fort/Adjutant/openai/internal/statefile"
)

const (
	// StateFile is the file under ADJUTANT_STATE_DIR holding the schedules.
	StateFile = "cron.json"
	// DefaultMaxWait is how often the wall clock is checked at least. A timer
	// alone would be late after the clock was set or the VM was paused.
	DefaultMaxWait = time.Minute
	// MinLead is how far ahead a one-time reminder must be at least.
	MinLead = time.Minute
)

// Schedule is a reminder. Exactly one of Every, Expr and At is set; with At it
// fires once and is removed then.
type Schedule struct {
	ID        string        `json:"id"`
	Name      string        `json:"name,omitempty"`
	Every     time.Duration `json:"every,omitempty"`
	Expr      string        `json:"schedule,omitempty"` // cron expression, UTC
	At        time.Time     `json:"at,omitzero"`        // one-time reminder
	Prompt    string        `json:"prompt"`
	CreatedAt time.Time     `json:"created_at"`
	Next      time.Time     `json:"next"`
	LastFired time.Time     `json:"last_fired,omitzero"`

	expr *expr
}

// Notices is the saved queue of notices for the agent. A notice is identified
// by how it starts, so the queue alone knows what is undelivered, also after a
// restart.
type Notices interface {
	Push(notice string)
	// Has reports whether a notice with this prefix is not delivered yet.
	Has(prefix string) bool
	// Drop removes the queued notices with this prefix.
	Drop(prefix string)
}

// Options configures a Manager.
type Options struct {
	StateDir       string
	MaxSchedules   int           // <= 0 disables schedules; saved ones do not fire
	MinInterval    time.Duration // between two firings of a schedule
	MaxPromptBytes int
	Notices        Notices
	Now            func() time.Time // default time.Now
	MaxWait        time.Duration    // default DefaultMaxWait
	Logf           func(string, ...any)
}

// Manager owns the schedules. It is safe for concurrent use.
type Manager struct {
	opts    Options
	path    string
	changed chan struct{} // wakes the timer loop
	stop    context.CancelFunc
	wg      sync.WaitGroup

	mu        sync.Mutex
	schedules []*Schedule // oldest first
}

var validName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// Open resumes the saved schedules. A schedule that should have fired while the
// runner was down fires once, before Open returns.
func Open(opts Options) *Manager {
	if opts.Logf == nil {
		opts.Logf = func(string, ...any) {}
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.MaxWait <= 0 {
		opts.MaxWait = DefaultMaxWait
	}
	ctx, stop := context.WithCancel(context.Background())
	m := &Manager{
		opts:    opts,
		path:    filepath.Join(opts.StateDir, StateFile),
		changed: make(chan struct{}, 1),
		stop:    stop,
	}
	m.load()
	if opts.MaxSchedules <= 0 {
		if len(m.schedules) > 0 {
			opts.Logf("cron: schedules are disabled; %d saved schedule(s) will not fire", len(m.schedules))
		}
		return m
	}
	wait := m.fireDue()
	m.wg.Go(func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-m.changed:
			case <-time.After(wait):
			}
			wait = m.fireDue()
		}
	})
	return m
}

// Close stops the timer. Schedules stay saved for the next boot. A nil Manager
// does nothing.
func (m *Manager) Close() {
	if m == nil {
		return
	}
	m.stop()
	m.wg.Wait()
}

// now returns the wall clock without a monotonic reading, which would hide
// clock changes.
func (m *Manager) now() time.Time { return m.opts.Now().UTC().Round(0) }

// Once reports whether the schedule is a one-time reminder.
func (s *Schedule) Once() bool { return !s.At.IsZero() }

// after returns the first firing after t.
func (s *Schedule) after(t time.Time) time.Time {
	if s.expr != nil {
		return s.expr.next(t)
	}
	return s.CreatedAt.Add((t.Sub(s.CreatedAt)/s.Every + 1) * s.Every)
}

// fireDue queues a notice for every due schedule and returns how long to wait
// before the next call. A one-time reminder is removed once it fired.
func (m *Manager) fireDue() time.Duration {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	wait, dirty := m.opts.MaxWait, false
	kept := m.schedules[:0:0]
	for _, s := range m.schedules {
		due := s.Next
		if s.Once() {
			if now.Before(due) {
				kept = append(kept, s)
				wait = min(wait, due.Sub(now))
				continue
			}
			dirty = true
			// Queued before a crash that kept it from being removed: it fired.
			if !m.opts.Notices.Has(noticePrefix(s.ID)) {
				m.opts.Logf("cron: %s fired once and is removed", s.label())
				m.opts.Notices.Push(s.notice(due, now))
			}
			continue
		}
		kept = append(kept, s)
		// All firings missed until now count as this one. Taking an earlier next
		// also repairs a time saved while the clock was wrong.
		next := s.after(now)
		if fired := !now.Before(due); fired || next.Before(due) {
			s.Next, dirty = next, true
			switch {
			case !fired:
			case m.opts.Notices.Has(noticePrefix(s.ID)):
				m.opts.Logf("cron: %s skipped; its previous reminder is not delivered yet", s.label())
			default:
				// Saved by the queue before the new Next is. After a crash in
				// between, the next boot finds the notice there.
				m.opts.Logf("cron: %s fired", s.label())
				m.opts.Notices.Push(s.notice(due, now))
				s.LastFired = now
			}
		}
		wait = min(wait, s.Next.Sub(now))
	}
	m.schedules = kept
	if dirty {
		_ = m.saveLocked()
	}
	return wait
}

// Add saves a new repeating schedule. Exactly one of every and expression must
// be set.
func (m *Manager) Add(name string, every time.Duration, expression, prompt string) (Schedule, error) {
	prompt, err := m.check(name, prompt)
	if err != nil {
		return Schedule{}, err
	}
	if (every != 0) == (expression != "") {
		return Schedule{}, errors.New("give either an interval or a cron expression")
	}
	now := m.now()
	s := &Schedule{ID: newID(), Name: name, Every: every, Expr: expression, Prompt: prompt, CreatedAt: now}
	gap := every
	if expression != "" {
		if s.expr, err = parseExpr(expression); err != nil {
			return Schedule{}, err
		}
		if gap, err = s.expr.minGap(now); err != nil {
			return Schedule{}, err
		}
	}
	if gap < m.opts.MinInterval {
		return Schedule{}, fmt.Errorf("the schedule fires every %s at its shortest; the minimum is %s", gap, m.opts.MinInterval)
	}
	s.Next = s.after(now)
	return m.insert(s)
}

// AddOnce saves a one-time reminder that fires at the given time, at least
// MinLead from now, and is removed then.
func (m *Manager) AddOnce(name string, at time.Time, prompt string) (Schedule, error) {
	prompt, err := m.check(name, prompt)
	if err != nil {
		return Schedule{}, err
	}
	now := m.now()
	at = at.UTC().Round(0)
	if at.Sub(now) < MinLead {
		return Schedule{}, fmt.Errorf("a one-time reminder must be at least %s ahead; %s is not", shortDuration(MinLead), stamp(at))
	}
	return m.insert(&Schedule{ID: newID(), Name: name, At: at, Prompt: prompt, CreatedAt: now, Next: at})
}

// check validates what all schedules have and returns the trimmed prompt.
func (m *Manager) check(name, prompt string) (string, error) {
	prompt = strings.TrimSpace(prompt)
	switch {
	case m.opts.MaxSchedules <= 0:
		return "", errors.New("schedules are disabled (ADJUTANT_CRON_MAX_SCHEDULES)")
	case prompt == "":
		return "", errors.New("prompt must not be empty")
	case len(prompt) > m.opts.MaxPromptBytes:
		return "", fmt.Errorf("prompt is longer than %d bytes; put the details in a file and refer to it", m.opts.MaxPromptBytes)
	case name != "" && !validName.MatchString(name):
		return "", errors.New("a name has at most 64 characters of A-Z a-z 0-9 . _ - and starts with a letter or digit")
	}
	return prompt, nil
}

// insert saves s within the limit and wakes the timer.
func (m *Manager) insert(s *Schedule) (Schedule, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if n := len(m.schedules); n >= m.opts.MaxSchedules {
		return Schedule{}, fmt.Errorf("there are already %d schedules (limit %d); remove one first", n, m.opts.MaxSchedules)
	}
	m.schedules = append(m.schedules, s)
	if err := m.saveLocked(); err != nil {
		m.schedules = m.schedules[:len(m.schedules)-1]
		return Schedule{}, fmt.Errorf("save schedule: %w", err)
	}
	m.opts.Logf("cron: added %s, %s, first at %s", s.label(), s.timing(), stamp(s.Next))
	select {
	case m.changed <- struct{}{}:
	default:
	}
	return *s, nil
}

// List returns the schedules, oldest first.
func (m *Manager) List() []Schedule {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Schedule, len(m.schedules))
	for i, s := range m.schedules {
		out[i] = *s
	}
	return out
}

// Remove deletes a schedule and its reminder, if that is still queued.
func (m *Manager) Remove(id string) (Schedule, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	i := slices.IndexFunc(m.schedules, func(s *Schedule) bool { return s.ID == id })
	if i < 0 {
		return Schedule{}, fmt.Errorf("no such schedule: %s (see `adjutant cron list`)", id)
	}
	s := m.schedules[i]
	m.schedules = slices.Delete(m.schedules, i, i+1)
	if err := m.saveLocked(); err != nil {
		m.schedules = slices.Insert(m.schedules, i, s)
		return Schedule{}, fmt.Errorf("save schedules: %w", err)
	}
	m.opts.Notices.Drop(noticePrefix(id))
	m.opts.Logf("cron: removed %s", s.label())
	return *s, nil
}

// load reads StateFile. An undecodable file is moved aside, not overwritten.
func (m *Manager) load() {
	data, err := os.ReadFile(m.path)
	if errors.Is(err, fs.ErrNotExist) {
		return
	}
	var saved []*Schedule
	if err == nil {
		err = json.Unmarshal(data, &saved)
	}
	for _, s := range saved {
		if err != nil {
			break
		}
		switch {
		case s == nil || s.ID == "" || s.Next.IsZero():
			err = errors.New("incomplete schedule")
		case s.Once():
			if s.Every != 0 || s.Expr != "" || !s.Next.Equal(s.At) {
				err = fmt.Errorf("schedule %s has more than one timing", s.ID)
			}
		case s.Expr != "":
			if s.expr, err = parseExpr(s.Expr); err == nil {
				_, err = s.expr.minGap(s.Next)
			}
		case s.Every <= 0:
			err = fmt.Errorf("schedule %s has no timing", s.ID)
		}
	}
	if err != nil {
		aside := fmt.Sprintf("%s.unreadable-%d", m.path, time.Now().UnixNano())
		m.opts.Logf("cron: cannot load %s, keeping it as %s: %v", m.path, aside, err)
		if err := os.Rename(m.path, aside); err != nil {
			m.opts.Logf("cron: %v", err)
		}
		return
	}
	m.schedules = saved
}

// saveLocked replaces StateFile atomically. A failure is logged and returned.
func (m *Manager) saveLocked() error {
	data, err := json.Marshal(m.schedules)
	if err == nil {
		err = statefile.Write(m.path, data)
	}
	if err != nil {
		m.opts.Logf("cron: saving the schedules failed: %v", err)
	}
	return err
}

func newID() string {
	b := make([]byte, 4)
	_, _ = rand.Read(b) // never fails
	return "cron-" + hex.EncodeToString(b)
}

// WarnLegacy logs once if stateDir holds local schedules that do not fire
// because Flow keeps the schedules (FLOW_URL is set).
func WarnLegacy(stateDir string, logf func(string, ...any)) {
	data, err := os.ReadFile(filepath.Join(stateDir, StateFile))
	if err != nil {
		return
	}
	var saved []json.RawMessage
	if json.Unmarshal(data, &saved) == nil && len(saved) == 0 {
		return
	}
	logf("cron: FLOW_URL is set, so Flow keeps the schedules; the %d local schedule(s) in %s do not fire. Add them again with `adjutant cron add` and remove the file.", len(saved), filepath.Join(stateDir, StateFile))
}
