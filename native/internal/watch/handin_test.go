// SPDX-License-Identifier: Apache-2.0

package watch

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// queuedFollower is a follower of identity with msgs waiting, without a watch.
func queuedFollower(identity string, msgs ...Message) *Follower {
	return &Follower{opts: FollowerOptions{Identity: identity}, queue: msgs}
}

func testMessage(seq int64, body string) Message {
	return Message{ID: 100 + seq, Seq: seq, Channel: "adjutant", From: "adjutant-lead", FromType: "agent", Body: body}
}

func TestHandInGateHoldsWithMessages(t *testing.T) {
	var logs []string
	f := queuedFollower("worker-1", testMessage(7, "@worker-1 which branch?"), testMessage(8, "@worker-1 and the tests?"))
	g := NewHandInGate(f, func(format string, args ...any) { logs = append(logs, fmt.Sprintf(format, args...)) })

	text := g.Hold()
	for _, want := range []string{"held this hand-in", "#adjutant#7", "which branch?", "#adjutant#8", "and the tests?",
		"Answer each in its channel with sharkfin send, then run the hand-in command again."} {
		if !strings.Contains(text, want) {
			t.Errorf("refusal lacks %q:\n%s", want, text)
		}
	}
	if n := f.Pending(); n != 0 {
		t.Errorf("%d message(s) still queued, want none", n)
	}
	if len(logs) != 1 || logs[0] != "holding the hand-in: 2 Sharkfin message(s) to answer first (1/3)" {
		t.Errorf("logs %q", logs)
	}
	for _, l := range logs {
		if strings.Contains(l, "which branch") {
			t.Errorf("log has a message body: %q", l)
		}
	}
	// Answered: the hand-in goes ahead.
	if text := g.Hold(); text != "" {
		t.Errorf("held without messages: %q", text)
	}
}

func TestHandInGateNoMessagesNoHold(t *testing.T) {
	g := NewHandInGate(queuedFollower("worker-1"), nil)
	if text := g.Hold(); text != "" {
		t.Errorf("held without messages: %q", text)
	}
	if g.HoldQueued() {
		t.Error("HoldQueued held without messages")
	}
	if g.holds != 0 {
		t.Errorf("%d holds counted", g.holds)
	}
	var nilGate *HandInGate
	if NewHandInGate(nil, nil) != nil || nilGate.Hold() != "" || nilGate.HoldQueued() {
		t.Error("a gate without a follower holds")
	}
}

func TestHandInGateHoldsAtMostThreeTimes(t *testing.T) {
	var logs []string
	f := queuedFollower("worker-1")
	g := NewHandInGate(f, func(format string, args ...any) { logs = append(logs, fmt.Sprintf(format, args...)) })
	for i := 1; i <= MaxHandInHolds; i++ {
		f.queue = append(f.queue, testMessage(int64(i), "@worker-1 ping"))
		if text := g.Hold(); text == "" {
			t.Fatalf("hold %d: not held", i)
		}
	}
	f.queue = append(f.queue, testMessage(9, "@worker-1 one more"))
	if text := g.Hold(); text != "" {
		t.Fatalf("held a 4th time: %q", text)
	}
	if g.HoldQueued() {
		t.Fatal("HoldQueued held a 4th time")
	}
	if n := f.Pending(); n != 1 {
		t.Errorf("%d message(s) queued after the cap, want 1 for the turn after", n)
	}
	if last := logs[len(logs)-1]; !strings.Contains(last, "allowing the hand-in after 3 holds") {
		t.Errorf("last log %q", last)
	}
	if !strings.Contains(logs[2], "(3/3)") {
		t.Errorf("third hold logged %q", logs[2])
	}
}

func TestHandInGateHoldQueuedKeepsMessages(t *testing.T) {
	f := queuedFollower("worker-1", testMessage(3, "@worker-1 hi"))
	g := NewHandInGate(f, nil)
	if !g.HoldQueued() {
		t.Fatal("not held")
	}
	if n := f.Pending(); n != 1 {
		t.Errorf("%d message(s) queued, want 1", n)
	}
	if g.holds != 1 {
		t.Errorf("%d holds counted, want 1", g.holds)
	}
}

func TestHandInGateSocket(t *testing.T) {
	f := queuedFollower("worker-1", testMessage(5, "@worker-1 status?"))
	g := NewHandInGate(f, nil)
	path := filepath.Join(t.TempDir(), HandInSocketFile)
	stop, err := ServeHandInGate(context.Background(), path, g, OwnHandInPeer())
	if err != nil {
		t.Fatal(err)
	}
	defer stop()

	text, err := AskHandInGate(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(text, "#adjutant#5") || !strings.Contains(text, "status?") {
		t.Errorf("answer lacks the message:\n%s", text)
	}
	text, err = AskHandInGate(path)
	if err != nil || text != "" {
		t.Errorf("second answer %q, %v; want empty", text, err)
	}
	stop()
	if _, err := AskHandInGate(path); err == nil {
		t.Error("asked a stopped gate without an error")
	}
	if _, err := AskHandInGate(""); err == nil {
		t.Error("asked no socket without an error")
	}
}

func TestReportingHandInGateWithoutFollower(t *testing.T) {
	if NewReportingHandInGate(nil, nil, nil) != nil {
		t.Fatal("a gate without follower and report")
	}
	calls := 0
	g := NewReportingHandInGate(nil, nil, func() { calls++ })
	if g.Hold() != "" || g.HoldQueued() {
		t.Fatal("a gate without follower held the hand-in")
	}
	if calls != 2 {
		t.Errorf("report called %d times, want 2", calls)
	}
}

func TestHandInGateLatchedRefusesEveryHandIn(t *testing.T) {
	latched := ""
	refuse := func() string { return latched }
	for _, f := range []*Follower{nil, queuedFollower("worker-1")} {
		latched = ""
		reports := 0
		g := NewLatchedHandInGate(f, refuse, nil, func() { reports++ })
		if g == nil {
			t.Fatal("nil gate with a refusal")
		}
		if g.Hold() != "" || g.HoldQueued() {
			t.Fatal("held while open")
		}
		opened := reports
		latched = "a Flow hold closed admission"
		for range MaxHandInHolds + 2 {
			if text := g.Hold(); !strings.Contains(text, "a Flow hold closed admission") {
				t.Fatalf("Hold = %q, want the latch refusal", text)
			}
			if !g.HoldQueued() {
				t.Fatal("HoldQueued let the hand-in go while latched")
			}
		}
		if g.holds != 0 {
			t.Errorf("latch counted %d holds", g.holds)
		}
		if reports != opened {
			t.Errorf("the hand-in report went out %d times while latched", reports-opened)
		}
	}
}

func TestHandInSocketPeer(t *testing.T) {
	g := NewLatchedHandInGate(nil, func() string { return "held" }, nil, nil)
	for _, c := range []struct {
		name   string
		peer   HandInPeer
		mode   os.FileMode
		answer bool
	}{
		{"own user", OwnHandInPeer(), 0o600, true},
		{"tool user", ToolHandInPeer(os.Geteuid()), 0o660, true},
		{"another user", ToolHandInPeer(os.Geteuid() + 1), 0o660, false},
	} {
		path := filepath.Join(t.TempDir(), "s")
		stop, err := ServeHandInGate(context.Background(), path, g, c.peer)
		if err != nil {
			t.Fatal(err)
		}
		if info, err := os.Stat(path); err != nil || info.Mode().Perm() != c.mode {
			t.Errorf("%s: mode %v, %v", c.name, info.Mode(), err)
		}
		why, _ := AskHandInGate(path)
		if (why != "") != c.answer {
			t.Errorf("%s: answer %q", c.name, why)
		}
		stop()
	}
}
