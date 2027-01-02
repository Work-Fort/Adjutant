// SPDX-License-Identifier: Apache-2.0

package sharedhost

import (
	"context"
	"maps"
	"slices"
	"sync"
)

// The Mem stores keep everything in memory and never touch a disk, so a
// stateless (Cloud) host can run with them. What they hold is shared only by
// the users of one store and ends with the process: they do not give the
// durability that PendingStore, HandoffStore and CursorStore ask for. A Cloud
// deployment that must not lose events, notes or cursors in a restart needs
// implementations backed by a database or by Hive.

// MemPendingStore is a PendingStore in memory. The zero value is ready to use.
type MemPendingStore struct {
	mu     sync.Mutex
	events map[SessionKey][]Event // no empty lists
}

// NewMemPendingStore returns an empty store.
func NewMemPendingStore() *MemPendingStore { return &MemPendingStore{} }

// Put implements PendingStore.
func (s *MemPendingStore) Put(_ context.Context, key SessionKey, event Event) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if slices.ContainsFunc(s.events[key], func(e Event) bool { return e.ID == event.ID }) {
		return false, nil
	}
	if s.events == nil {
		s.events = map[SessionKey][]Event{}
	}
	s.events[key] = append(s.events[key], event)
	return true, nil
}

// List implements PendingStore. The caller owns the result.
func (s *MemPendingStore) List(_ context.Context, key SessionKey) ([]Event, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.events[key]), nil
}

// Commit implements PendingStore.
func (s *MemPendingStore) Commit(_ context.Context, key SessionKey, ids ...string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	left := slices.DeleteFunc(s.events[key], func(e Event) bool { return slices.Contains(ids, e.ID) })
	if len(left) == 0 {
		delete(s.events, key) // a session without events costs nothing
	} else {
		s.events[key] = left
	}
	return nil
}

// Keys implements PendingStore.
func (s *MemPendingStore) Keys(context.Context) ([]SessionKey, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Collect(maps.Keys(s.events)), nil
}

// MemHandoffStore is a HandoffStore in memory. The zero value is ready to use.
type MemHandoffStore struct{ notes memMap[string] }

// NewMemHandoffStore returns an empty store.
func NewMemHandoffStore() *MemHandoffStore { return &MemHandoffStore{} }

// Load implements HandoffStore.
func (s *MemHandoffStore) Load(_ context.Context, key SessionKey) (string, bool, error) {
	note, ok := s.notes.load(key)
	return note, ok, nil
}

// Save implements HandoffStore.
func (s *MemHandoffStore) Save(_ context.Context, key SessionKey, note string) error {
	s.notes.save(key, note)
	return nil
}

// Delete implements HandoffStore.
func (s *MemHandoffStore) Delete(_ context.Context, key SessionKey) error {
	s.notes.remove(key)
	return nil
}

// MemCursorStore is a CursorStore in memory. The zero value is ready to use.
type MemCursorStore struct{ ids memMap[int64] }

// NewMemCursorStore returns an empty store.
func NewMemCursorStore() *MemCursorStore { return &MemCursorStore{} }

// Load implements CursorStore.
func (s *MemCursorStore) Load(_ context.Context, key SessionKey) (int64, bool, error) {
	id, ok := s.ids.load(key)
	return id, ok, nil
}

// Save implements CursorStore.
func (s *MemCursorStore) Save(_ context.Context, key SessionKey, id int64) error {
	s.ids.save(key, id)
	return nil
}

// memMap has one value per session.
type memMap[V any] struct {
	mu sync.Mutex
	m  map[SessionKey]V
}

func (m *memMap[V]) load(key SessionKey) (V, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	v, ok := m.m[key]
	return v, ok
}

func (m *memMap[V]) save(key SessionKey, v V) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.m == nil {
		m.m = map[SessionKey]V{}
	}
	m.m[key] = v
}

func (m *memMap[V]) remove(key SessionKey) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.m, key)
}
