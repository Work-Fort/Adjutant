// SPDX-License-Identifier: Apache-2.0

package hold_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	adjutantv1 "github.com/Work-Fort/Proto/gen/go/workfort/adjutant/v1"
	flowv1 "github.com/Work-Fort/Proto/gen/go/workfort/flow/v1"

	"github.com/Work-Fort/Adjutant/native/internal/hold"
	"github.com/Work-Fort/Adjutant/native/internal/holdclient"
)

var own = holdclient.WorkerAttempt("spa_1", "vm_1")

func interrupt() *adjutantv1.RunnerInterrupt {
	return &adjutantv1.RunnerInterrupt{HoldId: "hld_1", Generation: 1, Attempt: own, Reason: "test"}
}

func newGate(t *testing.T) *hold.Gate {
	t.Helper()
	return hold.New(hold.Options{Deadline: time.Second, Logf: t.Logf})
}

func alive(pid int) bool {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return false
	}
	s := string(b)
	f := strings.Fields(s[strings.LastIndexByte(s, ')')+1:])
	return f[0] != "Z" && f[0] != "X"
}

// pids reads the pids a test script wrote, one per line.
func pids(t *testing.T, path string, want int) []int {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		b, _ := os.ReadFile(path)
		var out []int
		for _, l := range strings.Fields(string(b)) {
			if n, err := strconv.Atoi(l); err == nil {
				out = append(out, n)
			}
		}
		if len(out) >= want {
			return out
		}
		if time.Now().After(deadline) {
			t.Fatalf("script wrote %d pid(s), want %d", len(out), want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestAdmissionRefusedWhileLatched(t *testing.T) {
	g := newGate(t)
	for _, what := range []string{"inbox", "cron", "retry", "profile reload", "warmup", "background start", "hand-in", "requeue"} {
		if err := g.Admit(what); err != nil {
			t.Fatalf("open gate refused %s: %v", what, err)
		}
	}
	g.Latch(context.Background(), hold.InterruptFromProto(interrupt()))
	for _, what := range []string{"inbox", "cron", "retry", "profile reload", "warmup", "background start", "hand-in", "requeue"} {
		if !errors.Is(g.Admit(what), hold.ErrLatched) {
			t.Errorf("latched gate admitted %s", what)
		}
	}
	select {
	case <-g.Latched():
	default:
		t.Error("Latched() not closed")
	}
	if g.Interrupt().HoldID != "hld_1" {
		t.Error("interrupt not kept")
	}
}

func TestLatchBeforeCancel(t *testing.T) {
	g := newGate(t)
	var closedFirst atomic.Bool
	_, _ = g.OnCancel("turn", func(context.Context) error {
		closedFirst.Store(g.Closed() && errors.Is(g.Admit("inbox"), hold.ErrLatched))
		return nil
	})
	g.Latch(context.Background(), hold.InterruptFromProto(interrupt()))
	if !closedFirst.Load() {
		t.Fatal("canceller ran before admission closed")
	}
}

func TestBlockedModel(t *testing.T) {
	g := newGate(t)
	var cancelled atomic.Bool
	_, _ = g.OnCancel("acp session/cancel", func(ctx context.Context) error {
		cancelled.Store(true)
		return nil
	})
	// A model that never answers and ignores ctx: the deadline bounds it.
	_, _ = g.OnCancel("native stream", func(ctx context.Context) error {
		select {}
	})
	start := time.Now()
	rep := g.Latch(context.Background(), hold.InterruptFromProto(interrupt()))
	if took := time.Since(start); took > 3*time.Second {
		t.Fatalf("Latch took %s, want within the deadline", took)
	}
	if !cancelled.Load() {
		t.Error("cooperative canceller not run")
	}
	if len(rep.Failed) != 1 || rep.Failed[0] != "native stream" || !rep.Partial() {
		t.Errorf("report = %+v, want the blocked stream as failed", rep)
	}
}

func TestLongToolWithDescendants(t *testing.T) {
	g := newGate(t)
	out := t.TempDir() + "/pids"
	// A child, a grandchild in a session of its own and a background job.
	script := `echo $$ >>"$1"; sleep 300 & echo $! >>"$1"; setsid sh -c 'echo $$ >>"$1"; sleep 300 & echo $! >>"$1"; wait' sh "$1" & nohup sleep 300 >/dev/null 2>&1 & echo $! >>"$1"; wait`
	cmd := exec.Command("sh", "-c", script, "sh", out)
	done, err := g.Start(cmd, "bash tool")
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	go func() { _ = cmd.Wait() }()
	all := pids(t, out, 5)
	rep := g.Latch(context.Background(), hold.InterruptFromProto(interrupt()))
	if len(rep.Survivors) != 0 {
		t.Fatalf("survivors: %v", rep.Survivors)
	}
	for _, pid := range all {
		if alive(pid) {
			t.Errorf("pid %d still alive", pid)
		}
	}
	if !alive(os.Getpid()) {
		t.Fatal("control loop killed")
	}
}

func TestBackgroundJob(t *testing.T) {
	g := newGate(t)
	out := t.TempDir() + "/pids"
	// The job runner starts the job and tracks it, like jobs.Start.
	cmd := exec.Command("sh", "-c", `echo $$ >>"$1"; (sleep 300; echo never) & echo $! >>"$1"; wait`, "sh", out)
	done, err := g.Start(cmd, "background job")
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	exited := make(chan struct{})
	go func() { _ = cmd.Wait(); close(exited) }()
	all := pids(t, out, 2)
	g.Latch(context.Background(), hold.InterruptFromProto(interrupt()))
	select {
	case <-exited:
	case <-time.After(3 * time.Second):
		t.Fatal("job did not end")
	}
	for _, pid := range all {
		if alive(pid) {
			t.Errorf("pid %d still alive", pid)
		}
	}
}

func TestToolLaunchRefusedAfterLatch(t *testing.T) {
	g := newGate(t)
	g.Latch(context.Background(), hold.InterruptFromProto(interrupt()))
	cmd := exec.Command("sh", "-c", "exit 0")
	if _, err := g.Start(cmd, "bash tool"); !errors.Is(err, hold.ErrLatched) {
		t.Fatalf("Start = %v, want ErrLatched", err)
	}
	if cmd.Process != nil {
		t.Fatal("process started after the latch")
	}
}

func TestTrackAfterLatchKills(t *testing.T) {
	g := newGate(t)
	cmd := exec.Command("sleep", "300")
	cmd.SysProcAttr = nil
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	go func() { _ = cmd.Wait(); close(exited) }()
	g.Latch(context.Background(), hold.InterruptFromProto(interrupt()))
	if _, err := g.Track(cmd.Process.Pid, "acp agent"); !errors.Is(err, hold.ErrLatched) {
		t.Fatalf("Track = %v", err)
	}
	select {
	case <-exited:
	case <-time.After(3 * time.Second):
		t.Fatal("late process not killed")
	}
}

func TestOnCancelAfterLatchRunsAtOnce(t *testing.T) {
	g := newGate(t)
	g.Latch(context.Background(), hold.InterruptFromProto(interrupt()))
	ran := make(chan struct{})
	if _, err := g.OnCancel("turn", func(context.Context) error { close(ran); return nil }); !errors.Is(err, hold.ErrLatched) {
		t.Fatalf("OnCancel = %v", err)
	}
	select {
	case <-ran:
	case <-time.After(time.Second):
		t.Fatal("late canceller not run")
	}
}

func TestRemovedCancellerNotRun(t *testing.T) {
	g := newGate(t)
	remove, _ := g.OnCancel("turn", func(context.Context) error { t.Error("removed canceller ran"); return nil })
	remove()
	g.Latch(context.Background(), hold.InterruptFromProto(interrupt()))
}

func TestHandlerOwnAttemptOnly(t *testing.T) {
	g := newGate(t)
	var reports atomic.Int32
	h := g.Handler(own, func(*hold.Interrupt, hold.Report) { reports.Add(1) })
	other := &adjutantv1.RunnerInterrupt{HoldId: "hld_2", Generation: 1, Attempt: holdclient.WorkerAttempt("spa_old", "vm_1")}
	h(context.Background(), holdclient.Event{Kind: holdclient.KindHold, Hold: &flowv1.Hold{}, Interrupt: other})
	if g.Closed() {
		t.Fatal("latched on another attempt's hold")
	}
	h(context.Background(), holdclient.Event{Kind: holdclient.KindRelease, Release: &adjutantv1.RunnerRelease{}})
	if g.Closed() {
		t.Fatal("latched on a release")
	}
	h(context.Background(), holdclient.Event{Kind: holdclient.KindHold, Interrupt: interrupt()})
	h(context.Background(), holdclient.Event{Kind: holdclient.KindHold, Interrupt: interrupt()})
	if !g.Closed() || reports.Load() != 1 {
		t.Fatalf("closed=%v reports=%d, want latched once", g.Closed(), reports.Load())
	}
}

func TestNilGateAdmits(t *testing.T) {
	var g *hold.Gate
	if g.Admit("inbox") != nil || g.Closed() {
		t.Fatal("nil gate refused")
	}
}
