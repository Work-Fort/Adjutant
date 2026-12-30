// SPDX-License-Identifier: Apache-2.0

package watch

import (
	"fmt"
	"log"
	"strings"
	"testing"
)

const reactionFrame = `{"type":"reaction","reaction_id":9,"target_id":501,"target_seq":42,"emoji":"👍","from":"kaz","from_type":"user","channel":"human-needed"}`

func TestBurstRendersReaction(t *testing.T) {
	if got := formatBurst(reactionFrame); got != "[#human-needed#42] kaz (user) reacted 👍 to your message" {
		t.Fatal(got)
	}
}

func TestBurstReactionWithoutSeqUsesTargetID(t *testing.T) {
	frame := strings.Replace(reactionFrame, `"target_seq":42,`, "", 1)
	if got := formatBurst(frame); got != "[id=501] #human-needed kaz (user) reacted 👍 to your message" {
		t.Fatal(got)
	}
}

func TestBurstReactionIsNotUrgent(t *testing.T) {
	if IsUrgentHumanMention(formatBurst(reactionFrame), "dev", "") {
		t.Fatal("a reaction is not a human mention")
	}
}

func TestBurstSkipsReactionCursorQuietly(t *testing.T) {
	var logs strings.Builder
	prev := log.Writer()
	log.SetOutput(&logs)
	defer log.SetOutput(prev)
	const cursor = `{"type":"reaction_cursor","reaction_id":9}`
	msg := strings.TrimSpace(msgLine(7, 3, "chat", "channel", "bob", "@dev hi"))
	if got := formatBurst(cursor + "\n" + msg); got != "[#chat#3] bob (user): @dev hi" {
		t.Fatal(got)
	}
	if logs.Len() != 0 {
		t.Fatal(logs.String())
	}
}

// Ordinary messages render as before the reaction frames were handled.
func TestBurstMessagesUnchangedNextToReactions(t *testing.T) {
	msg := strings.TrimSpace(msgLine(7, 3, "chat", "channel", "bob", "@dev hi"))
	legacy := `{"id":31,"channel":"design","from":"bob","body":"old message","sent_at":"2026-12-17T10:00:00Z"}`
	got := formatBurst(msg + "\n" + reactionFrame + "\n" + legacy)
	want := "[#chat#3] bob (user): @dev hi\n[#human-needed#42] kaz (user) reacted 👍 to your message\n[id=31] #design bob (user): old message"
	if got != want {
		t.Fatal(got)
	}
}

func TestFollowerIgnoresReactionFrames(t *testing.T) {
	var logs []string
	f := &Follower{opts: FollowerOptions{Identity: "dev", Logf: func(format string, args ...any) {
		logs = append(logs, fmt.Sprintf(format, args...))
	}}}
	f.receive([]byte(msgLine(5, 1, "c", "channel", "x", "@dev hi")))
	// A reaction from a DM carries the DM's channel; it must still not queue.
	f.receive([]byte(strings.Replace(reactionFrame, `"channel":"human-needed"`, `"channel":"c","channel_type":"dm","body":"@dev"`, 1)))
	f.receive([]byte(`{"type":"reaction_cursor","reaction_id":9000}`))
	f.receive([]byte(`{"type":"reaction","reaction_id":9000,"target_id":9000,"id":"9000","channel":"c","channel_type":"dm","from":"kaz","body":"x"}`))
	if f.lastID != 5 {
		t.Fatalf("lastID moved to %d", f.lastID)
	}
	if f.unread != 0 {
		t.Fatalf("%d unreadable lines", f.unread)
	}
	for _, l := range logs {
		if strings.Contains(l, "cannot read") {
			t.Fatal(l)
		}
	}
	msgs, _ := f.Take()
	if len(msgs) != 1 || msgs[0].ID != 5 {
		t.Fatalf("got %+v", msgs)
	}
}

// Follower.lastID (the --since of a restarted watch) follows message IDs
// only: reaction IDs, larger or smaller, never move it, and a message after
// a reaction still moves it.
func TestFollowerLastIDOnlyFromMessages(t *testing.T) {
	f := &Follower{opts: FollowerOptions{Identity: "dev", Logf: func(string, ...any) {}}}
	// Sharkfin v0.180.2 --format json reaction frames have no top-level id.
	big := `{"type":"reaction","reaction_id":99999,"target_id":99999,"target_seq":4,"emoji":"👍","from":"kaz","from_type":"user","channel":"c"}`
	small := `{"type":"reaction","reaction_id":1,"target_id":1,"target_seq":1,"emoji":"🎉","from":"kaz","from_type":"user","channel":"c"}`
	for _, step := range []struct {
		line string
		want int64
	}{
		{msgLine(10, 1, "c", "channel", "x", "@dev one"), 10},
		{big, 10},
		{`{"type":"reaction_cursor","reaction_id":99999}`, 10},
		{small, 10},
		{msgLine(11, 2, "c", "channel", "x", "chatter"), 11},
		{big, 11},
		{msgLine(12, 3, "c", "channel", "x", "@dev two"), 12},
	} {
		f.receive([]byte(step.line))
		if f.lastID != step.want {
			t.Fatalf("after %s: lastID %d, want %d", step.line, f.lastID, step.want)
		}
	}
	if f.unread != 0 {
		t.Fatalf("%d unreadable lines", f.unread)
	}
	msgs, _ := f.Take()
	if len(msgs) != 2 || msgs[0].ID != 10 || msgs[1].ID != 12 {
		t.Fatalf("got %+v", msgs)
	}
}
