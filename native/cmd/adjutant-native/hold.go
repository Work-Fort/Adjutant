// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"path/filepath"
	"time"

	"github.com/Work-Fort/Adjutant/native/internal/config"
	"github.com/Work-Fort/Adjutant/native/internal/hive"
	"github.com/Work-Fort/Adjutant/native/internal/hold"
)

// holdGate latches admission on a Flow hold of this runner's own attempt and on
// a pause of its agent in Hive. nil (always open) until run sets it.
var holdGate *hold.Gate

// holdTurn runs one turn that a hold cancels. While latched it runs nothing and
// waits for ctx (Flow stops or releases the runner), so the control loop
// never spins.
func holdTurn(ctx context.Context, what string, fn func(context.Context) error) error {
	return holdGate.Turn(ctx, what, fn)
}

// holdWait returns nil while admission is open. Latched, it waits for ctx
// to end (its error) or for the release (hold.ErrReleased: the waiting work is
// dropped, the next start is fresh).
func holdWait(ctx context.Context, what string) error {
	return holdGate.Wait(ctx, what)
}

// holdStore is the hold's store in the state directory, nil without one.
func holdStore(stateDir string) *hold.Store {
	if stateDir == "" {
		return nil
	}
	return hold.NewStore(filepath.Join(stateDir, hold.StateFile))
}

// holdIdle waits while the gate is latched: it reports whether it waited.
func holdIdle(ctx context.Context, live interface{ Idle() }) bool {
	if !holdGate.Closed() {
		return false
	}
	live.Idle()
	select {
	case <-ctx.Done():
	case <-holdGate.Released():
	case <-time.After(time.Minute):
	}
	return true
}

// applyHivePause takes the pause state in a provisioning answer, so that a
// runner that boots in a pause is latched before its first session and turn.
func applyHivePause(ctx context.Context, prov hive.ProvisioningResponse) {
	if prov.AgentPause != nil {
		holdGate.TakeHivePause(ctx, prov.AgentPause)
	}
}

// watchHivePause follows the agent's pause state in Hive until ctx ends. It runs
// whenever HIVE_URL is set, for persistent runners and workers, with or without
// Flow.
func watchHivePause(ctx context.Context, cfg config.Config, logf func(string, ...any)) {
	if cfg.HiveURL == "" {
		return
	}
	gate := holdGate
	w, err := hive.NewPauseWatcher(hive.PauseWatcherOptions{
		BaseURL: cfg.HiveURL, Token: cfg.HiveToken, TLS: cfg.HiveTLS,
		Revision: func() uint64 { return gate.HivePause().Revision },
		Deliver:  gate.TakeHivePause,
		Logf:     logf,
	})
	if err != nil {
		logf("hive pause watch: off: %v", err)
		return
	}
	go w.Run(ctx)
}

// stoppedByHive reports whether err is of a turn that Hive's emergency stop
// cancelled, or that waited for its end. A worker then starts afresh once agents
// are resumed; a Flow hold on it is Flow's to end.
func stoppedByHive(err error) bool {
	return errors.Is(err, hold.ErrResumed) || errors.Is(err, hold.ErrInterrupted) && holdGate.Interrupt() == nil
}

// emergencyStopNotice tells a worker's agent why its work starts again.
const emergencyStopNotice = "[All work was stopped by an emergency stop in the middle of your turn, and has now been resumed. Tools that were running were killed. Check what is done already before you repeat anything.]"
