// SPDX-License-Identifier: Apache-2.0

package cron

import (
	"fmt"
	"strings"
	"time"
)

const (
	noticeHeader = "[Scheduled reminder from the runner. You set it yourself with `adjutant cron`; it is not a message from a user.]"

	// lateAfter is the delay from which a notice says that it is late.
	lateAfter = 2 * time.Minute
	// Prompts are cut to this length in listings.
	listPromptBytes = 120
)

// noticePrefix is how every notice of a schedule, and no other notice, starts.
func noticePrefix(id string) string { return noticeHeader + "\nSchedule: " + id + "\n" }

// notice wakes the agent for the firing due at the given time.
func (s *Schedule) notice(due, now time.Time) string {
	var b strings.Builder
	b.WriteString(noticePrefix(s.ID))
	if s.Name != "" {
		fmt.Fprintf(&b, "Name: %s\n", s.Name)
	}
	switch {
	case s.Once():
		fmt.Fprintf(&b, "Once: this reminder does not repeat and is removed now\nTime: %s\n", stamp(due))
		if now.Sub(due) >= lateAfter {
			b.WriteString("Late: the runner was not running then.\n")
		}
	default:
		fmt.Fprintf(&b, "Repeats: %s, until you run `adjutant cron rm %s`\nTime: %s\n", s.timing(), s.ID, stamp(due))
		if now.Sub(due) >= lateAfter {
			fmt.Fprintf(&b, "Late: the runner was not running then. This one reminder stands for every firing missed until %s.\n", stamp(now))
		}
	}
	// The prefix keeps the prompt from looking like a message from a channel.
	prompt := strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace(s.Prompt)
	b.WriteString("Your saved prompt:\n| " + strings.ReplaceAll(prompt, "\n", "\n| ") + "\n")
	return b.String()
}

func (s *Schedule) label() string {
	if s.Name == "" {
		return s.ID
	}
	return s.ID + " (" + s.Name + ")"
}

func (s *Schedule) timing() string {
	if s.Once() {
		return "once"
	}
	if s.Expr != "" {
		return s.Expr + " (UTC)"
	}
	return "every " + shortDuration(s.Every)
}

// shortDuration formats 1h0m0s as 1h.
func shortDuration(d time.Duration) string {
	s := d.String()
	if strings.HasSuffix(s, "m0s") {
		s = strings.TrimSuffix(s, "0s")
	}
	if strings.HasSuffix(s, "h0m") {
		s = strings.TrimSuffix(s, "0m")
	}
	return s
}

func stamp(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	return t.UTC().Format(time.RFC3339)
}

func oneLine(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > listPromptBytes {
		s = strings.ToValidUTF8(s[:listPromptBytes], "") + "..."
	}
	return s
}
