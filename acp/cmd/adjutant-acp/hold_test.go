// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	adjutantv1 "github.com/Work-Fort/Proto/gen/go/workfort/adjutant/v1"

	"github.com/Work-Fort/Adjutant/acp/internal/acpclient"
	"github.com/Work-Fort/Adjutant/acp/internal/hold"
	"github.com/Work-Fort/Adjutant/acp/internal/holdclient"
	"github.com/Work-Fort/Adjutant/acp/internal/watch"
)

// blockedAgent answers initialize and session/new; on a prompt it starts a
// long tool with descendants (one in a session of its own) and a background
// job, then never answers again, not even session/cancel.
const blockedAgent = `#!/usr/bin/env bash
while IFS= read -r line; do
  id=$(printf '%s' "$line" | sed -n 's/.*"id":\([0-9]*\).*/\1/p')
  case "$line" in
    *'"method":"initialize"'*) printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1}}\n' "$id" ;;
    *'"method":"session/new"'*) printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"sess_1"}}\n' "$id" ;;
    *'"method":"session/prompt"'*)
      sh -c 'echo $$ >>"$PIDFILE"; sleep 300 & echo $! >>"$PIDFILE"; setsid sleep 300 & echo $! >>"$PIDFILE"; wait' &
      (nohup sleep 300 >/dev/null 2>&1 & echo $! >>"$PIDFILE")
      ;;
    *'"method":"session/cancel"'*) echo cancel >>"$PIDFILE.cancel" ;;
  esac
done
`

func withGate(t *testing.T) *hold.Gate {
	t.Helper()
	old := holdGate
	holdGate = hold.New(hold.Options{Deadline: time.Second, Logf: t.Logf})
	t.Cleanup(func() { holdGate = old })
	return holdGate
}

var ownAttempt = holdclient.WorkerAttempt("spa_1", "vm_1")

func holdEvent() holdclient.Event {
	return holdclient.Event{Kind: holdclient.KindHold, Interrupt: &adjutantv1.RunnerInterrupt{HoldId: "hld_1", Generation: 1, Attempt: ownAttempt}}
}

func procAlive(pid int) bool {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return false
	}
	s := string(b)
	f := strings.Fields(s[strings.LastIndexByte(s, ')')+1:])
	return f[0] != "Z"
}

func readPIDs(t *testing.T, path string, want int) []int {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		b, _ := os.ReadFile(path)
		var out []int
		for _, f := range strings.Fields(string(b)) {
			if n, err := strconv.Atoi(f); err == nil {
				out = append(out, n)
			}
		}
		if len(out) >= want {
			return out
		}
		if time.Now().After(deadline) {
			t.Fatalf("agent wrote %d pid(s), want %d", len(out), want)
		}
	}
}

func TestHoldCancelsBlockedACPTurnAndTools(t *testing.T) {
	g := withGate(t)
	dir := t.TempDir()
	bin := filepath.Join(dir, "agent.sh")
	if err := os.WriteFile(bin, []byte(blockedAgent), 0o755); err != nil {
		t.Fatal(err)
	}
	pidFile := filepath.Join(dir, "pids")
	c, err := acpclient.Start(bin, nil, dir, []string{"PIDFILE=" + pidFile})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	setSession, err := holdSession(c)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := c.Initialize(ctx, nil); err != nil {
		t.Fatal(err)
	}
	sid, err := c.NewSession(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	setSession(sid)

	turnDone := make(chan error, 1)
	go func() {
		turnDone <- holdTurn(ctx, "turn", func(ctx context.Context) error {
			return c.PromptWithIdle(ctx, sid, "work", time.Hour)
		})
	}()
	pids := readPIDs(t, pidFile, 4)

	handle := g.Handler(ownAttempt, nil)
	start := time.Now()
	handle(ctx, holdEvent())
	select {
	case <-turnDone:
	case <-time.After(5 * time.Second):
		t.Fatal("blocked turn not cancelled")
	}
	if took := time.Since(start); took > 4*time.Second {
		t.Errorf("cancel took %s", took)
	}
	select {
	case <-c.Exited():
	case <-time.After(3 * time.Second):
		t.Fatal("agent not closed")
	}
	if b, _ := os.ReadFile(pidFile + ".cancel"); !strings.Contains(string(b), "cancel") {
		t.Error("session/cancel not sent before close")
	}
	for _, pid := range pids {
		if procAlive(pid) {
			t.Errorf("tool pid %d survived the hold", pid)
		}
	}

	// Latched: a new turn never reaches the model; it waits for ctx.
	short, stop := context.WithTimeout(ctx, 100*time.Millisecond)
	defer stop()
	ran := false
	err = holdTurn(short, "turn", func(context.Context) error { ran = true; return nil })
	if ran || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("latched turn ran=%v err=%v", ran, err)
	}
}

func TestHoldRefusesACPStartsInboxCronAndHandIn(t *testing.T) {
	g := withGate(t)
	g.Handler(ownAttempt, nil)(context.Background(), holdEvent())

	short, stop := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer stop()
	if err := holdWait(short, "worker session start"); err == nil {
		t.Fatal("session start admitted while latched")
	}
	for _, what := range []string{"inbox", "cron", "retry", "profile reload", "warmup", "requeue"} {
		if !errors.Is(holdGate.Admit(what), hold.ErrLatched) {
			t.Errorf("%s admitted while latched", what)
		}
	}
	// Hand-in, with and without a Sharkfin follower.
	gate := watch.NewLatchedHandInGate(nil, holdGate.Refusal, nil, nil)
	if !gate.HoldQueued() || !strings.Contains(gate.Hold(), "Flow hold") {
		t.Fatal("hand-in not refused while latched")
	}
}

func TestHoldIgnoresOtherAttempt(t *testing.T) {
	g := withGate(t)
	ev := holdEvent()
	ev.Interrupt.Attempt = holdclient.WorkerAttempt("spa_old", "vm_1")
	g.Handler(ownAttempt, nil)(context.Background(), ev)
	if holdGate.Admit("inbox") != nil {
		t.Fatal("another attempt's hold latched this runner")
	}
}
