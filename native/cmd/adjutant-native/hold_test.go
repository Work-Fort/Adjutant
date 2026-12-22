// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	adjutantv1 "github.com/Work-Fort/Proto/gen/go/workfort/adjutant/v1"

	"github.com/Work-Fort/Adjutant/native/internal/hold"
	"github.com/Work-Fort/Adjutant/native/internal/holdclient"
	"github.com/Work-Fort/Adjutant/native/internal/watch"
)

var ownAttempt = holdclient.WorkerAttempt("spa_1", "vm_1")

func withGate(t *testing.T) *hold.Gate {
	t.Helper()
	old := holdGate
	holdGate = hold.New(hold.Options{Deadline: time.Second, Logf: t.Logf})
	t.Cleanup(func() { holdGate = old })
	return holdGate
}

func holdEvent() holdclient.Event {
	return holdclient.Event{Kind: holdclient.KindHold, Interrupt: &adjutantv1.RunnerInterrupt{HoldId: "hld_1", Generation: 1, Attempt: ownAttempt}}
}

func TestHoldCancelsBlockedNativeStream(t *testing.T) {
	g := withGate(t)
	streaming := make(chan struct{})
	turnDone := make(chan error, 1)
	go func() {
		turnDone <- holdTurn(context.Background(), "turn", func(ctx context.Context) error {
			close(streaming)
			<-ctx.Done() // a model that never answers
			return ctx.Err()
		})
	}()
	<-streaming
	g.Handler(ownAttempt, nil)(context.Background(), holdEvent())
	select {
	case err := <-turnDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("turn = %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("stream not cancelled")
	}
	short, stop := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer stop()
	ran := false
	if err := holdTurn(short, "turn", func(context.Context) error { ran = true; return nil }); ran || err == nil {
		t.Fatal("turn ran while latched")
	}
}

func TestHoldRefusesNativeInboxCronJobsAndHandIn(t *testing.T) {
	g := withGate(t)
	if holdGate.Refusal() != "" {
		t.Fatal("open gate refuses")
	}
	g.Handler(ownAttempt, nil)(context.Background(), holdEvent())
	for _, what := range []string{"inbox", "cron", "retry", "profile reload", "warmup", "background start", "requeue"} {
		if !errors.Is(holdGate.Admit(what), hold.ErrLatched) {
			t.Errorf("%s admitted while latched", what)
		}
	}
	if holdGate.Refusal() == "" {
		t.Error("background jobs not refused while latched")
	}
	gate := watch.NewLatchedHandInGate(nil, holdGate.Refusal, nil, nil)
	if !strings.Contains(gate.Hold(), "Flow hold") {
		t.Error("hand-in not refused while latched")
	}
}
