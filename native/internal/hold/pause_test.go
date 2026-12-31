// SPDX-License-Identifier: Apache-2.0

package hold_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"sync/atomic"
	"testing"
	"time"

	hivev1 "github.com/Work-Fort/Proto/gen/go/workfort/hive/v1"

	"github.com/Work-Fort/Adjutant/native/internal/hold"
	"github.com/Work-Fort/Adjutant/native/internal/holdclient"
)

func paused(mode hold.PauseMode, rev, emergency uint64) hold.HivePause {
	return hold.HivePause{Paused: true, Mode: mode, Revision: rev, LastEmergencyRevision: emergency, Reason: "test"}
}

func running(rev, emergency uint64) hold.HivePause {
	return hold.HivePause{Revision: rev, LastEmergencyRevision: emergency}
}

// startTurn runs a turn on g that ends with its context, or with nil once
// finish is closed.
func startTurn(t *testing.T, g *hold.Gate) (finish chan struct{}, ended <-chan error) {
	t.Helper()
	finish = make(chan struct{})
	started, out := make(chan struct{}), make(chan error, 1)
	go func() {
		out <- g.Turn(context.Background(), "turn", func(ctx context.Context) error {
			close(started)
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-finish:
				return nil
			}
		})
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("turn did not start")
	}
	return finish, out
}

func turnResult(t *testing.T, ended <-chan error) error {
	t.Helper()
	select {
	case err := <-ended:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("turn did not end")
		return nil
	}
}

// startTool starts a tool with a child on g and returns the pids of both and
// its result.
func startTool(t *testing.T, g *hold.Gate) (all []int, ended <-chan error) {
	t.Helper()
	out := t.TempDir() + "/pids"
	cmd := exec.Command("sh", "-c", `echo $$ >>"$1"; sleep 300 & echo $! >>"$1"; wait`, "sh", out)
	done, err := g.Start(cmd, "bash tool")
	if err != nil {
		t.Fatal(err)
	}
	exited := make(chan error, 1)
	go func() { err := cmd.Wait(); done(); exited <- err }()
	return pids(t, out, 2), exited
}

func requireDead(t *testing.T, all []int) {
	t.Helper()
	for _, pid := range all {
		if alive(pid) {
			t.Errorf("pid %d still alive", pid)
		}
	}
}

func TestAfterTurnAllowsCurrentToolsThenBlocksNextTurn(t *testing.T) {
	g := newGate(t)
	finish, ended := startTurn(t, g)
	release := t.TempDir() + "/go"
	tool := exec.Command("sh", "-c", `until [ -e "$1" ]; do sleep 0.02; done`, "sh", release)
	done, err := g.Start(tool, "running tool")
	if err != nil {
		t.Fatal(err)
	}

	rep := g.SetHivePause(context.Background(), paused(hold.PauseAfterTurn, 1, 0))
	if !rep.Latched || rep.Partial() {
		t.Fatalf("report %+v", rep)
	}
	for _, what := range []string{"inbox", "wake", "cron", "retry", "worker hand-in"} {
		if !errors.Is(g.Admit(what), hold.ErrLatched) {
			t.Errorf("admitted %s while paused", what)
		}
	}
	if g.Refusal() == "" {
		t.Error("no hand-in refusal while paused")
	}

	// The running tool and the next tool of the same turn finish cleanly.
	if err := os.WriteFile(release, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := tool.Wait(); err != nil {
		t.Fatalf("running tool: %v", err)
	}
	done()
	next := exec.Command("true")
	done, err = g.Start(next, "next tool of the turn")
	if err != nil {
		t.Fatalf("the running turn could not start its next tool: %v", err)
	}
	if err := next.Wait(); err != nil {
		t.Fatal(err)
	}
	done()
	select {
	case err := <-ended:
		t.Fatalf("the pause ended the turn: %v", err)
	default:
	}
	close(finish)
	if err := turnResult(t, ended); err != nil {
		t.Fatalf("turn ended with %v, want a clean end", err)
	}

	// Then nothing starts until the resume; the waiting turn runs after it.
	if _, err := g.Start(exec.Command("true"), "tool after the turn"); !errors.Is(err, hold.ErrLatched) {
		t.Fatalf("tool after the turn: %v", err)
	}
	if err := g.TryTurn(context.Background(), "turn", func(context.Context) error { return nil }); !errors.Is(err, hold.ErrLatched) {
		t.Fatalf("next turn: %v", err)
	}
	var ran atomic.Bool
	waiting := make(chan error, 1)
	go func() {
		waiting <- g.Turn(context.Background(), "next turn", func(context.Context) error { ran.Store(true); return nil })
	}()
	time.Sleep(50 * time.Millisecond)
	if ran.Load() {
		t.Fatal("next turn ran while paused")
	}
	g.SetHivePause(context.Background(), running(2, 0))
	if err := turnResult(t, waiting); err != nil || !ran.Load() {
		t.Fatalf("next turn after the resume: ran=%t, %v", ran.Load(), err)
	}
}

func TestEmergencyInterruptsDrain(t *testing.T) {
	for name, escalate := range map[string]bool{"direct": false, "escalated from after_turn": true} {
		t.Run(name, func(t *testing.T) {
			g := newGate(t)
			_, ended := startTurn(t, g)
			all, exited := startTool(t, g)
			rev := uint64(1)
			if escalate {
				// The drain waits for the turn, which goes on.
				g.SetHivePause(context.Background(), paused(hold.PauseAfterTurn, rev, 0))
				rev++
				select {
				case err := <-ended:
					t.Fatalf("after_turn ended the turn: %v", err)
				case <-time.After(50 * time.Millisecond):
				}
				if !alive(all[0]) || !alive(all[1]) {
					t.Fatal("after_turn killed the running tool")
				}
			}
			rep := g.SetHivePause(context.Background(), paused(hold.PauseImmediate, rev, rev))
			if !rep.Latched || rep.Partial() {
				t.Fatalf("report %+v", rep)
			}
			requireDead(t, all)
			if err := turnResult(t, ended); !errors.Is(err, context.Canceled) {
				t.Fatalf("turn ended with %v, want cancelled", err)
			}
			if err := turnResult(t, exited); err == nil {
				t.Fatal("tool ended cleanly")
			}
			if !g.Closed() {
				t.Fatal("admission open after the emergency stop")
			}
		})
	}
}

func TestRapidStopResumeCancelsOldTurn(t *testing.T) {
	g := newGate(t)
	g.SetHivePause(context.Background(), running(3, 2))
	_, ended := startTurn(t, g)
	all, _ := startTool(t, g)

	// Stopped at 4 and resumed at 5 while the runner was disconnected.
	if rep := g.SetHivePause(context.Background(), running(5, 4)); !rep.Latched || rep.Partial() {
		t.Fatalf("report %+v", rep)
	}
	if err := turnResult(t, ended); !errors.Is(err, context.Canceled) {
		t.Fatalf("old turn ended with %v, want cancelled", err)
	}
	requireDead(t, all)
	if g.Closed() || g.Admit("inbox") != nil {
		t.Fatal("admission closed although resumed")
	}

	// A turn after the stop runs, and neither a repeat of the state nor a later
	// graceful pause that still names the old stop cancels it.
	finish, fresh := startTurn(t, g)
	g.SetHivePause(context.Background(), running(5, 4))
	g.SetHivePause(context.Background(), paused(hold.PauseAfterTurn, 6, 4))
	select {
	case err := <-fresh:
		t.Fatalf("fresh turn ended: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	close(finish)
	if err := turnResult(t, fresh); err != nil {
		t.Fatalf("fresh turn: %v", err)
	}

	// The revisions survive a restart: the old stop does not cancel new turns.
	s := storeIn(t)
	storedGate(t, s).SetHivePause(context.Background(), running(5, 4))
	g2 := storedGate(t, s)
	if rep := g2.Restore(); rep.Latched || g2.Closed() {
		t.Fatalf("a stored running state latched: %+v", rep)
	}
	finish, fresh = startTurn(t, g2)
	g2.SetHivePause(context.Background(), running(6, 4))
	close(finish)
	if err := turnResult(t, fresh); err != nil {
		t.Fatalf("turn after the restart: %v", err)
	}
}

func TestFlowAndHiveReleaseIndependentlyAcrossRestart(t *testing.T) {
	flow := hold.InterruptFromProto(interrupt())
	for _, mode := range []hold.PauseMode{hold.PauseAfterTurn, hold.PauseImmediate} {
		for _, flowFirst := range []bool{true, false} {
			t.Run(string(mode), func(t *testing.T) {
				s := storeIn(t)
				restart := func() *hold.Gate {
					g := storedGate(t, s)
					g.Restore()
					return g
				}
				g := storedGate(t, s)
				if flowFirst {
					g.Latch(context.Background(), flow)
					g.SetHivePause(context.Background(), paused(mode, 1, 0))
				} else {
					g.SetHivePause(context.Background(), paused(mode, 1, 0))
					if rep := g.Latch(context.Background(), flow); !rep.Latched {
						t.Fatal("the hold on a paused runner was not taken")
					}
				}

				g = restart()
				if g.Held() == nil || g.HivePause() != paused(mode, 1, 0) || !g.Closed() {
					t.Fatalf("after the restart: held %v, pause %+v", g.Held(), g.HivePause())
				}
				if flowFirst {
					if !g.Release(release("hld_1", 1)) {
						t.Fatal("release not taken")
					}
				} else {
					g.SetHivePause(context.Background(), running(2, 0))
				}
				for _, g := range []*hold.Gate{g, restart()} {
					if !g.Closed() || !errors.Is(g.Admit("inbox"), hold.ErrLatched) {
						t.Fatal("ending one source opened admission")
					}
					if held := g.Held() != nil; held == flowFirst || g.HivePause().Paused != flowFirst {
						t.Fatalf("held=%t paused=%t", held, g.HivePause().Paused)
					}
				}

				g = restart()
				if flowFirst {
					g.SetHivePause(context.Background(), running(2, 0))
				} else if !g.Release(release("hld_1", 1)) {
					t.Fatal("release not taken")
				}
				if g.Closed() || restart().Closed() {
					t.Fatal("admission closed after both ended")
				}
			})
		}
	}
}

func TestFlowHoldCancelsTurnLeftByAfterTurnPause(t *testing.T) {
	g := newGate(t)
	_, ended := startTurn(t, g)
	all, _ := startTool(t, g)
	g.SetHivePause(context.Background(), paused(hold.PauseAfterTurn, 1, 0))
	var reports atomic.Int32
	h := g.Handler(own, func(_ *hold.Interrupt, rep hold.Report) {
		if !rep.Partial() {
			reports.Add(1)
		}
	})
	h(context.Background(), holdclient.Event{Kind: holdclient.KindHold, Interrupt: interrupt()})
	if reports.Load() != 1 {
		t.Fatal("the hold's outcome was not reported")
	}
	if err := turnResult(t, ended); !errors.Is(err, context.Canceled) {
		t.Fatalf("turn ended with %v", err)
	}
	requireDead(t, all)
}

func TestFailedCancelStaysUnconfirmedForTheOtherSource(t *testing.T) {
	g := newGate(t)
	remove, _ := g.OnCancel("stuck stream", func(context.Context) error { return errors.New("still open") })
	if rep := g.SetHivePause(context.Background(), paused(hold.PauseImmediate, 1, 1)); !rep.Partial() {
		t.Fatalf("report %+v", rep)
	}
	// Flow must not be told that everything stopped.
	if rep := g.Latch(context.Background(), hold.InterruptFromProto(interrupt())); !rep.Latched || !rep.Partial() {
		t.Fatalf("report %+v", rep)
	}
	remove()
}

func TestWaitAfterEmergencyIsDropped(t *testing.T) {
	g := newGate(t)
	g.SetHivePause(context.Background(), paused(hold.PauseAfterTurn, 1, 0))
	waited := make(chan error, 1)
	go func() { waited <- g.Wait(context.Background(), "turn") }()
	time.Sleep(50 * time.Millisecond)
	g.SetHivePause(context.Background(), running(3, 2)) // the stop at 2 was missed
	if err := turnResult(t, waited); !errors.Is(err, hold.ErrReleased) {
		t.Fatalf("wait %v, want ErrReleased", err)
	}
}

func TestStalePauseStateIgnored(t *testing.T) {
	g := newGate(t)
	g.SetHivePause(context.Background(), paused(hold.PauseImmediate, 5, 5))
	g.SetHivePause(context.Background(), running(4, 3))
	g.SetHivePause(context.Background(), running(5, 5))
	if !g.Closed() {
		t.Fatal("a stale resume opened admission")
	}
}

func TestCorruptPauseStateHeldUntilHiveNamesIt(t *testing.T) {
	for _, content := range []string{"{not json", "{}", `{"paused":true,"mode":"other","revision":3}`} {
		s := storeIn(t)
		if err := os.WriteFile(s.PausePath(), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		g := storedGate(t, s)
		rep := g.Restore()
		if !rep.Latched || !rep.Partial() || rep.Reason != hold.ReasonCorruptState || !g.Closed() {
			t.Fatalf("%s: restore %+v", content, rep)
		}
		if g.Held() != nil {
			t.Fatalf("%s: a corrupt pause made a Flow hold", content)
		}
		g.SetHivePause(context.Background(), running(1, 0))
		if g.Closed() {
			t.Fatalf("%s: still closed after Hive named the state", content)
		}
	}
}

func TestUnwritablePauseStoreStillPauses(t *testing.T) {
	blocker := t.TempDir() + "/file"
	if err := os.WriteFile(blocker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	g := storedGate(t, hold.NewStore(blocker+"/"+hold.StateFile))
	rep := g.SetHivePause(context.Background(), paused(hold.PauseAfterTurn, 1, 0))
	if !g.Closed() || !rep.Partial() {
		t.Fatalf("closed=%t report %+v", g.Closed(), rep)
	}
}

func TestInterruptedTurnAndResumedWaitAreNamed(t *testing.T) {
	g := newGate(t)
	_, ended := startTurn(t, g)
	g.SetHivePause(context.Background(), running(3, 2)) // a missed stop: the gate is open again
	if err := turnResult(t, ended); !errors.Is(err, hold.ErrInterrupted) || !errors.Is(err, context.Canceled) {
		t.Fatalf("turn ended with %v", err)
	}
	if err := g.Turn(context.Background(), "turn", func(context.Context) error { return errors.New("own") }); errors.Is(err, hold.ErrInterrupted) {
		t.Fatalf("a turn that failed by itself: %v", err)
	}

	// Only a wait without a Flow hold ends with ErrResumed.
	for _, flow := range []bool{false, true} {
		g := newGate(t)
		g.SetHivePause(context.Background(), paused(hold.PauseImmediate, 1, 1))
		waited := make(chan error, 1)
		go func() { waited <- g.Wait(context.Background(), "turn") }()
		time.Sleep(50 * time.Millisecond)
		if flow {
			g.Latch(context.Background(), hold.InterruptFromProto(interrupt()))
			g.Release(release("hld_1", 1))
		}
		g.SetHivePause(context.Background(), running(2, 1))
		if err := turnResult(t, waited); !errors.Is(err, hold.ErrReleased) || errors.Is(err, hold.ErrResumed) == flow {
			t.Fatalf("flow=%t: wait %v", flow, err)
		}
	}
}

func TestPauseFromProto(t *testing.T) {
	for _, c := range []struct {
		in   *hivev1.AgentPauseState
		want hold.HivePause
	}{
		{nil, hold.HivePause{}},
		{&hivev1.AgentPauseState{Revision: 43, LastStopRevision: 42, Reason: "test"}, running43},
		{&hivev1.AgentPauseState{Paused: true, Mode: hivev1.AgentPauseMode_AGENT_PAUSE_MODE_AFTER_TURN, Revision: 4, LastStopRevision: 2, Reason: "test"},
			paused(hold.PauseAfterTurn, 4, 2)},
		{&hivev1.AgentPauseState{Paused: true, Mode: hivev1.AgentPauseMode_AGENT_PAUSE_MODE_IMMEDIATE, Revision: 5, LastStopRevision: 5, Reason: "test"},
			paused(hold.PauseImmediate, 5, 5)},
	} {
		if got := hold.PauseFromProto(c.in); got != c.want {
			t.Errorf("%v: %+v, want %+v", c.in, got, c.want)
		}
	}
	// A mode of a newer Hive pauses after the turn.
	g := newGate(t)
	g.SetHivePause(context.Background(), hold.PauseFromProto(&hivev1.AgentPauseState{Paused: true, Mode: 9, Revision: 1}))
	if p := g.HivePause(); !p.Paused || p.Mode != hold.PauseAfterTurn || g.Interrupting() || !g.Closed() {
		t.Fatalf("pause %+v", p)
	}
}

var running43 = hold.HivePause{Revision: 43, LastEmergencyRevision: 42, Reason: "test"}
