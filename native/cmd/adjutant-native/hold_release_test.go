// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	adjutantv1 "github.com/Work-Fort/Proto/gen/go/workfort/adjutant/v1"

	"github.com/Work-Fort/Adjutant/native/internal/hold"
	"github.com/Work-Fort/Adjutant/native/internal/holdclient"
)

// A hold cancels a turn, the runner restarts, the stored hold latches at boot,
// and after Flow's matching release the interrupted turn is not run again:
// the next turn is a fresh one.
func TestHoldSurvivesRestartAndReleaseStartsFresh(t *testing.T) {
	store := holdStore(t.TempDir())
	old := holdGate
	t.Cleanup(func() { holdGate = old })
	holdGate = hold.New(hold.Options{Deadline: time.Second, Logf: t.Logf, Store: store})
	handle := holdGate.Handler(ownAttempt, nil)

	var runs atomic.Int32
	started := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- holdTurn(context.Background(), "turn", func(ctx context.Context) error {
			runs.Add(1)
			close(started)
			<-ctx.Done()
			return ctx.Err()
		})
	}()
	<-started
	handle(context.Background(), holdEvent())
	if err := <-done; err == nil {
		t.Fatal("held turn finished without an error")
	}

	// Restart: a new gate for a new incarnation on the same state directory.
	holdGate = hold.New(hold.Options{Deadline: time.Second, Logf: t.Logf, Store: store})
	if rep := holdGate.Restore(); !rep.Latched {
		t.Fatalf("restore %+v", rep)
	}
	handle = holdGate.Handler(holdclient.AgentAttempt("inc_new"), nil)
	waiting := make(chan error, 1)
	go func() {
		waiting <- holdTurn(context.Background(), "turn", func(context.Context) error {
			runs.Add(1)
			return nil
		})
	}()
	time.Sleep(50 * time.Millisecond) // let the turn reach the gate
	// A stale release, then a timeout of a waiter: still held.
	handle(context.Background(), holdclient.Event{Kind: holdclient.KindRelease,
		Release: &adjutantv1.RunnerRelease{HoldId: "hld_1", Generation: 0, Attempt: ownAttempt}})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := holdWait(ctx, "inbox"); !errors.Is(err, context.DeadlineExceeded) || !holdGate.Closed() {
		t.Fatalf("held runner admitted after a stale release or timeout: %v", err)
	}
	handle(context.Background(), holdclient.Event{Kind: holdclient.KindRelease,
		Release: &adjutantv1.RunnerRelease{HoldId: "hld_1", Generation: 1, Attempt: ownAttempt}})
	select {
	case err := <-waiting:
		if !errors.Is(err, hold.ErrReleased) {
			t.Fatalf("waiting turn returned %v, want ErrReleased", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("waiting turn did not end on the release")
	}
	if n := runs.Load(); n != 1 {
		t.Fatalf("turn ran %d times, want 1 (no replay)", n)
	}
	// The next start is fresh.
	if err := holdTurn(context.Background(), "next turn", func(context.Context) error { runs.Add(1); return nil }); err != nil || runs.Load() != 2 {
		t.Fatalf("fresh turn: %v, runs %d", err, runs.Load())
	}
}
