// SPDX-License-Identifier: Apache-2.0

package hold

import (
	"context"

	adjutantv1 "github.com/Work-Fort/Proto/gen/go/workfort/adjutant/v1"
	commonv1 "github.com/Work-Fort/Proto/gen/go/workfort/common/v1"
	flowv1 "github.com/Work-Fort/Proto/gen/go/workfort/flow/v1"
	hivev1 "github.com/Work-Fort/Proto/gen/go/workfort/hive/v1"
	"google.golang.org/protobuf/proto"

	"github.com/Work-Fort/Adjutant/native/internal/holdclient"
)

// The Gate knows only the plain types of hold.go; this file translates them
// from and to the wire types of the hold client and the state file.

// InterruptFromProto is in as the Gate's type, nil for nil.
func InterruptFromProto(in *adjutantv1.RunnerInterrupt) *Interrupt {
	if in == nil {
		return nil
	}
	return &Interrupt{
		HoldID: in.GetHoldId(), Generation: in.GetGeneration(),
		Attempt: attemptFromProto(in.GetAttempt()), Reason: in.GetReason(),
	}
}

func releaseFromProto(rel *adjutantv1.RunnerRelease) *Release {
	if rel == nil {
		return nil
	}
	return &Release{HoldID: rel.GetHoldId(), Generation: rel.GetGeneration()}
}

func attemptFromProto(a *commonv1.AgentAttempt) Attempt {
	if w := a.GetWorker(); w != nil {
		return Attempt{Kind: AttemptWorker, SpawnAttemptID: w.GetSpawnAttemptId(), VMID: w.GetVmId()}
	}
	if r := a.GetAgent(); r != nil {
		return Attempt{Kind: AttemptAgent, IncarnationID: r.GetIncarnationId()}
	}
	return Attempt{}
}

// proto is a as its wire type, nil when it names no attempt.
func (a Attempt) proto() *commonv1.AgentAttempt {
	switch a.Kind {
	case AttemptWorker:
		return holdclient.WorkerAttempt(a.SpawnAttemptID, a.VMID)
	case AttemptAgent:
		return holdclient.AgentAttempt(a.IncarnationID)
	}
	return nil
}

// heldProto is in as the hold that the hold client resumes, nil for nil.
func heldProto(in *Interrupt) *flowv1.Hold {
	if in == nil {
		return nil
	}
	return &flowv1.Hold{HoldId: in.HoldID, Generation: in.Generation, Attempt: in.Attempt.proto()}
}

// PauseFromProto is the agent's pause state from Hive as the Gate's type. Hive's
// last_stop_revision is the LastEmergencyRevision. A mode that this runner does
// not know stays unknown, and SetHivePause then pauses after the turn.
func PauseFromProto(st *hivev1.AgentPauseState) HivePause {
	p := HivePause{
		Paused: st.GetPaused(), Revision: st.GetRevision(),
		LastEmergencyRevision: st.GetLastStopRevision(), Reason: st.GetReason(),
	}
	if p.Paused {
		switch st.GetMode() {
		case hivev1.AgentPauseMode_AGENT_PAUSE_MODE_AFTER_TURN:
			p.Mode = PauseAfterTurn
		case hivev1.AgentPauseMode_AGENT_PAUSE_MODE_IMMEDIATE:
			p.Mode = PauseImmediate
		default:
			p.Mode = PauseMode(st.GetMode().String())
		}
	}
	return p
}

// TakeHivePause is SetHivePause for a state as Hive sends it.
func (g *Gate) TakeHivePause(ctx context.Context, st *hivev1.AgentPauseState) {
	g.SetHivePause(ctx, PauseFromProto(st))
}

// Handler returns the hold client's delivery callback. A hold whose attempt
// is own latches the gate, and so does one that the gate already holds by its
// hold_id (stored before a restart, for the old incarnation) or that names the
// hold of a corrupt state file; holds for other attempts are logged and left
// alone. A release reopens the gate only when its hold_id and generation
// match (Release). onLatch, if set, receives the report.
func (g *Gate) Handler(own *commonv1.AgentAttempt, onLatch func(*Interrupt, Report)) func(context.Context, holdclient.Event) {
	return func(ctx context.Context, ev holdclient.Event) { g.handle(ctx, ev, own, nil, onLatch) }
}

// handle is Handler for one event; onClosed, if set, runs once admission is
// closed by the hold, before the cancels end.
func (g *Gate) handle(ctx context.Context, ev holdclient.Event, own *commonv1.AgentAttempt, onClosed func(), onLatch func(*Interrupt, Report)) {
	switch {
	case ev.Kind == holdclient.KindRelease && ev.Release != nil:
		g.Release(releaseFromProto(ev.Release))
		return
	case ev.Kind != holdclient.KindHold || ev.Interrupt == nil:
		return
	}
	if !proto.Equal(ev.Interrupt.GetAttempt(), own) && !g.holding(ev.Interrupt.GetHoldId()) {
		g.logf("hold: ignored hold %s: not for this attempt", ev.Interrupt.GetHoldId())
		return
	}
	in := InterruptFromProto(ev.Interrupt)
	rep := g.latch(ctx, in, onClosed)
	if rep.Latched && onLatch != nil {
		onLatch(in, rep)
	}
}
