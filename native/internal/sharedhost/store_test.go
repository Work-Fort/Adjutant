// SPDX-License-Identifier: Apache-2.0

package sharedhost

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestFilePendingStore(t *testing.T) {
	ctx, dir := t.Context(), filepath.Join(t.TempDir(), "pending")
	s := NewFilePendingStore(dir)
	key := SessionKey{FortID: "../a/b", AgentID: "c"}
	other := SessionKey{FortID: "../a", AgentID: "b/c"} // the same String()
	put := func(key SessionKey, id string, want bool) {
		t.Helper()
		added, err := s.Put(ctx, key, Event{ID: id, Body: "body " + id, CreatedAt: time.Unix(1, 0).UTC()})
		if err != nil || added != want {
			t.Fatalf("put %s: %v, %v; want %v", id, added, err, want)
		}
	}
	put(key, "2", true)
	put(key, "1", true)
	put(key, "2", false)
	put(other, "2", true)

	s = NewFilePendingStore(dir) // reopened
	events, err := s.List(ctx, key)
	if err != nil || len(events) != 2 || events[0].ID != "2" || events[1].ID != "1" ||
		events[0].Body != "body 2" || !events[0].CreatedAt.Equal(time.Unix(1, 0)) {
		t.Fatalf("list: %+v, %v", events, err)
	}
	if err := s.Commit(ctx, key, "1", "2", "unknown"); err != nil {
		t.Fatal(err)
	}
	keys, err := s.Keys(ctx)
	if err != nil || len(keys) != 1 || keys[0] != other {
		t.Fatalf("keys: %v, %v", keys, err)
	}
	// An unreadable file is reported and does not hide the other sessions.
	if err := os.WriteFile(keyFile(dir, key), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if keys, err := s.Keys(ctx); err == nil || len(keys) != 1 {
		t.Fatalf("keys with a broken file: %v, %v", keys, err)
	}
	if _, err := s.Put(ctx, key, Event{ID: "3", Body: "x"}); err == nil {
		t.Fatal("a broken file was overwritten")
	}
}

func TestFileHandoffStore(t *testing.T) {
	ctx, dir := t.Context(), filepath.Join(t.TempDir(), "handoff")
	s := NewFileHandoffStore(dir)
	if _, ok, err := s.Load(ctx, fortA); ok || err != nil {
		t.Fatalf("load without a note: %v, %v", ok, err)
	}
	for _, note := range []string{"one", "two"} {
		if err := s.Save(ctx, fortA, note); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Save(ctx, fortB, "b"); err != nil {
		t.Fatal(err)
	}
	if note, ok, err := NewFileHandoffStore(dir).Load(ctx, fortA); note != "two" || !ok || err != nil {
		t.Fatalf("load: %q, %v, %v", note, ok, err)
	}
	for range 2 {
		if err := s.Delete(ctx, fortA); err != nil {
			t.Fatal(err)
		}
	}
	if _, ok, _ := s.Load(ctx, fortA); ok {
		t.Fatal("the note is still there")
	}
	if note, _, _ := s.Load(ctx, fortB); note != "b" {
		t.Fatalf("note of B: %q", note)
	}
}

func TestFileCursorStore(t *testing.T) {
	ctx, dir := t.Context(), filepath.Join(t.TempDir(), "cursor")
	s := NewFileCursorStore(dir)
	if _, ok, err := s.Load(ctx, fortA); ok || err != nil {
		t.Fatalf("load without a cursor: %v, %v", ok, err)
	}
	for _, id := range []int64{0, 1 << 60} {
		if err := s.Save(ctx, fortA, id); err != nil {
			t.Fatal(err)
		}
		if got, ok, err := NewFileCursorStore(dir).Load(ctx, fortA); got != id || !ok || err != nil {
			t.Fatalf("load: %d, %v, %v; want %d", got, ok, err, id)
		}
	}
	if _, ok, err := s.Load(ctx, fortB); ok || err != nil {
		t.Fatalf("cursor of B: %v, %v", ok, err)
	}
	// Reading on without a cursor would lose messages, so this is an error.
	if err := os.WriteFile(keyFile(dir, fortA), []byte(`{"key":{"fort_id":"fort-a","agent_id":"agent"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := s.Load(ctx, fortA); ok || err == nil {
		t.Fatalf("load of a broken file: %v, %v", ok, err)
	}
}
