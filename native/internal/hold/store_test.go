// SPDX-License-Identifier: Apache-2.0

package hold_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	adjutantv1 "github.com/Work-Fort/Proto/gen/go/workfort/adjutant/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/Work-Fort/Adjutant/native/internal/hold"
	"github.com/Work-Fort/Adjutant/native/internal/holdclient"
)

// Synthetic holds only, against no real Flow.

func storeIn(t *testing.T) *hold.Store {
	t.Helper()
	return hold.NewStore(filepath.Join(t.TempDir(), hold.StateFile))
}

func storedGate(t *testing.T, s *hold.Store) *hold.Gate {
	t.Helper()
	return hold.New(hold.Options{Deadline: time.Second, Logf: t.Logf, Store: s})
}

func release(id string, gen uint32) *hold.Release {
	return &hold.Release{HoldID: id, Generation: gen}
}

func TestHoldStoredBeforeCancel(t *testing.T) {
	s := storeIn(t)
	g := storedGate(t, s)
	var stored atomic.Bool
	if _, err := g.OnCancel("turn", func(context.Context) error {
		st, err := s.Load()
		stored.Store(err == nil && st.HoldID == "hld_1")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	g.Latch(context.Background(), hold.InterruptFromProto(interrupt()))
	if !stored.Load() {
		t.Fatal("the hold was not stored before the turn was cancelled")
	}
	loaded, err := s.Load()
	if err != nil || loaded.HoldID != "hld_1" || loaded.Generation != 1 ||
		loaded.Attempt != (hold.Attempt{Kind: hold.AttemptWorker, SpawnAttemptID: "spa_1", VMID: "vm_1"}) {
		t.Fatalf("loaded %+v, %v", loaded, err)
	}
	// The file is a RunnerControlStatus, which older runners read too.
	b, err := os.ReadFile(s.Path())
	if err != nil {
		t.Fatal(err)
	}
	st := &adjutantv1.RunnerControlStatus{}
	if err := protojson.Unmarshal(b, st); err != nil || st.GetHoldId() != "hld_1" || st.GetGeneration() != 1 ||
		st.GetStatus() != hold.StateHolding || !proto.Equal(st.GetAttempt(), own) {
		t.Fatalf("stored %v, %v", st, err)
	}
}

func TestHoldRestartStillLatched(t *testing.T) {
	s := storeIn(t)
	storedGate(t, s).Latch(context.Background(), hold.InterruptFromProto(interrupt()))

	// The runner (or VM) restarts: a new gate on the same state directory.
	g := storedGate(t, s)
	rep := g.Restore()
	if !rep.Latched || !rep.Restored || rep.Partial() {
		t.Fatalf("restore %+v", rep)
	}
	if !g.Closed() || !errors.Is(g.Admit("inbox"), hold.ErrLatched) {
		t.Fatal("admission open after a restart with a stored hold")
	}
	select {
	case <-g.Latched():
	default:
		t.Fatal("Latched not closed after restore")
	}
	if h := g.Held(); h == nil || h.HoldID != "hld_1" || h.Generation != 1 {
		t.Fatalf("held %v", h)
	}
	// And again: still latched, nothing released it.
	g3 := storedGate(t, s)
	g3.Restore()
	if !g3.Closed() {
		t.Fatal("second restart opened admission")
	}
}

func TestNoStoredHoldStaysOpen(t *testing.T) {
	g := storedGate(t, storeIn(t))
	if rep := g.Restore(); rep.Latched || g.Closed() {
		t.Fatalf("restore without a hold latched: %+v", rep)
	}
	if g.Held() != nil {
		t.Fatal("held without a hold")
	}
}

func TestStaleGenerationReleaseIgnored(t *testing.T) {
	s := storeIn(t)
	g := storedGate(t, s)
	in := interrupt()
	in.Generation = 2
	g.Latch(context.Background(), hold.InterruptFromProto(in))
	for _, rel := range []*hold.Release{release("hld_1", 1), release("hld_1", 3), release("hld_2", 2)} {
		if g.Release(rel) {
			t.Fatalf("release %v reopened the gate", rel)
		}
	}
	if !g.Closed() {
		t.Fatal("a mismatched release opened admission")
	}
	g2 := storedGate(t, s)
	g2.Restore()
	if !g2.Closed() {
		t.Fatal("a mismatched release cleared the stored hold")
	}
}

func TestMatchingReleaseFreshStartNoReplay(t *testing.T) {
	s := storeIn(t)
	storedGate(t, s).Latch(context.Background(), hold.InterruptFromProto(interrupt()))

	// After a restart, the turn that was interrupted waits on the gate.
	g := storedGate(t, s)
	g.Restore()
	var ran atomic.Int32
	waited := make(chan error, 1)
	go func() {
		if err := g.Wait(context.Background(), "interrupted turn"); err != nil {
			waited <- err
			return
		}
		ran.Add(1) // the interrupted turn would run again here
		waited <- nil
	}()
	time.Sleep(50 * time.Millisecond) // let the turn reach the gate

	if !g.Release(release("hld_1", 1)) {
		t.Fatal("matching release did not reopen the gate")
	}
	select {
	case err := <-waited:
		if !errors.Is(err, hold.ErrReleased) {
			t.Fatalf("wait returned %v, want ErrReleased", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("wait did not end on the release")
	}
	if ran.Load() != 0 {
		t.Fatal("the interrupted turn ran again after the release")
	}
	if g.Closed() || g.Admit("next turn") != nil || g.Interrupt() != nil {
		t.Fatal("admission still closed after the release")
	}
	if g.Wait(context.Background(), "next turn") != nil {
		t.Fatal("a fresh start waited after the release")
	}
	if _, err := os.Stat(s.Path()); !os.IsNotExist(err) {
		t.Fatalf("stored hold left after the release: %v", err)
	}
	g2 := storedGate(t, s)
	if g2.Restore(); g2.Closed() {
		t.Fatal("restart after the release latched")
	}
	// A second release of the same hold does nothing.
	if g.Release(release("hld_1", 1)) {
		t.Fatal("second release reported a reopen")
	}
	// The gate latches again on the next hold.
	in := interrupt()
	in.HoldId, in.Generation = "hld_2", 1
	if !g.Latch(context.Background(), hold.InterruptFromProto(in)).Latched || !g.Closed() {
		t.Fatal("gate did not latch again after a release")
	}
}

func TestDrainOrTimeoutKeepsHold(t *testing.T) {
	s := storeIn(t)
	g := storedGate(t, s)
	g.Latch(context.Background(), hold.InterruptFromProto(interrupt()))

	// A timeout or a drain ends only the wait.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if err := g.Wait(ctx, "turn"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("wait %v", err)
	}
	drain, stop := context.WithCancel(context.Background())
	stop()
	if err := g.Wait(drain, "drain"); !errors.Is(err, context.Canceled) {
		t.Fatalf("wait %v", err)
	}
	for _, what := range []string{"profile reload", "retry", "cron"} {
		if !errors.Is(g.Admit(what), hold.ErrLatched) {
			t.Fatalf("%s admitted while held", what)
		}
	}
	if !g.Closed() {
		t.Fatal("timeout or drain cleared the hold")
	}
	if st, err := s.Load(); err != nil || st.HoldID != "hld_1" {
		t.Fatalf("stored hold gone: %v %v", st, err)
	}
}

func TestCorruptStateHeldPartial(t *testing.T) {
	s := storeIn(t)
	if err := os.WriteFile(s.Path(), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	g := storedGate(t, s)
	rep := g.Restore()
	if !rep.Latched || !rep.Partial() || rep.Reason != hold.ReasonCorruptState {
		t.Fatalf("restore %+v", rep)
	}
	if !g.Closed() {
		t.Fatal("corrupt state left admission open")
	}
	// No hold known: no release opens it.
	if g.Release(release("hld_1", 1)) || !g.Closed() {
		t.Fatal("release of an unknown hold opened a corrupt-state latch")
	}
	// Flow names the hold (for the old incarnation): it becomes the hold.
	old := holdclient.AgentAttempt("inc_old")
	handle := g.Handler(holdclient.AgentAttempt("inc_new"), nil)
	handle(context.Background(), holdclient.Event{Kind: holdclient.KindHold,
		Interrupt: &adjutantv1.RunnerInterrupt{HoldId: "hld_9", Generation: 4, Attempt: old}})
	if st, err := s.Load(); err != nil || st.HoldID != "hld_9" || st.Generation != 4 {
		t.Fatalf("stored %v %v", st, err)
	}
	handle(context.Background(), holdclient.Event{Kind: holdclient.KindRelease,
		Release: &adjutantv1.RunnerRelease{HoldId: "hld_9", Generation: 4, Attempt: old}})
	if g.Closed() {
		t.Fatal("matching release did not open the gate")
	}
}

func TestEmptyStateFileIsCorrupt(t *testing.T) {
	s := storeIn(t)
	if err := os.WriteFile(s.Path(), []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	g := storedGate(t, s)
	if rep := g.Restore(); !rep.Partial() || !g.Closed() {
		t.Fatalf("restore %+v", rep)
	}
}

func TestRestartedPersistentRunnerKeepsOldHold(t *testing.T) {
	s := storeIn(t)
	old := holdclient.AgentAttempt("inc_old")
	storedGate(t, s).Latch(context.Background(), hold.InterruptFromProto(&adjutantv1.RunnerInterrupt{HoldId: "hld_1", Generation: 2, Attempt: old}))

	// A new incarnation: its own attempt differs from the stored one.
	g := storedGate(t, s)
	g.Restore()
	handle := g.Handler(holdclient.AgentAttempt("inc_new"), nil)
	// Flow still names the old incarnation; the latch stays.
	handle(context.Background(), holdclient.Event{Kind: holdclient.KindHold,
		Interrupt: &adjutantv1.RunnerInterrupt{HoldId: "hld_1", Generation: 2, Attempt: old}})
	if !g.Closed() {
		t.Fatal("hold for the old incarnation did not stay latched")
	}
	// A stale release is ignored; the matching one releases.
	handle(context.Background(), holdclient.Event{Kind: holdclient.KindRelease,
		Release: &adjutantv1.RunnerRelease{HoldId: "hld_1", Generation: 1, Attempt: old}})
	if !g.Closed() {
		t.Fatal("stale release opened the gate")
	}
	handle(context.Background(), holdclient.Event{Kind: holdclient.KindRelease,
		Release: &adjutantv1.RunnerRelease{HoldId: "hld_1", Generation: 2, Attempt: old}})
	if g.Closed() {
		t.Fatal("matching release for the old incarnation did not open the gate")
	}
}

func TestUnwritableStoreStillLatches(t *testing.T) {
	dir := t.TempDir()
	blocker := filepath.Join(dir, "file")
	if err := os.WriteFile(blocker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	g := storedGate(t, hold.NewStore(filepath.Join(blocker, hold.StateFile)))
	rep := g.Latch(context.Background(), hold.InterruptFromProto(interrupt()))
	if !g.Closed() || !rep.Partial() {
		t.Fatalf("latch %+v closed=%v", rep, g.Closed())
	}
}
