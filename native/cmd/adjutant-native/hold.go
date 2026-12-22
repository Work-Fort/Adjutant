// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"time"

	"github.com/Work-Fort/Adjutant/native/internal/hold"
)

// holdGate latches admission on a Flow hold of this runner's own attempt. nil
// (always open) until run sets it.
var holdGate *hold.Gate

// holdTurn runs one turn that a hold cancels. While latched it runs nothing and
// waits for ctx (Flow stops or releases the runner), so the control loop
// never spins.
func holdTurn(ctx context.Context, what string, fn func(context.Context) error) error {
	if err := holdWait(ctx, what); err != nil {
		return err
	}
	turnCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	remove, err := holdGate.OnCancel(what, func(context.Context) error { cancel(); return nil })
	defer remove()
	if err != nil {
		return holdWait(ctx, what)
	}
	return fn(turnCtx)
}

// holdWait returns nil while admission is open. Latched, it waits for ctx
// to end and returns its error.
func holdWait(ctx context.Context, what string) error {
	if holdGate.Admit(what) == nil {
		return nil
	}
	<-ctx.Done()
	return ctx.Err()
}

// holdIdle waits while the gate is latched: it reports whether it waited.
func holdIdle(ctx context.Context, live interface{ Idle() }) bool {
	if !holdGate.Closed() {
		return false
	}
	live.Idle()
	select {
	case <-ctx.Done():
	case <-time.After(time.Minute):
	}
	return true
}
