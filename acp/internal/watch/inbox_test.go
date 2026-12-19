// SPDX-License-Identifier: Apache-2.0

package watch

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestBurstInboxPersistsUntilCommit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state", PendingFile)
	reopen := func() string { return OpenBurstInbox(path, t.Logf).Next() }

	b := OpenBurstInbox(path, t.Logf)
	b.Push("one")
	b.Push("two\nlines")
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("pending file: info=%v err=%v", info, err)
	}
	if got := b.Next(); got != "one\ntwo\nlines" {
		t.Fatalf("Next = %q", got)
	}
	if got := b.Next(); got != "" {
		t.Fatalf("offered bursts returned twice: %q", got)
	}
	b.Push("three")
	if got := reopen(); got != "one\ntwo\nlines\nthree" {
		t.Fatalf("uncommitted bursts not saved: %q", got)
	}
	b.Rollback()
	if got := b.Next(); got != "one\ntwo\nlines\nthree" {
		t.Fatalf("Rollback lost order: %q", got)
	}
	b.Push("four")
	b.Commit()
	if got := reopen(); got != "four" {
		t.Fatalf("Commit must drop only offered bursts, file has %q", got)
	}
	if got := b.Drain(); got != "four" {
		t.Fatalf("Drain = %q", got)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("pending file must be removed when empty, err=%v", err)
	}
	if left, _ := filepath.Glob(filepath.Join(filepath.Dir(path), ".pending-*")); len(left) != 0 {
		t.Fatalf("leftover temp files: %v", left)
	}
}

func TestBurstInboxSaveFailureAndCorruptFile(t *testing.T) {
	dir := t.TempDir()
	blocker := filepath.Join(dir, "state")
	if err := os.WriteFile(blocker, nil, 0o600); err != nil { // a file where the dir should be
		t.Fatal(err)
	}
	b := NewBurstInbox()
	b.path = filepath.Join(blocker, PendingFile)
	b.Push("keep me")
	if b.Flush() == nil {
		t.Fatal("Flush must report that messages are not saved")
	}
	if err := os.Remove(blocker); err != nil {
		t.Fatal(err)
	}
	if err := b.Flush(); err != nil {
		t.Fatalf("Flush after recovery: %v", err)
	}
	if got := OpenBurstInbox(b.path, nil).Next(); got != "keep me" {
		t.Fatalf("recovered file has %q", got)
	}

	if err := os.WriteFile(b.path, []byte("{truncated"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := OpenBurstInbox(b.path, t.Logf).Next(); got != "" {
		t.Fatalf("corrupt file produced %q", got)
	}
	if kept, _ := filepath.Glob(b.path + ".unreadable-*"); len(kept) != 1 {
		t.Fatalf("corrupt file must be kept aside, got %v", kept)
	}
}

// sharkfin advances its cursor before printing, so a message printed during the
// burst window must survive the runner being stopped in that window.
func TestWatchLoopKeepsBurstInterruptedByShutdown(t *testing.T) {
	dir := t.TempDir()
	stub := filepath.Join(dir, "sharkfin")
	printed := filepath.Join(dir, "printed")
	script := "#!/usr/bin/env bash\ntrap 'exit 0' TERM\necho '[#x#1] a (user): hi'\ntouch " + printed + "\nwhile :; do sleep 0.02; done\n"
	if err := os.WriteFile(stub, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	inbox := NewBurstInbox()
	done := make(chan struct{})
	go func() {
		defer close(done)
		StartWatchLoop(ctx, stub, time.Minute, filepath.Join(dir, "state"), inbox, nil, nil, WatchHealth{}, t.Logf)
	}()
	for i := 0; ; i++ {
		if _, err := os.Stat(printed); err == nil {
			break
		}
		if i > 1000 {
			t.Fatal("stub never ran")
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(watchStopGrace + 3*time.Second):
		t.Fatal("watch loop did not stop")
	}
	if got := inbox.Next(); !strings.Contains(got, "hi") {
		t.Fatalf("interrupted burst lost, inbox has %q", got)
	}
}

func TestBurstInboxMidTurn(t *testing.T) {
	b := NewBurstInbox()
	b.Push("idle")
	if got, mid := b.NextWithMeta(); got != "idle" || mid {
		t.Fatalf("idle push: %q mid=%v", got, mid)
	}
	b.Commit()

	b.SetTurnActive(true)
	b.Push("during")
	b.SetTurnActive(false)
	b.Push("after")
	got, mid := b.NextWithMeta()
	if got != "during\nafter" || !mid {
		t.Fatalf("mixed batch: %q mid=%v", got, mid)
	}
	b.Rollback()
	if got, mid := b.NextWithMeta(); got != "during\nafter" || !mid {
		t.Fatalf("Rollback lost mid-turn flag: %q mid=%v", got, mid)
	}
	b.Commit()
	b.Push("later")
	if got, mid := b.NextWithMeta(); got != "later" || mid {
		t.Fatalf("Commit must clear mid-turn flags: %q mid=%v", got, mid)
	}
	b.Commit()

	b.Push("a idle")
	b.SetTurnActive(true)
	b.Push("drop me")
	b.Push("b mid")
	b.SetTurnActive(false)
	b.Push("c idle")
	b.Drop("drop")
	if got, mid := b.NextWithMeta(); got != "a idle\nb mid\nc idle" || !mid {
		t.Fatalf("Drop: %q mid=%v", got, mid)
	}
	b.Commit()

	b.SetTurnActive(true)
	b.Push("drop me")
	b.SetTurnActive(false)
	b.Push("keep idle")
	b.Drop("drop")
	if got, mid := b.NextWithMeta(); got != "keep idle" || mid {
		t.Fatalf("Drop must keep flags aligned: %q mid=%v", got, mid)
	}
}

func TestBurstInboxMidTurnPersists(t *testing.T) {
	path := filepath.Join(t.TempDir(), PendingFile)
	b := OpenBurstInbox(path, t.Logf)
	b.Push("idle")
	if got, mid := OpenBurstInbox(path, t.Logf).NextWithMeta(); got != "idle" || mid {
		t.Fatalf("idle reload: %q mid=%v", got, mid)
	}
	if data, _ := os.ReadFile(path); strings.Contains(string(data), "mid_turn") {
		t.Fatalf("mid_turn written without mid-turn bursts: %s", data)
	}
	b.SetTurnActive(true)
	b.Push("mid")
	b.SetTurnActive(false)

	r := OpenBurstInbox(path, t.Logf)
	r.Drop("idle")
	if got, mid := r.NextWithMeta(); got != "mid" || !mid {
		t.Fatalf("mid-turn flag not reloaded: %q mid=%v", got, mid)
	}
}

func TestBurstInboxLoadsLegacyPendingFile(t *testing.T) {
	for name, content := range map[string]string{
		"no mid_turn":      `{"saved_at":"2026-12-01T00:00:00Z","bursts":["one","two"]}`,
		"shorter mid_turn": `{"saved_at":"2026-12-01T00:00:00Z","bursts":["one","two"],"mid_turn":[false]}`,
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), PendingFile)
			if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			b := OpenBurstInbox(path, t.Logf)
			b.Drop("one")
			if got, mid := b.NextWithMeta(); got != "two" || mid {
				t.Fatalf("legacy load: %q mid=%v", got, mid)
			}
		})
	}
	path := filepath.Join(t.TempDir(), PendingFile)
	if err := os.WriteFile(path, []byte(`{"saved_at":"2026-12-01T00:00:00Z","bursts":["one","two"],"mid_turn":[true]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	b := OpenBurstInbox(path, t.Logf)
	b.Drop("two")
	if got, mid := b.NextWithMeta(); got != "one" || !mid {
		t.Fatalf("shorter mid_turn with true: %q mid=%v", got, mid)
	}
}

// A watch that keeps failing is reported stalled after StallAfter, and one that
// runs StallAfter without failing clears it.
func TestWatchLoopReportsStall(t *testing.T) {
	defer func(d time.Duration) { watchRetryDelay = d }(watchRetryDelay)
	watchRetryDelay = 10 * time.Millisecond
	dir := t.TempDir()
	stub := filepath.Join(dir, "sharkfin")
	okFile := filepath.Join(dir, "ok")
	script := "#!/usr/bin/env bash\ntrap 'exit 0' TERM\nif [ ! -e " + okFile + " ]; then echo 'connection refused' >&2; exit 1; fi\nwhile :; do sleep 0.02; done\n"
	if err := os.WriteFile(stub, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	stalled := make(chan string, 100)
	recovered := make(chan struct{}, 1)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		StartWatchLoop(ctx, stub, time.Minute, filepath.Join(dir, "state"), NewBurstInbox(), nil, nil, WatchHealth{
			StallAfter: 200 * time.Millisecond,
			Stalled:    func(d string) { stalled <- d },
			Recovered:  func() { recovered <- struct{}{} },
		}, t.Logf)
	}()
	defer func() { cancel(); <-done }()

	start := time.Now()
	select {
	case d := <-stalled:
		if time.Since(start) < 200*time.Millisecond {
			t.Errorf("stalled after %s, before StallAfter", time.Since(start))
		}
		if !strings.Contains(d, "sharkfin watch failing since") || !strings.Contains(d, "connection refused") {
			t.Errorf("detail %q", d)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("never reported stalled")
	}
	select {
	case <-recovered:
		t.Fatal("recovered while still failing")
	default:
	}
	if err := os.WriteFile(okFile, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	select {
	case <-recovered:
	case <-time.After(10 * time.Second):
		t.Fatal("never recovered")
	}
}
