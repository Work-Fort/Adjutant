// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"

	"github.com/Work-Fort/Adjutant/native/pkg/sharedhost"
)

// daemon runs the agents of a configuration, which apply replaces.
type daemon struct {
	logf    func(string, ...any)
	host    *sharedhost.Host
	cursors sharedhost.CursorStore
	notes   *grantedNotes

	mu     sync.Mutex
	conf   *fileConfig
	agents map[sharedhost.SessionKey]agentConfig
	gates  map[string]*sharedhost.Gate // by Fort ID

	// Only for apply and close, which do not run at the same time.
	revision uint64 // of the pauses
	paused   map[string]sharedhost.PauseMode
	watches  map[sharedhost.SessionKey]watch
}

// watch is the connection of one agent. Each has a watcher of its own, so that
// it can be closed and waited for alone.
type watch struct {
	endpoint endpoint
	watcher  *sharedhost.SharkfinWatcher
}

// newDaemon returns a daemon without agents. Its state is in files below
// stateDir, or in memory if that is empty.
func newDaemon(stateDir string, logf func(string, ...any)) (*daemon, error) {
	d := &daemon{
		logf: logf, conf: &fileConfig{},
		agents:  map[sharedhost.SessionKey]agentConfig{},
		gates:   map[string]*sharedhost.Gate{},
		paused:  map[string]sharedhost.PauseMode{},
		watches: map[sharedhost.SessionKey]watch{},
	}
	var pending sharedhost.PendingStore = sharedhost.NewMemPendingStore()
	var notes sharedhost.HandoffStore = sharedhost.NewMemHandoffStore()
	d.cursors = sharedhost.NewMemCursorStore()
	if stateDir != "" {
		pending = sharedhost.NewFilePendingStore(filepath.Join(stateDir, "pending"))
		notes = sharedhost.NewFileHandoffStore(filepath.Join(stateDir, "handoff"))
		d.cursors = sharedhost.NewFileCursorStore(filepath.Join(stateDir, "cursor"))
	}
	d.notes = &grantedNotes{HandoffStore: notes, current: d.readGrant, granted: map[sharedhost.SessionKey]string{}}
	var err error
	d.host, err = sharedhost.NewHost(sharedhost.Options{
		Pending: pending, Handoffs: d.notes, NewSession: d.newSession, Logf: logf,
		Gate: func(key sharedhost.SessionKey) *sharedhost.Gate { return d.gate(key.FortID) },
	})
	return d, err
}

// gate returns the gate of a Fort. It has no store: the configuration says
// after a restart what is paused.
func (d *daemon) gate(fort string) *sharedhost.Gate {
	d.mu.Lock()
	defer d.mu.Unlock()
	g := d.gates[fort]
	if g == nil {
		g = sharedhost.NewGate(sharedhost.GateOptions{Logf: d.logf})
		d.gates[fort] = g
	}
	return g
}

func (d *daemon) agent(key sharedhost.SessionKey) (*fileConfig, agentConfig, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	a, ok := d.agents[key]
	return d.conf, a, ok
}

func (d *daemon) readGrant(key sharedhost.SessionKey) string {
	_, a, _ := d.agent(key)
	return a.readGrant()
}

var errNotConfigured = errors.New("the agent is not in the configuration")

func (d *daemon) newSession(_ context.Context, key sharedhost.SessionKey) (sharedhost.Session, error) {
	conf, a, ok := d.agent(key)
	if !ok {
		return sharedhost.Session{}, errNotConfigured
	}
	settings, client, err := conf.model(a)
	if err != nil {
		return sharedhost.Session{}, err
	}
	tools, err := a.tools()
	if err != nil {
		return sharedhost.Session{}, err
	}
	return sharedhost.Session{
		Client: client, Model: settings.OpenAIModel, SystemPrompt: a.SystemPrompt, Config: settings,
		Tools: tools, Authorize: d.authorizer(a), SleepAfter: a.sleepAfter,
	}, nil
}

// authorizer returns the refresher of a session that starts with a. It gives
// the prompt and the tools of the current configuration. An agent that was
// removed, or whose repository access was taken away or replaced, loses its
// conversation.
func (d *daemon) authorizer(a agentConfig) sharedhost.AuthorizationRefresher {
	key, removed := a.key(), false
	return func(context.Context) (sharedhost.Authorization, error) {
		_, now, ok := d.agent(key)
		if !ok {
			removed = true
			return sharedhost.Authorization{}, errNotConfigured
		}
		auth := sharedhost.Authorization{SystemPrompt: now.SystemPrompt}
		if !now.sameTools(a) { // else the connections of the old ones live on
			tools, err := now.tools()
			if err != nil {
				return sharedhost.Authorization{}, err
			}
			auth.Tools = tools
		}
		auth.Revoked = removed || a.Combine != nil && !equal(a.Combine, now.Combine)
		a, removed = now, false
		d.notes.grant(key, a.readGrant())
		return auth, nil
	}
}

// apply switches to conf without touching the agents that stay the same. Model
// settings and sleep_after count from the next wake of an agent, everything
// else at once.
func (d *daemon) apply(ctx context.Context, conf *fileConfig) {
	agents := make(map[sharedhost.SessionKey]agentConfig, len(conf.Agents))
	for _, a := range conf.Agents {
		agents[a.key()] = a
	}
	d.mu.Lock()
	before := d.agents
	d.conf, d.agents = conf, agents
	d.mu.Unlock()

	d.applyPauses(ctx, conf.Paused)
	for key := range before {
		d.host.InvalidateAuthorization(key)
	}
	for key, w := range d.watches {
		if a, ok := agents[key]; !ok || *a.Sharkfin != w.endpoint {
			w.watcher.Close()
			delete(d.watches, key)
		}
	}
	for key := range before {
		if _, ok := agents[key]; ok {
			continue
		}
		d.logf("%s: removed", key)
		if err := d.notes.Delete(ctx, key); err != nil {
			d.logf("%s: removing the handoff note failed: %v", key, err)
		}
	}
	for key, a := range agents {
		if _, ok := d.watches[key]; ok {
			continue
		}
		if err := d.watch(a); err != nil {
			d.logf("%s: %v", key, err)
		}
	}
}

func (d *daemon) applyPauses(ctx context.Context, paused map[string]sharedhost.PauseMode) {
	forts := map[string]bool{}
	for fort := range d.paused {
		forts[fort] = true
	}
	for fort := range paused {
		forts[fort] = true
	}
	for fort := range forts {
		mode := paused[fort]
		if mode == d.paused[fort] {
			continue
		}
		d.revision++
		d.gate(fort).SetHivePause(ctx, sharedhost.HivePause{Paused: mode != "", Mode: mode, Revision: d.revision})
	}
	d.paused = paused
}

func (d *daemon) watch(a agentConfig) error {
	tlsConfig, err := a.Sharkfin.tls()
	if err != nil {
		return err
	}
	watcher, err := sharedhost.NewSharkfinWatcher(sharedhost.SharkfinOptions{Cursors: d.cursors, Logf: d.logf})
	if err != nil {
		return err
	}
	// Until its watcher is closed.
	err = watcher.Watch(context.Background(), d.host, sharedhost.SharkfinSubscription{
		Key: a.key(), URL: a.Sharkfin.URL, TLS: tlsConfig, Token: a.Sharkfin.token(),
	})
	if err != nil {
		return err
	}
	d.watches[a.key()] = watch{*a.Sharkfin, watcher}
	return nil
}

// close stops everything. Messages without a completed turn stay pending.
func (d *daemon) close(ctx context.Context) error {
	for _, w := range d.watches {
		w.watcher.Close()
	}
	return d.host.Close(ctx)
}

// grantedNotes stores each note with the read grant of the session that wrote
// it, and returns it only while the agent still has that grant. So a note does
// not survive a grant that was taken away while the agent slept or the daemon
// was stopped.
type grantedNotes struct {
	sharedhost.HandoffStore
	current func(sharedhost.SessionKey) string

	mu      sync.Mutex
	granted map[sharedhost.SessionKey]string // as last authorized
}

func (n *grantedNotes) grant(key sharedhost.SessionKey, grant string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.granted[key] = grant
}

// Save stores a note. The session refreshed its authorization to write it.
func (n *grantedNotes) Save(ctx context.Context, key sharedhost.SessionKey, note string) error {
	n.mu.Lock()
	grant := n.granted[key]
	n.mu.Unlock()
	return n.HandoffStore.Save(ctx, key, grant+"\n"+note)
}

func (n *grantedNotes) Load(ctx context.Context, key sharedhost.SessionKey) (string, bool, error) {
	stored, ok, err := n.HandoffStore.Load(ctx, key)
	if err != nil || !ok {
		return "", false, err
	}
	grant, note, _ := strings.Cut(stored, "\n")
	if grant == "" || grant == n.current(key) {
		return note, true, nil
	}
	if err := n.Delete(ctx, key); err != nil {
		return "", false, fmt.Errorf("remove the handoff note of a revoked grant: %w", err)
	}
	return "", false, nil
}
