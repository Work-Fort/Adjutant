// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	recentMarker = "Background from before you were started"
	recentLine   = "#dev#7 kaz (user) 2026-12-01T10:00:00Z: @tester OLD-REQUEST"
	recentOwn    = "#dev#8 tester (agent) 2026-12-01T10:05:00Z: OWN-ANSWER"
)

// listsRecent gives the fake sharkfin a channel with two messages for the list
// and one for nobody. @tester is a role handle that the agent holds.
func (h *daemonHarness) listsRecent() {
	h.t.Helper()
	h.t.Setenv("ADJUTANT_DRAIN_SOCKET", filepath.Join(shortDir(h.t), "drain.sock")) // long test names
	for name, content := range map[string]string{
		"watch-list.json":  `[{"channel":"dev","notify_level":"all"}]`,
		"handle-list.json": `[{"slug":"tester","holder":"tester"}]`,
		"dev.json": `[{"id":70,"seq":7,"channel":"dev","channel_type":"channel","from":"kaz","from_type":"user","body":"@tester OLD-REQUEST","sent_at":"2026-12-01T10:00:00Z"},
			{"id":80,"seq":8,"channel":"dev","channel_type":"channel","from":"tester","from_type":"agent","body":"OWN-ANSWER","sent_at":"2026-12-01T10:05:00Z"},
			{"id":90,"seq":9,"channel":"dev","channel_type":"channel","from":"kaz","from_type":"user","body":"SMALLTALK","sent_at":"2026-12-01T10:06:00Z"}]`,
	} {
		if err := os.WriteFile(filepath.Join(h.recent, name), []byte(content), 0o600); err != nil {
			h.t.Fatal(err)
		}
	}
}

func (h *daemonHarness) recentCalls() string {
	data, _ := os.ReadFile(filepath.Join(h.recent, "calls"))
	return string(data)
}

func (h *daemonHarness) requireNoRecentCalls() {
	h.t.Helper()
	if calls := h.recentCalls(); calls != "" {
		h.t.Errorf("history was read: %s", calls)
	}
}

func TestACPColdStartIncludesRecentMessagesReplay(t *testing.T) {
	t.Run("first message", func(t *testing.T) {
		h, _, logs := handoffDaemon(t, nil)
		h.listsRecent()
		h.start()
		h.waitFor("history call", func() bool { return h.recentCalls() != "" })
		time.Sleep(300 * time.Millisecond)
		if n := len(h.prompts()); n != 0 {
			t.Fatalf("the list started %d turns", n)
		}
		h.work()
		h.work()
		h.requireSent(0, recentMarker, recentLine+"\n"+recentOwn+"\n", "some-work")
		h.requireNotSent(0, "SMALLTALK", resumeMarker)
		if p := h.sent(0); strings.Index(p, recentMarker) > strings.Index(p, "some-work") {
			t.Error("the list comes after the new message")
		}
		h.requireNotSent(1, recentMarker)
		h.sigterm(5 * time.Second)
		if strings.Contains(logs.String(), "OLD-REQUEST") {
			t.Error("a message was logged")
		}
	})
	t.Run("handoff note and saved message", func(t *testing.T) {
		h, hive, _ := handoffDaemon(t, nil)
		hive.put(noteContent)
		h.listsRecent()
		// Saved by the previous run, and delivered after the resume turn.
		if err := os.MkdirAll(h.state, 0o700); err != nil {
			t.Fatal(err)
		}
		saved := `{"bursts":["[#dev#7] kaz (user): @tester OLD-REQUEST"]}`
		if err := os.WriteFile(filepath.Join(h.state, "pending-messages.json"), []byte(saved), 0o600); err != nil {
			t.Fatal(err)
		}
		h.start()
		h.requireSent(0, resumeMarker, noteContent, recentMarker, recentOwn)
		h.requireNotSent(0, "OLD-REQUEST")
		h.requireSent(1, "[#dev#7] kaz (user): @tester OLD-REQUEST")
		h.requireNotSent(1, recentMarker)
		h.sigterm(5 * time.Second)
	})
	t.Run("session cannot be loaded", func(t *testing.T) {
		for _, c := range []struct{ file, body string }{
			{"no-load", ""},
			{"load-error", `{"code":-32002,"message":"Resource not found"}`},
			{"load-exit", ""},
		} {
			t.Run(c.file, func(t *testing.T) {
				h, _, _ := handoffDaemon(t, nil)
				h.resumable(fakeDaemonACP)
				h.start()
				h.work()
				h.requireSaved("sess-1")
				h.sigterm(5 * time.Second)
				if err := os.WriteFile(filepath.Join(h.root, c.file), []byte(c.body), 0o600); err != nil {
					t.Fatal(err)
				}
				// Older than the message delivered above, whose ID is 1.
				h.listsRecent()
				if err := os.WriteFile(filepath.Join(h.state, "sharkfin-watch.state"), []byte("100\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				h.start()
				h.work()
				h.requireSessions(2, len(h.lines("loads")))
				h.requireSent(1, recentMarker, recentLine, recentOwn, "some-work")
				h.sigterm(5 * time.Second)
			})
		}
	})
	t.Run("Hive profile", func(t *testing.T) { // the session starts before the watch loop
		d := newProfileDaemon(t, claudeProfile("opus-y", "claude", 4), map[string]string{"ADJUTANT_ACP_MODE": "claude"})
		d.resumable(fakeProfileACP)
		d.listsRecent()
		d.start()
		d.waitReady(4)
		d.turn("first")
		d.requireSent(0, recentMarker, recentLine, recentOwn, "first")
		d.sigterm(5 * time.Second)
	})
	t.Run("failed first turn", func(t *testing.T) { // it takes its session with it
		h := newDaemon(t, nil)
		h.listsRecent()
		fail := json.RawMessage(`{"code":1,"message":"failed"}`)
		h.writeFake("fail", fail)
		h.start()
		h.work()
		h.failTurns(false)
		h.work()
		h.work()
		h.requireSent(0, recentMarker)
		h.requireSent(1, recentMarker)
		h.requireNotSent(2, recentMarker)
		// Later sessions of the same run are not restarts.
		h.writeFake("fail", fail)
		h.work()
		h.failTurns(false)
		h.work()
		h.requireSent(4, "\n\n---", "some-work")
		h.requireNotSent(4, recentMarker)
		h.sigterm(5 * time.Second)
	})
	t.Run("switched off", func(t *testing.T) {
		for _, name := range []string{"ADJUTANT_RECENT_MESSAGES_MAX", "ADJUTANT_RECENT_MESSAGES_MAX_BYTES"} {
			h := newDaemon(t, map[string]string{name: "0"})
			h.listsRecent()
			h.start()
			h.work()
			h.requireNotSent(0, recentMarker)
			h.sigterm(5 * time.Second)
			h.requireNoRecentCalls()
			t.Setenv(name, "")
		}
	})
	t.Run("history fails", func(t *testing.T) {
		h := newDaemon(t, nil)
		h.listsRecent()
		if err := os.Remove(filepath.Join(h.recent, "dev.json")); err != nil {
			t.Fatal(err)
		}
		h.start()
		h.work()
		h.requireSent(0, "some-work")
		h.requireNotSent(0, recentMarker)
		h.sigterm(5 * time.Second)
	})
}

func TestACPResumedSessionSkipsRecentMessagesReplay(t *testing.T) {
	requireSkipped := func(t *testing.T, h *daemonHarness) {
		t.Helper()
		h.requireSessions(1, 1)
		h.requireSent(1, "some-work")
		h.requireNotSent(1, recentMarker, "OLD-REQUEST", "OWN-ANSWER")
		h.sigterm(5 * time.Second)
		h.requireNoRecentCalls()
	}
	t.Run("env config", func(t *testing.T) {
		h, _, _ := handoffDaemon(t, nil)
		h.resumable(fakeDaemonACP)
		h.start()
		h.work()
		h.requireSaved("sess-1")
		h.sigterm(5 * time.Second)
		h.listsRecent()
		h.start()
		h.work()
		requireSkipped(t, h)
	})
	t.Run("Hive profile", func(t *testing.T) {
		d := newProfileDaemon(t, claudeProfile("opus-y", "claude", 4), map[string]string{"ADJUTANT_ACP_MODE": "claude"})
		d.resumable(fakeProfileACP)
		d.start()
		d.waitReady(4)
		d.turn("first")
		d.requireSaved("sess-1")
		d.sigterm(5 * time.Second)
		d.listsRecent()
		d.start()
		d.waitReady(4)
		d.turn("some-work")
		requireSkipped(t, d.daemonHarness)
	})
}

func TestACPWorkerSkipsRecentMessagesReplay(t *testing.T) {
	h, _, _ := handoffDaemon(t, nil)
	h.listsRecent()
	h.runWorkerTurn()
	h.requireNotSent(0, recentMarker, "OLD-REQUEST", "OWN-ANSWER")
	h.requireNoRecentCalls()
}
