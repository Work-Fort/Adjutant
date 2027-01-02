// SPDX-License-Identifier: Apache-2.0

package sharedhost

import (
	"slices"
	"strconv"
	"sync"
	"testing"
)

var (
	_ PendingStore = (*MemPendingStore)(nil)
	_ HandoffStore = (*MemHandoffStore)(nil)
	_ CursorStore  = (*MemCursorStore)(nil)
)

func TestMemPendingStore(t *testing.T) {
	ctx, s := t.Context(), NewMemPendingStore()
	key := SessionKey{FortID: "../a/b", AgentID: "c"}
	other := SessionKey{FortID: "../a", AgentID: "b/c"} // the same String()
	ids := func(key SessionKey) (ids []string) {
		t.Helper()
		events, err := s.List(ctx, key)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range events {
			ids = append(ids, e.ID)
		}
		return ids
	}
	if err := s.Commit(ctx, key, "unknown"); err != nil {
		t.Fatal(err)
	}
	for _, put := range []struct {
		key   SessionKey
		id    string
		added bool
	}{{key, "2", true}, {key, "1", true}, {key, "2", false}, {key, "3", true}, {other, "2", true}} {
		if added, err := s.Put(ctx, put.key, Event{ID: put.id, Body: "body " + put.id}); err != nil || added != put.added {
			t.Fatalf("put %+v: %v, %v", put, added, err)
		}
	}
	// A listed slice belongs to the caller, and a later commit leaves it alone.
	listed, _ := s.List(ctx, key)
	if err := s.Commit(ctx, key, "2", "unknown"); err != nil {
		t.Fatal(err)
	}
	if listed[0].ID != "2" || listed[1].ID != "1" || listed[2].ID != "3" {
		t.Fatalf("the commit changed a listed slice: %+v", listed)
	}
	listed[1].ID = "changed"
	if got := ids(key); !slices.Equal(got, []string{"1", "3"}) {
		t.Fatalf("pending %v", got)
	}
	if got := ids(other); !slices.Equal(got, []string{"2"}) {
		t.Fatalf("pending of the other session: %v", got)
	}
	if err := s.Commit(ctx, key, "1", "3"); err != nil {
		t.Fatal(err)
	}
	if keys, err := s.Keys(ctx); err != nil || !slices.Equal(keys, []SessionKey{other}) {
		t.Fatalf("keys: %v, %v", keys, err)
	}
	if added, err := s.Put(ctx, key, Event{ID: "2", Body: "again"}); !added || err != nil {
		t.Fatalf("put after the commit: %v, %v", added, err)
	}
}

func TestMemHandoffStore(t *testing.T) {
	ctx, s := t.Context(), NewMemHandoffStore()
	if err := s.Delete(ctx, fortA); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := s.Load(ctx, fortA); ok || err != nil {
		t.Fatalf("load without a note: %v, %v", ok, err)
	}
	for _, save := range []struct {
		key  SessionKey
		note string
	}{{fortA, "one"}, {fortA, "two"}, {fortB, "b"}} {
		if err := s.Save(ctx, save.key, save.note); err != nil {
			t.Fatal(err)
		}
	}
	if note, ok, err := s.Load(ctx, fortA); note != "two" || !ok || err != nil {
		t.Fatalf("load: %q, %v, %v", note, ok, err)
	}
	if err := s.Delete(ctx, fortA); err != nil {
		t.Fatal(err)
	}
	if note, ok, _ := s.Load(ctx, fortA); ok || note != "" {
		t.Fatalf("the note is still there: %q", note)
	}
	if note, _, _ := s.Load(ctx, fortB); note != "b" {
		t.Fatalf("note of B: %q", note)
	}
}

func TestMemCursorStore(t *testing.T) {
	ctx, s := t.Context(), NewMemCursorStore()
	if _, ok, err := s.Load(ctx, fortA); ok || err != nil {
		t.Fatalf("load without a cursor: %v, %v", ok, err)
	}
	for _, id := range []int64{0, 1 << 60} {
		if err := s.Save(ctx, fortA, id); err != nil {
			t.Fatal(err)
		}
		if got, ok, err := s.Load(ctx, fortA); got != id || !ok || err != nil {
			t.Fatalf("load: %d, %v, %v; want %d", got, ok, err, id)
		}
	}
	if _, ok, err := s.Load(ctx, fortB); ok || err != nil {
		t.Fatalf("cursor of B: %v, %v", ok, err)
	}
}

// Meant for the race detector; the final state shows that no update got lost.
func TestMemStoresConcurrentUse(t *testing.T) {
	ctx := t.Context()
	pending, handoffs, cursors := NewMemPendingStore(), NewMemHandoffStore(), NewMemCursorStore()
	var wg sync.WaitGroup
	for i := range 20 {
		for _, key := range []SessionKey{fortA, fortB} {
			wg.Go(func() {
				id := strconv.Itoa(i)
				_, _ = pending.Put(ctx, key, Event{ID: id, Body: key.FortID})
				_, _ = pending.List(ctx, key)
				_, _ = pending.Keys(ctx)
				if i%2 == 0 {
					_ = pending.Commit(ctx, key, id)
				}
				_ = handoffs.Save(ctx, key, key.FortID)
				_, _, _ = handoffs.Load(ctx, key)
				_ = handoffs.Delete(ctx, SessionKey{FortID: id, AgentID: "x"})
				_ = cursors.Save(ctx, key, int64(len(key.FortID)))
				_, _, _ = cursors.Load(ctx, key)
			})
		}
	}
	wg.Wait()
	for _, key := range []SessionKey{fortA, fortB} {
		events, _ := pending.List(ctx, key)
		if len(events) != 10 || slices.ContainsFunc(events, func(e Event) bool { return e.Body != key.FortID }) {
			t.Errorf("pending of %s: %+v", key, events)
		}
		if note, _, _ := handoffs.Load(ctx, key); note != key.FortID {
			t.Errorf("note of %s: %q", key, note)
		}
	}
}
