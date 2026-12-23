// SPDX-License-Identifier: Apache-2.0

package idle

import (
	"context"
	"testing"
	"time"

	"github.com/Work-Fort/Adjutant/native/internal/drain"
)

// sleepDrain runs a sleep drain on a fresh controller until Hold returns.
func sleepDrain(t *testing.T, wake chan struct{}, during func(*drain.Controller)) *drain.Controller {
	t.Helper()
	ctl := drain.NewController(drain.Options{})
	ctl.Request()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	holdCtx, end := Hold(ctx, ctl, t.Logf, wake)
	persisted := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		ctl.Hold(holdCtx, func() error {
			select {
			case <-persisted:
			default:
				close(persisted)
			}
			return nil
		})
	}()
	if during != nil {
		during(ctl)
	}
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("Hold did not return")
	}
	end()
	return ctl
}

func TestHoldEndsWhenDrained(t *testing.T) {
	ctl := sleepDrain(t, make(chan struct{}), nil)
	g := &Gate{Drain: ctl}
	g.Open()
	if !FallAsleep(ctl, g, t.Logf, time.Minute, func() string { return "" }) {
		t.Fatal("did not fall asleep")
	}
	if !g.Active() {
		t.Fatal("the gate stays open: Flow would hand wakes to a runner that exits")
	}
}

func TestMessageCancelsSleepDrain(t *testing.T) {
	ctl := drain.NewController(drain.Options{
		BeforeDrained: func(ctx context.Context) { <-ctx.Done() }, // a handoff turn the cancel cuts off
	})
	ctl.Request()
	wake := make(chan struct{}, 1)
	holdCtx, end := Hold(context.Background(), ctl, t.Logf, wake)
	done := make(chan struct{})
	go func() { defer close(done); ctl.Hold(holdCtx, func() error { return nil }) }()
	wake <- struct{}{}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Hold did not return")
	}
	end()
	if state, _ := ctl.Status(); state != drain.Running {
		t.Fatalf("state %s", state)
	}
	if FallAsleep(ctl, &Gate{Drain: ctl}, t.Logf, time.Minute, func() string { return "" }) {
		t.Fatal("fell asleep after a cancel")
	}
}

// Something that arrived after the drained state cancels the sleep too.
func TestPendingCancelsSleep(t *testing.T) {
	ctl := sleepDrain(t, make(chan struct{}), nil)
	if FallAsleep(ctl, &Gate{Drain: ctl}, t.Logf, time.Minute, func() string { return "late message" }) {
		t.Fatal("fell asleep with a pending message")
	}
	if state, _ := ctl.Status(); state != drain.Running {
		t.Fatalf("state %s", state)
	}
}
