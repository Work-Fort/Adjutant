// SPDX-License-Identifier: Apache-2.0

package watch

import (
	"testing"
)

func TestIsUrgentHumanMention(t *testing.T) {
	tests := []struct {
		name      string
		burst     string
		agentName string
		handle    string
		want      bool
	}{
		{
			name:      "human direct agent mention",
			burst:     `[id=3166] #sharkfin kazw (user): @agent-sharkfin-claude Please respond.`,
			agentName: "agent-sharkfin-claude",
			handle:    "sharkfin",
			want:      true,
		},
		{
			name:      "human role handle mention",
			burst:     `[id=3167] #sharkfin kazw (user): @sharkfin status check`,
			agentName: "agent-sharkfin-claude",
			handle:    "sharkfin",
			want:      true,
		},
		{
			name:      "human in human-needed channel",
			burst:     `[id=3200] #human-needed kazw (user): urgent action required`,
			agentName: "agent-sharkfin-claude",
			handle:    "sharkfin",
			want:      true,
		},
		{
			name:      "agent mention does not preempt",
			burst:     `[id=3165] #sharkfin agent-workfort-antigravity (agent): @agent-sharkfin-claude update PR #3`,
			agentName: "agent-sharkfin-claude",
			handle:    "sharkfin",
			want:      false,
		},
		{
			name:      "bot mention does not preempt",
			burst:     `[id=3169] #sharkfin sharkfin-bot (bot): @sharkfin ping`,
			agentName: "agent-sharkfin-claude",
			handle:    "sharkfin",
			want:      false,
		},
		{
			name:      "prefix collision does not match",
			burst:     `[id=3170] #general kazw (user): @agent-sharkfin-claude-editor check this`,
			agentName: "agent-sharkfin-claude",
			handle:    "sharkfin",
			want:      false,
		},
		{
			name:      "human chatter without mention does not preempt",
			burst:     `[id=3171] #general kazw (user): looks good everyone`,
			agentName: "agent-sharkfin-claude",
			handle:    "sharkfin",
			want:      false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsUrgentHumanMention(tc.burst, tc.agentName, tc.handle); got != tc.want {
				t.Fatalf("IsUrgentHumanMention() = %v, want %v (burst=%q)", got, tc.want, tc.burst)
			}
		})
	}
}

func TestBurstInboxCoalesces(t *testing.T) {
	inbox := NewBurstInbox()
	if got := inbox.Drain(); got != "" {
		t.Fatalf("expected empty drain, got %q", got)
	}
	inbox.Push("  ")
	if got := inbox.Drain(); got != "" {
		t.Fatalf("expected blank push ignored, got %q", got)
	}
	inbox.Push("msg-1")
	inbox.Push("msg-2")
	select {
	case <-inbox.Notify():
	default:
		t.Fatal("expected notify signal")
	}
	if got := inbox.Drain(); got != "msg-1\nmsg-2" {
		t.Fatalf("unexpected drained bursts: %q", got)
	}
	if got := inbox.Drain(); got != "" {
		t.Fatalf("expected empty drain after consume, got %q", got)
	}
}
