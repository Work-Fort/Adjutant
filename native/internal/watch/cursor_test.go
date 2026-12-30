// SPDX-License-Identifier: Apache-2.0

package watch

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestParseWatchState(t *testing.T) {
	for data, want := range map[string]watchCursor{
		"12345\n":                         {12345, 0},
		"12345\nlast_reaction_id=9\n":     {12345, 9},
		"12345\r\nlast_reaction_id=9\r\n": {12345, 9},
		"0\nlast_reaction_id=0":           {0, 0},
	} {
		msgID, reactionID, ok := parseWatchState(data)
		if got := (watchCursor{msgID, reactionID}); !ok || got != want {
			t.Errorf("parseWatchState(%q) = %v, %v; want %v, true", data, got, ok, want)
		}
	}
	for _, data := range []string{
		"", "x", "-1", "1\nother=9", "1\nlast_reaction_id=", "1\nlast_reaction_id=+9",
		"1\nlast_reaction_id=-9", "1\nlast_reaction_id=9\nextra", "last_reaction_id=9",
	} {
		if _, _, ok := parseWatchState(data); ok {
			t.Errorf("parseWatchState(%q) is ok", data)
		}
	}
}

func TestFormatNewSkipsDuplicates(t *testing.T) {
	seen := watchCursor{msgID: 5, reactionID: 8}
	legacy := "[#c#1] bob (user): legacy"
	out := strings.Join([]string{
		msgFrame(5), msgFrame(6), msgFrame(6), reactionFrame, reactionFrame, legacy, legacy,
	}, "\n")
	d := formatNew(out, &seen)
	want := strings.Join([]string{formatBurst(msgFrame(6)), formatBurst(reactionFrame), legacy, legacy}, "\n")
	if d.text != want || d.messages != 1 || d.reactions != 1 || d.duplicates != 3 {
		t.Fatalf("got %+v, want text %q", d, want)
	}
	if seen != (watchCursor{6, 9}) {
		t.Fatalf("seen %+v", seen)
	}
}

func msgFrame(id int) string {
	return strings.TrimSpace(msgLine(id, id, "chat", "channel", "bob", fmt.Sprintf("text-%d", id)))
}

// watchStep is what one call of the sharkfin stub does.
type watchStep struct {
	print string
	save  string // new state file, "" = saving fails
}

// watchRun is what StartWatchLoop did with a list of steps.
type watchRun struct {
	calls  []string    // arguments of each sharkfin call
	starts []time.Time // of each call but the first: the end of the one before
	bursts []string
	health []string // "stalled@<call>: <detail>" and "recovered@<call>"
	logs   []string
}

// runWatchLoop runs the loop with a sharkfin stub that takes one step per call
// and then waits. It returns once the stub waits.
func runWatchLoop(t *testing.T, state string, steps ...watchStep) watchRun {
	t.Helper()
	defer func(d time.Duration) { watchRetryDelay = d }(watchRetryDelay)
	watchRetryDelay = 20 * time.Millisecond

	dir := t.TempDir()
	stateDir := filepath.Join(dir, "state")
	stateFile := filepath.Join(stateDir, watchStateFile)
	write := func(path, data string, mode os.FileMode) {
		if err := os.WriteFile(path, []byte(data), mode); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if state != "" {
		write(stateFile, state, 0o600)
	}
	for i, s := range steps {
		write(filepath.Join(dir, fmt.Sprintf("print-%d", i+1)), s.print+"\n", 0o600)
		if s.save != "" {
			write(filepath.Join(dir, fmt.Sprintf("save-%d", i+1)), s.save, 0o600)
		}
	}
	stub := filepath.Join(dir, "sharkfin")
	write(stub, `#!/usr/bin/env bash
trap 'exit 0' TERM
cd '`+dir+`'
echo "$*" >> calls
n=$(wc -l < calls)
if [ ! -e "print-$n" ]; then
  touch waiting
  while :; do sleep 0.02; done
fi
if [ -e "save-$n" ]; then cat "save-$n" > '`+stateFile+`'; fi
cat "print-$n"
`, 0o755)

	var (
		mu   sync.Mutex
		run  watchRun
		call = 1
	)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	record := func(list *[]string, s string) {
		mu.Lock()
		defer mu.Unlock()
		*list = append(*list, s)
	}
	go func() {
		defer close(done)
		StartWatchLoop(ctx, stub, time.Second, stateDir, NewBurstInbox(),
			func(b string) { record(&run.bursts, b) },
			func() {
				mu.Lock()
				defer mu.Unlock()
				run.starts = append(run.starts, time.Now())
				call = len(run.starts)
			},
			WatchHealth{
				Stalled:   func(d string) { record(&run.health, fmt.Sprintf("stalled@%d: %s", call, d)) },
				Recovered: func() { record(&run.health, fmt.Sprintf("recovered@%d", call)) },
			},
			func(format string, args ...any) { record(&run.logs, fmt.Sprintf(format, args...)) })
	}()
	deadline := time.Now().Add(20 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(dir, "waiting")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			cancel()
			<-done
			t.Fatalf("the loop did not take all steps: %+v", run)
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	<-done
	data, err := os.ReadFile(filepath.Join(dir, "calls"))
	if err != nil {
		t.Fatal(err)
	}
	run.calls = strings.Split(strings.TrimSpace(string(data)), "\n")
	for i, c := range run.calls {
		if !strings.Contains(c, "--state-file "+stateFile) {
			t.Errorf("call %d lacks the state file: %s", i+1, c)
		}
	}
	return run
}

// requireSince checks the --since value of each call, "" = not passed.
func (r watchRun) requireSince(t *testing.T, want ...string) {
	t.Helper()
	var got []string
	for _, c := range r.calls {
		_, rest, _ := strings.Cut(c, "--since ")
		since, _, _ := strings.Cut(rest, " ")
		got = append(got, since)
	}
	if !slices.Equal(got, want) {
		t.Errorf("--since of the calls: %q, want %q", got, want)
	}
}

func (r watchRun) requireBursts(t *testing.T, frames ...string) {
	t.Helper()
	var want []string
	for _, f := range frames {
		want = append(want, formatBurst(f))
	}
	if !slices.Equal(r.bursts, want) {
		t.Errorf("bursts %q, want %q", r.bursts, want)
	}
}

// requireHealth checks the start of each health event.
func (r watchRun) requireHealth(t *testing.T, want ...string) {
	t.Helper()
	if !slices.EqualFunc(r.health, want, strings.HasPrefix) {
		t.Errorf("health %q, want %q", r.health, want)
	}
}

func TestWatchLoopStuckStateFileDeliversMessagesOnce(t *testing.T) {
	run := runWatchLoop(t, "100\n",
		watchStep{print: msgFrame(101)},
		watchStep{print: msgFrame(101)},
		watchStep{print: msgFrame(101)},
		watchStep{print: msgFrame(102), save: "102\n"},
	)
	run.requireBursts(t, msgFrame(101), msgFrame(102))
	run.requireSince(t, "", "101", "101", "101", "")
	run.requireHealth(t, "stalled@1: sharkfin watch cannot save ", "recovered@4")
	if len(run.logs) != 2 {
		t.Errorf("want one log line for stuck and one for recovered, got %q", run.logs)
	}
	for _, want := range []string{watchStateFile, "at message 100,", "up to message 101,", "disk space and quota"} {
		if len(run.health) > 0 && !strings.Contains(run.health[0], want) {
			t.Errorf("detail %q lacks %q", run.health[0], want)
		}
	}
}

func TestWatchLoopMissingStateFile(t *testing.T) {
	run := runWatchLoop(t, "",
		watchStep{print: msgFrame(5)},
		watchStep{print: msgFrame(6), save: "6\n"},
	)
	run.requireBursts(t, msgFrame(5), msgFrame(6))
	run.requireSince(t, "", "5", "")
	run.requireHealth(t, "stalled@1", "recovered@2")
}

func TestWatchLoopStuckReactionBacksOff(t *testing.T) {
	const saved = "100\nlast_reaction_id=8\n"
	run := runWatchLoop(t, saved,
		watchStep{print: reactionFrame}, // reaction 9
		watchStep{print: reactionFrame},
		watchStep{print: reactionFrame},
		watchStep{print: reactionFrame},
		// The disk recovers. sharkfin still has the old reaction ID.
		watchStep{print: msgFrame(101), save: "101\nlast_reaction_id=8\n"},
		watchStep{print: reactionFrame, save: "101\nlast_reaction_id=9\n"},
	)
	run.requireBursts(t, reactionFrame, msgFrame(101))
	run.requireSince(t, "", "", "", "", "", "", "")
	run.requireHealth(t, "stalled@1", "recovered@5")
	// 20 + 40 + 80 ms after the duplicates of calls 2 to 4.
	if d := run.starts[4].Sub(run.starts[1]); d < 140*time.Millisecond {
		t.Errorf("no growing pause between duplicates: %s", d)
	}
}

func TestWatchLoopSavedStateIsHealthy(t *testing.T) {
	run := runWatchLoop(t, "100\nlast_reaction_id=8\n",
		watchStep{print: msgFrame(101), save: "101\nlast_reaction_id=8\n"},
		watchStep{print: reactionFrame, save: "101\nlast_reaction_id=9\n"},
		watchStep{print: msgFrame(102), save: "102\nlast_reaction_id=9\n"},
	)
	run.requireBursts(t, msgFrame(101), reactionFrame, msgFrame(102))
	run.requireSince(t, "", "", "", "")
	run.requireHealth(t)
	if len(run.logs) != 0 {
		t.Errorf("logs %q", run.logs)
	}
}

// A reaction that is not saved keeps the file stuck, even if a message in the
// same burst was.
func TestCursorGuardUnsavedReactionNextToSavedMessage(t *testing.T) {
	dir := t.TempDir()
	save := func(state string) {
		if err := os.WriteFile(filepath.Join(dir, watchStateFile), []byte(state), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	save("100\nlast_reaction_id=8\n")
	g := newCursorGuard(dir, newStallTracker(WatchHealth{}), nil)
	g.seen.reactionID = 9
	g.check(delivery{reactions: 1})
	g.seen = watchCursor{101, 10}
	save("101\nlast_reaction_id=8\n")
	for _, d := range []delivery{{messages: 1, reactions: 1}, {duplicates: 1}} {
		if g.check(d) || !g.stuck {
			t.Fatalf("recovered after %+v without a saved reaction", d)
		}
	}
	g.seen.msgID = 102
	save("102\nlast_reaction_id=8\n")
	if !g.check(delivery{messages: 1}) || g.stuck {
		t.Fatal("not recovered after the message ID moved on")
	}
}

// The state file and failing watches are separate causes: Recovered needs both
// to be gone.
func TestStallTrackerStuckStateAndFailingWatch(t *testing.T) {
	var got []string
	s := newStallTracker(WatchHealth{
		StallAfter: time.Nanosecond,
		Stalled:    func(d string) { got = append(got, d) },
		Recovered:  func() { got = append(got, "recovered") },
	})
	expect := func(want ...string) {
		t.Helper()
		if !slices.EqualFunc(got, want, strings.HasPrefix) {
			t.Fatalf("got %q, want %q", got, want)
		}
		got = nil
	}
	fail := func() {
		s.failed(errors.New("refused"))
		got = nil
		time.Sleep(time.Millisecond)
		s.failed(errors.New("refused"))
	}
	s.stateStuck("disk full")
	expect("disk full")
	s.ok()
	expect()
	fail()
	expect("sharkfin watch failing")
	s.ok()
	expect("disk full")
	s.stateSaved()
	expect("recovered")

	s.stateStuck("disk full")
	fail()
	expect("sharkfin watch failing")
	s.stateSaved()
	expect()
	s.ok()
	expect("recovered")
}
