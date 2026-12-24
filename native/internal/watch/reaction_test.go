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
