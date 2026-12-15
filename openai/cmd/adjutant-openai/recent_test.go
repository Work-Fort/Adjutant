// SPDX-License-Identifier: Apache-2.0

package main

import (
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
// and one for nobody.
func (h *daemonHarness) listsRecent() {
	h.t.Helper()
	for name, content := range map[string]string{
		"watch-list.json": `[{"channel":"dev","notify_level":"all"}]`,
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

func TestRecentMessagesWithoutNote(t *testing.T) {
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
	if strings.Contains(h.systems[0], recentMarker) {
		t.Error("the list is in the system prompt")
	}
	h.requireNotSent(1, recentMarker)
	h.sigterm(5 * time.Second)
	if strings.Contains(logs.String(), "OLD-REQUEST") {
		t.Error("a message was logged")
	}
}

func TestRecentMessagesWithNote(t *testing.T) {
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
}

func TestRecentMessagesAreNotRepeatedAfterFailedTurn(t *testing.T) {
	h := newDaemon(t, nil)
	h.listsRecent()
	h.failTurns(true)
	h.start()
	h.work()
	h.failTurns(false)
	h.work()
	h.requireSent(0, recentMarker)
	h.requireNotSent(1, recentMarker) // still in the conversation
	h.sigterm(5 * time.Second)
}

func TestNoRecentMessages(t *testing.T) {
	t.Run("switched off", func(t *testing.T) {
		h := newDaemon(t, map[string]string{"ADJUTANT_RECENT_MESSAGES_MAX": "0"})
		h.listsRecent()
		h.start()
		h.work()
		h.requireNotSent(0, recentMarker)
		h.sigterm(5 * time.Second)
		if h.recentCalls() != "" {
			t.Error("history was read")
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
		h.requireNotSent(0, recentMarker)
		h.sigterm(5 * time.Second)
	})
	t.Run("flow worker", func(t *testing.T) {
		h := newDaemon(t, nil)
		h.listsRecent()
		h.runWorkerTurn()
		h.requireNotSent(0, recentMarker)
		if h.recentCalls() != "" {
			t.Error("history was read")
		}
	})
	t.Run("one-shot prompt", func(t *testing.T) {
		h := newDaemon(t, nil)
		h.listsRecent()
		if code := run([]string{"--prompt-file", "-"}, strings.NewReader("hi"), &strings.Builder{}); code != 0 {
			t.Fatalf("exit code %d", code)
		}
		h.requireNotSent(0, recentMarker)
		if h.recentCalls() != "" {
			t.Error("history was read")
		}
	})
}
