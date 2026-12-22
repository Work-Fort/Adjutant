// SPDX-License-Identifier: Apache-2.0

package holdclient_test

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	adjutantv1 "github.com/Work-Fort/Proto/gen/go/workfort/adjutant/v1"
	flowv1 "github.com/Work-Fort/Proto/gen/go/workfort/flow/v1"
	"github.com/Work-Fort/Proto/wire"

	"github.com/Work-Fort/Adjutant/native/internal/holdclient"
)

// reporter returns a Reporter that acks through a real Client to f.
func reporter(t *testing.T, f *fakeFlow) (*holdclient.Reporter, *holdclient.Client) {
	t.Helper()
	if f.ack == nil {
		f.ack = raw(http.StatusOK, `{}`)
	}
	c, _, _ := start(t, f, nil)
	r, err := holdclient.NewReporter(holdclient.ReporterConfig{
		Ack: c, Attempt: c.Attempt(), MinBackoff: time.Millisecond, MaxBackoff: 4 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	return r, c
}

// acks decodes every ack Flow received, in order.
func (f *fakeFlow) acks(t *testing.T) []*adjutantv1.RunnerControlStatus {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []*adjutantv1.RunnerControlStatus
	for _, b := range f.acked {
		var st adjutantv1.RunnerControlStatus
		if err := wire.Unmarshal(b, &st); err != nil {
			t.Fatalf("ack body %s: %v", b, err)
		}
		out = append(out, &st)
	}
	return out
}

func statuses(acks []*adjutantv1.RunnerControlStatus) string {
	var s []string
	for _, a := range acks {
		x := a.GetStatus()
		if a.GetReason() != "" {
			x += "/" + a.GetReason()
		}
		s = append(s, x)
	}
	return strings.Join(s, ",")
}

func interrupt(c *holdclient.Client, id string, gen uint32) *adjutantv1.RunnerInterrupt {
	return &adjutantv1.RunnerInterrupt{HoldId: id, Generation: gen, Attempt: c.Attempt(), Reason: "test"}
}

func release(c *holdclient.Client, id string, gen uint32) *adjutantv1.RunnerRelease {
	return &adjutantv1.RunnerRelease{HoldId: id, Generation: gen, Attempt: c.Attempt()}
}

func TestStatusOrder(t *testing.T) {
	f := &fakeFlow{}
	r, c := reporter(t, f)
	ctx := context.Background()
	if _, latch := r.Interrupt(ctx, interrupt(c, "hld_1", 2)); !latch {
		t.Fatal("new hold not latched")
	}
	r.Holding(ctx, "hld_1", 2)
	r.Quiesced(ctx, "hld_1", 2)
	if _, resume := r.Release(ctx, release(c, "hld_1", 2)); !resume {
		t.Fatal("release did not resume")
	}
	acks := f.acks(t)
	if got := statuses(acks); got != "accepted,holding,quiesced,released" {
		t.Fatalf("statuses %s", got)
	}
	for _, a := range acks {
		if a.GetHoldId() != "hld_1" || a.GetGeneration() != 2 || a.GetAttempt().GetWorker().GetSpawnAttemptId() != "spa_test" || a.GetUpdatedAt() == nil {
			t.Fatalf("ack %v", a)
		}
	}
}

func TestStatusNeverMovesBack(t *testing.T) {
	f := &fakeFlow{}
	r, c := reporter(t, f)
	ctx := context.Background()
	r.Interrupt(ctx, interrupt(c, "hld_1", 1))
	r.Quiesced(ctx, "hld_1", 1)
	// Late steps change nothing and send nothing.
	if st := r.Holding(ctx, "hld_1", 1); st.GetStatus() != holdclient.StatusQuiesced {
		t.Fatalf("late holding answered %v", st)
	}
	r.Partial(ctx, "hld_1", 1, holdclient.ReasonCleanupTimeout, 1)
	if got := statuses(f.acks(t)); got != "accepted,quiesced" {
		t.Fatalf("statuses %s", got)
	}
	// Steps for other generations or holds are ignored.
	if st := r.Holding(ctx, "hld_1", 7); st != nil {
		t.Fatalf("other generation answered %v", st)
	}
	if st := r.Holding(ctx, "hld_x", 1); st != nil {
		t.Fatalf("unknown hold answered %v", st)
	}
}

func TestPartialOnCleanupTimeout(t *testing.T) {
	f := &fakeFlow{}
	r, c := reporter(t, f)
	ctx := context.Background()
	r.Interrupt(ctx, interrupt(c, "hld_1", 1))
	r.Holding(ctx, "hld_1", 1)
	st := r.Settle(ctx, "hld_1", 1, 20*time.Millisecond, func(ctx context.Context) (int, error) {
		<-ctx.Done() // a cancel that never confirms
		return 2, ctx.Err()
	})
	if st.GetStatus() != holdclient.StatusPartial || st.GetReason() != holdclient.ReasonCleanupTimeout {
		t.Fatalf("status %v", st)
	}
	if !strings.Contains(st.GetDetail(), "2 local cancels") || !strings.Contains(st.GetDetail(), "not undone") {
		t.Fatalf("detail %q", st.GetDetail())
	}
	if got := statuses(f.acks(t)); got != "accepted,holding,partial/cleanup_timeout" {
		t.Fatalf("statuses %s", got)
	}
	// Release still follows a partial hold.
	r.Release(ctx, release(c, "hld_1", 1))
	if got := statuses(f.acks(t)); !strings.HasSuffix(got, ",released") {
		t.Fatalf("statuses %s", got)
	}
}

func TestSettleQuiesced(t *testing.T) {
	f := &fakeFlow{}
	r, c := reporter(t, f)
	ctx := context.Background()
	r.Interrupt(ctx, interrupt(c, "hld_1", 1))
	st := r.Settle(ctx, "hld_1", 1, time.Second, func(context.Context) (int, error) { return 0, nil })
	if st.GetStatus() != holdclient.StatusQuiesced {
		t.Fatalf("status %v", st)
	}
}

func TestRefusedReasons(t *testing.T) {
	ctx := context.Background()
	t.Run("stale_generation interrupt", func(t *testing.T) {
		f := &fakeFlow{}
		r, c := reporter(t, f)
		r.Interrupt(ctx, interrupt(c, "hld_1", 3))
		if st, latch := r.Interrupt(ctx, interrupt(c, "hld_1", 2)); latch || st.GetReason() != holdclient.ReasonStaleGeneration {
			t.Fatalf("status %v latch %v", st, latch)
		}
		if r.Status("hld_1").GetStatus() != holdclient.StatusAccepted {
			t.Fatal("refusal changed the hold")
		}
	})
	t.Run("stale_generation release", func(t *testing.T) {
		f := &fakeFlow{}
		r, c := reporter(t, f)
		r.Interrupt(ctx, interrupt(c, "hld_1", 3))
		if st, resume := r.Release(ctx, release(c, "hld_1", 2)); resume || st.GetReason() != holdclient.ReasonStaleGeneration {
			t.Fatalf("status %v resume %v", st, resume)
		}
	})
	t.Run("attempt_mismatch", func(t *testing.T) {
		f := &fakeFlow{}
		r, _ := reporter(t, f)
		other := holdclient.WorkerAttempt("spa_other", "vm_other")
		st, latch := r.Interrupt(ctx, &adjutantv1.RunnerInterrupt{HoldId: "hld_1", Generation: 1, Attempt: other})
		if latch || st.GetStatus() != holdclient.StatusRefused || st.GetReason() != holdclient.ReasonAttemptMismatch {
			t.Fatalf("status %v latch %v", st, latch)
		}
		if st.GetAttempt().GetWorker().GetSpawnAttemptId() != "spa_test" {
			t.Fatalf("refusal names attempt %v, want the runner's own", st.GetAttempt())
		}
		st, resume := r.Release(ctx, &adjutantv1.RunnerRelease{HoldId: "hld_1", Generation: 1, Attempt: other})
		if resume || st.GetReason() != holdclient.ReasonAttemptMismatch {
			t.Fatalf("release status %v", st)
		}
	})
	t.Run("unknown_hold", func(t *testing.T) {
		f := &fakeFlow{}
		r, c := reporter(t, f)
		if st, resume := r.Release(ctx, release(c, "hld_never", 1)); resume || st.GetReason() != holdclient.ReasonUnknownHold {
			t.Fatalf("status %v", st)
		}
		r.Interrupt(ctx, interrupt(c, "hld_1", 1))
		if st, _ := r.Release(ctx, release(c, "hld_1", 5)); st.GetReason() != holdclient.ReasonUnknownHold {
			t.Fatalf("unseen generation: %v", st)
		}
	})
	f := &fakeFlow{}
	r, c := reporter(t, f)
	r.Release(ctx, release(c, "hld_never", 1))
	acks := f.acks(t)
	if len(acks) != 1 || acks[0].GetStatus() != holdclient.StatusRefused || acks[0].GetReason() != holdclient.ReasonUnknownHold {
		t.Fatalf("acks %s", statuses(acks))
	}
}

func TestDuplicateAndReorderedControls(t *testing.T) {
	f := &fakeFlow{}
	r, c := reporter(t, f)
	ctx := context.Background()
	r.Interrupt(ctx, interrupt(c, "hld_1", 1))
	r.Holding(ctx, "hld_1", 1)
	// A duplicate interrupt answers with the current status and is not latched again.
	st, latch := r.Interrupt(ctx, interrupt(c, "hld_1", 1))
	if latch || st.GetStatus() != holdclient.StatusHolding {
		t.Fatalf("duplicate: %v latch %v", st, latch)
	}
	r.Release(ctx, release(c, "hld_1", 1))
	// A duplicate release and a late interrupt answer "released".
	if st, resume := r.Release(ctx, release(c, "hld_1", 1)); resume || st.GetStatus() != holdclient.StatusReleased {
		t.Fatalf("duplicate release: %v", st)
	}
	if st, latch := r.Interrupt(ctx, interrupt(c, "hld_1", 1)); latch || st.GetStatus() != holdclient.StatusReleased {
		t.Fatalf("late interrupt: %v", st)
	}
	if got := statuses(f.acks(t)); got != "accepted,holding,holding,released,released,released" {
		t.Fatalf("statuses %s", got)
	}
	// A newer generation is a new hold.
	if st, latch := r.Interrupt(ctx, interrupt(c, "hld_1", 2)); !latch || st.GetStatus() != holdclient.StatusAccepted || st.GetGeneration() != 2 {
		t.Fatalf("newer generation: %v latch %v", st, latch)
	}
}

func TestAckRetriesBounded(t *testing.T) {
	var mu sync.Mutex
	n := 0
	f := &fakeFlow{ack: func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		n++
		mu.Unlock()
		w.WriteHeader(http.StatusServiceUnavailable)
	}}
	r, c := reporter(t, f)
	r.Interrupt(context.Background(), interrupt(c, "hld_1", 1))
	mu.Lock()
	defer mu.Unlock()
	if n != holdclient.DefaultAckAttempts {
		t.Fatalf("%d tries, want %d", n, holdclient.DefaultAckAttempts)
	}
}

func TestAckRetrySucceeds(t *testing.T) {
	var mu sync.Mutex
	n := 0
	f := &fakeFlow{ack: func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		n++
		fail := n < 3
		mu.Unlock()
		if fail {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		w.WriteHeader(http.StatusOK)
	}}
	r, c := reporter(t, f)
	r.Interrupt(context.Background(), interrupt(c, "hld_1", 1))
	r.Holding(context.Background(), "hld_1", 1)
	mu.Lock()
	defer mu.Unlock()
	if n != 4 {
		t.Fatalf("%d tries, want 4", n)
	}
}

func TestConflictStopsHold(t *testing.T) {
	conflict, _ := wire.Marshal(&flowv1.HoldConflict{Code: "stale_generation"})
	f := &fakeFlow{ack: raw(http.StatusConflict, string(conflict))}
	r, c := reporter(t, f)
	ctx := context.Background()
	r.Interrupt(ctx, interrupt(c, "hld_1", 1))
	r.Holding(ctx, "hld_1", 1)
	r.Quiesced(ctx, "hld_1", 1)
	r.Interrupt(ctx, interrupt(c, "hld_1", 0))
	r.Release(ctx, release(c, "hld_1", 1))
	// One try, no retries, nothing more for that hold.
	if got := statuses(f.acks(t)); got != "accepted" {
		t.Fatalf("statuses %s", got)
	}
	// The local state still moves on.
	if r.Status("hld_1").GetStatus() != holdclient.StatusReleased {
		t.Fatalf("status %v", r.Status("hld_1"))
	}
	// Other holds are still reported.
	r.Interrupt(ctx, interrupt(c, "hld_2", 1))
	if got := statuses(f.acks(t)); got != "accepted,accepted" {
		t.Fatalf("statuses %s", got)
	}
}

func TestDetailRedacted(t *testing.T) {
	f := &fakeFlow{}
	r, c := reporter(t, f)
	ctx := context.Background()
	secret := "sfk_test_not_a_real_key"
	prompt := "Please summarise the secret plan"
	in := interrupt(c, "hld_1", 1)
	in.Reason = prompt + " " + secret
	r.Interrupt(ctx, in)
	r.Holding(ctx, "hld_1", 1)
	r.Partial(ctx, "hld_1", 1, prompt+" Bearer "+secret, -1)
	r.Release(ctx, release(c, "hld_1", 1))
	r.Release(ctx, release(c, "hld_2", 1))
	acks := f.acks(t)
	if len(acks) != 5 {
		t.Fatalf("acks %s", statuses(acks))
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for i, b := range f.acked {
		s := string(b)
		for _, bad := range []string{secret, prompt, "Bearer", testToken, "were undone", "rolled back"} {
			if strings.Contains(s, bad) {
				t.Fatalf("ack %d carries %q: %s", i, bad, s)
			}
		}
	}
	if acks[2].GetReason() != "unspecified" {
		t.Fatalf("free-text reason passed through: %q", acks[2].GetReason())
	}
}

func TestNewReporterNeedsAckerAndAttempt(t *testing.T) {
	if _, err := holdclient.NewReporter(holdclient.ReporterConfig{Attempt: holdclient.WorkerAttempt("a", "b")}); err == nil {
		t.Fatal("no error without acker")
	}
	f := &fakeFlow{}
	_, c := reporter(t, f)
	if _, err := holdclient.NewReporter(holdclient.ReporterConfig{Ack: c}); err == nil {
		t.Fatal("no error without attempt")
	}
}
