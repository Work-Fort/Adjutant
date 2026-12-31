// SPDX-License-Identifier: Apache-2.0

// Package sharedhost runs the sessions of many agents, also of different
// Forts, in one process. A session exists only while its agent has work: an
// event wakes it, and after SleepAfter without any it writes a handoff note
// and is evicted from memory, as a standalone runner exits with idle.ExitCode.
// An agent that sleeps has no runner, no history and no goroutine.
//
// Events are durable before anything else happens to them and stay so until a
// turn that had them completed, or was cancelled by an emergency stop
// (Options.Gate). Without such a stop an event is therefore handled at least
// once, whatever happens to the session or the process in between.
package sharedhost

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/Work-Fort/Adjutant/native/internal/config"
	"github.com/Work-Fort/Adjutant/native/internal/hold"
	"github.com/Work-Fort/Adjutant/native/internal/loop"
)

const (
	defaultRetryDelay     = 5 * time.Second
	defaultMaxRetryDelay  = 15 * time.Minute
	defaultHandoffTimeout = 2 * time.Minute
)

// ErrClosed is returned for a Host that is closing.
var ErrClosed = errors.New("shared host: closed")

// Session configures one session, from its wake to its eviction. Nothing in
// it may be shared with another session if it is mutable.
type Session struct {
	Client       loop.Completer
	Model        string
	SystemPrompt string
	Config       config.Config
	// Tools are the tools of the session; nil means the control tools only.
	Tools *loop.ToolRegistry
	// Authorize is required: see loop.NewSharedHostRunner.
	Authorize loop.AuthorizationRefresher
	// SleepAfter is how long the session stays idle before it is evicted (0:
	// it is never evicted).
	SleepAfter time.Duration
}

// Options configures a Host.
type Options struct {
	Pending  PendingStore
	Handoffs HandoffStore
	// NewSession returns the configuration of a session that wakes. It runs on
	// the session's goroutine, concurrently for different sessions, and is
	// retried when it fails.
	NewSession func(ctx context.Context, key SessionKey) (Session, error)
	// WatcherStats, if set, returns the live watcher processes and connections
	// for Stats.
	WatcherStats func() (processes, connections int)
	// HandoffTimeout bounds writing a handoff note (default 2 minutes).
	HandoffTimeout time.Duration
	// RetryDelay is the wait after a first failure, such as a failed turn; it
	// doubles with each further one up to MaxRetryDelay (defaults 5 seconds and
	// 15 minutes). A new event ends the wait.
	RetryDelay, MaxRetryDelay time.Duration
	// Gate, if set, returns the gate that Hive pauses the agent of key with, nil
	// for none. It is called once per session, on its goroutine. Sessions may
	// share a gate, but Hive counts the revisions per Fort, so the agents of
	// different Forts need gates of their own unless one source pauses them
	// all. Feed a gate with hold.Gate.SetHivePause.
	//
	// While the gate is closed no session wakes, starts a turn or falls asleep;
	// events are stored and wait. An after-turn pause lets the running turn
	// finish. An emergency stop cancels it at once and drops its events: the
	// turn is not run again once the gate reopens.
	Gate func(key SessionKey) *hold.Gate
	// Logf receives one line per event of a session. Lines never hold the
	// content of an event or a note.
	Logf func(string, ...any)
}

// HostStats is a snapshot of a Host.
type HostStats struct {
	// ActiveSessions is the number of sessions in memory, also those that are
	// being evicted.
	ActiveSessions int
	// EvictedTotal counts the evictions of idle sessions.
	EvictedTotal       int64
	WatcherProcesses   int
	WatcherConnections int
}

// Host runs the sessions. It is safe for concurrent use.
type Host struct {
	opts   Options
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup // sessions and calls that may start one

	mu       sync.Mutex
	closed   bool
	sessions map[SessionKey]*session
	evicted  int64

	// Test hooks, called on the session's goroutine: right before it decides
	// whether to fall asleep, and once it did but still holds its slot.
	beforeFallAsleep, duringEviction func(SessionKey)
}

// NewHost returns a Host without sessions. Call ResumePending once to wake the
// agents with events left by an earlier Host, and Close at the end.
func NewHost(opts Options) (*Host, error) {
	if opts.Pending == nil || opts.Handoffs == nil || opts.NewSession == nil {
		return nil, errors.New("shared host: Pending, Handoffs and NewSession are required")
	}
	if opts.HandoffTimeout <= 0 {
		opts.HandoffTimeout = defaultHandoffTimeout
	}
	if opts.RetryDelay <= 0 {
		opts.RetryDelay = defaultRetryDelay
	}
	if opts.MaxRetryDelay <= 0 {
		opts.MaxRetryDelay = defaultMaxRetryDelay
	}
	if opts.Logf == nil {
		opts.Logf = func(string, ...any) {}
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Host{opts: opts, ctx: ctx, cancel: cancel, sessions: map[SessionKey]*session{}}, nil
}

// enter registers a call that Close waits for. Call leave at its end.
func (h *Host) enter() (leave func(), err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return nil, ErrClosed
	}
	h.wg.Add(1)
	return h.wg.Done, nil
}

// Deliver stores event durably and wakes the agent of key. Once it returned
// nil, the event is handled even if the process stops now. An event whose ID
// is pending already is not added again, but wakes the agent if it sleeps.
func (h *Host) Deliver(ctx context.Context, key SessionKey, event Event) error {
	if err := errors.Join(key.validate(), event.validate()); err != nil {
		return err
	}
	leave, err := h.enter()
	if err != nil {
		return err
	}
	defer leave()
	// Stored before the session is looked at: a session that is just being
	// evicted looks at the store after it gave up its slot (see evict).
	added, err := h.opts.Pending.Put(ctx, key, event)
	if err != nil {
		return fmt.Errorf("deliver event: %w", err)
	}
	h.wake(key, added)
	return nil
}

// ResumePending wakes every agent with pending events. With an error it still
// woke those it could read.
func (h *Host) ResumePending(ctx context.Context) error {
	leave, err := h.enter()
	if err != nil {
		return err
	}
	defer leave()
	keys, err := h.opts.Pending.Keys(ctx)
	for _, key := range keys {
		h.wake(key, false)
	}
	return err
}

// wake starts the session of key unless it has one, which is told to look at
// the store if news is set.
func (h *Host) wake(key SessionKey, news bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if s := h.sessions[key]; s != nil {
		if news {
			select {
			case s.notify <- struct{}{}:
			default: // it is told already
			}
		}
		return
	}
	if h.closed {
		return // the event waits in the store for the next Host
	}
	s := newSession(h, key)
	h.sessions[key] = s
	h.wg.Go(s.run)
}

// release frees the slot of s.
func (h *Host) release(s *session, evicted bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.sessions, s.key)
	if evicted {
		h.evicted++
	}
}

// evict ends s, which fell asleep, and wakes its agent again if an event
// arrived meanwhile. The slot is free before the store is read: an event that
// is stored later finds no session and starts one itself, and an earlier one
// is seen here. No lock is held while reading, so a slow store does not hold
// up the other sessions; wake decides under the lock, so only one starts.
func (h *Host) evict(s *session) {
	h.release(s, true)
	events, err := h.opts.Pending.List(h.ctx, s.key)
	if err != nil {
		// Unknown: a fresh session tries again rather than leaving an event.
		s.logf("reading the pending events after the eviction failed: %v", err)
	}
	if err != nil || len(events) > 0 {
		h.wake(s.key, false)
	}
}

// InvalidateAuthorization tells the session of key that its authorization may
// have changed, such as when Hive pushed that: its next tool call or turn
// refreshes the authorization first, however fresh the last one is. It does
// nothing for an agent that sleeps, which refreshes when it wakes. It may be
// called on any goroutine and does not wait for the session.
func (h *Host) InvalidateAuthorization(key SessionKey) {
	h.mu.Lock()
	s := h.sessions[key]
	h.mu.Unlock()
	if s != nil {
		s.invalidate()
	}
}

// WatcherStats returns the live watcher processes and connections, 0 without
// Options.WatcherStats.
func (h *Host) WatcherStats() (processes, connections int) {
	if h.opts.WatcherStats == nil {
		return 0, 0
	}
	return h.opts.WatcherStats()
}

// Stats returns the current numbers.
func (h *Host) Stats() HostStats {
	var stats HostStats
	stats.WatcherProcesses, stats.WatcherConnections = h.WatcherStats()
	h.mu.Lock()
	defer h.mu.Unlock()
	stats.ActiveSessions, stats.EvictedTotal = len(h.sessions), h.evicted
	return stats
}

// Close stops every session, cutting off running turns, and waits for them
// until ctx is done. Events without a completed turn stay pending. It writes
// no handoff notes: a session that is not asleep loses its conversation.
func (h *Host) Close(ctx context.Context) error {
	h.mu.Lock()
	h.closed = true
	h.mu.Unlock()
	h.cancel()
	done := make(chan struct{})
	go func() {
		h.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("shared host: sessions still running: %w", ctx.Err())
	}
}
