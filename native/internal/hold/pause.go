// SPDX-License-Identifier: Apache-2.0

package hold

import "context"

// PauseMode is how a Hive pause treats the work in flight.
type PauseMode string

const (
	// PauseAfterTurn closes admission and lets the running turn, with its
	// tools, finish.
	PauseAfterTurn PauseMode = "after_turn"
	// PauseImmediate is the emergency stop: it closes admission, cancels the
	// running turn and kills its tools.
	PauseImmediate PauseMode = "immediate"
)

func (m PauseMode) known() bool { return m == PauseAfterTurn || m == PauseImmediate }

// HivePause is Hive's pause state for all agents. The zero value is running.
type HivePause struct {
	Paused bool `json:"paused"`
	// Mode is set while Paused.
	Mode PauseMode `json:"mode,omitempty"`
	// Revision grows with every change of the state.
	Revision uint64 `json:"revision"`
	// LastEmergencyRevision is the revision of the last emergency stop. It
	// stays after the resume, so that a runner that missed the stop sees it.
	LastEmergencyRevision uint64 `json:"last_emergency_revision"`
	Reason                string `json:"reason,omitempty"`
}

// HivePause is the last pause state taken from Hive or the store.
func (g *Gate) HivePause() HivePause {
	if g == nil {
		return HivePause{}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.pause
}

// SetHivePause takes p as Hive's pause state, stores it and acts on it. It
// never touches a Flow hold. States that are not newer than the known one are
// ignored.
//
//   - An after-turn pause closes admission and cancels nothing.
//   - An immediate pause, also one that follows an after-turn pause, closes
//     admission, then cancels and kills all work in flight, as Latch does.
//   - If the last emergency stop is newer than the revision at which work
//     began, that work is cancelled and killed whatever the state is now: the
//     stop and its resume were missed. Work that begins later is not touched,
//     and admission is open unless p pauses. Work that began before any state
//     was known counts as older than every stop, so set the state Hive returns
//     at boot before the first turn.
//
// The report's Latched is set when p paused the runner, made the pause
// immediate or cancelled work.
func (g *Gate) SetHivePause(ctx context.Context, p HivePause) Report {
	if g == nil {
		return Report{}
	}
	g.mu.Lock()
	prev := g.pause
	if g.pauseSeen && p.Revision <= prev.Revision {
		g.mu.Unlock()
		if p.Revision < prev.Revision {
			g.logf("hold: ignored Hive pause state at revision %d: revision %d is known", p.Revision, prev.Revision)
		}
		return Report{}
	}
	if !p.Paused {
		p.Mode = ""
	} else if !p.Mode.known() {
		g.logf("hold: unknown Hive pause mode %q: pausing after the turn", p.Mode)
		p.Mode = PauseAfterTurn
	}
	p.LastEmergencyRevision = max(p.LastEmergencyRevision, prev.LastEmergencyRevision)

	// Stored first, as in Latch.
	stateErr := g.store.SavePause(p)
	started := p.Paused && !prev.Paused
	stop := p.Paused && p.Mode == PauseImmediate && !(prev.Paused && prev.Mode == PauseImmediate)
	missed := !stop && p.LastEmergencyRevision > prev.LastEmergencyRevision
	g.pause, g.pauseSeen, g.pauseUnknown = p, true, false
	var work inFlight
	switch {
	case stop:
		work = g.inFlightLocked(0)
	case missed:
		work = g.inFlightLocked(p.LastEmergencyRevision)
		if g.shut != nil {
			g.shut.interrupted = true // what waited since before the stop is dropped
		}
	}
	g.settleLocked()
	admission := g.admissionLocked()
	g.mu.Unlock()

	g.logf("hold: Hive pause state at revision %d (paused=%t mode=%q, last emergency stop at %d): %s; cancelling %d task(s) and %d process group(s)",
		p.Revision, p.Paused, p.Mode, p.LastEmergencyRevision, admission, len(work.cancels), len(work.procs))
	rep := Report{Latched: started || stop || len(work.cancels)+len(work.procs) > 0}
	if stateErr != nil {
		g.logf("hold: could not store the Hive pause state: %v", stateErr)
		rep.Failed = append(rep.Failed, "hive pause state")
	}
	if len(work.cancels)+len(work.procs) > 0 {
		g.clean(ctx, work, &rep)
	}
	return rep
}
