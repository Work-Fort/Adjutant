// SPDX-License-Identifier: Apache-2.0

package main

import (
	"slices"
	"strings"
	"testing"
)

func TestBurstChannels(t *testing.T) {
	for _, tc := range []struct {
		burst string
		want  []string
	}{
		{"", nil},
		{"no header here", nil},
		{"[#x#1] a (user): hi\n[dm:kaz#4] kaz (user): yo\n[#x#2] a (user): again\n[#y#3] b (agent): ok", []string{"#x", "dm:kaz", "#y"}},
		{"[#x] missing seq\n[#x#abc] bad seq\n[#x#1 unclosed\n[other] text\n  [#z#1] indented\n[##1] empty", nil},
		{"text before\n[#a-b#10] c (user): [#q#1] inline", []string{"#a-b"}},
	} {
		if got := burstChannels(tc.burst); !slices.Equal(got, tc.want) {
			t.Errorf("burstChannels(%q) = %q, want %q", tc.burst, got, tc.want)
		}
	}
}

func TestFirstPromptMidTurnNotice(t *testing.T) {
	const burst = "[#x#1] a (user): hi\n[dm:kaz#2] kaz (user): yo"
	const header = "Incoming Sharkfin message burst:\n"

	idle := firstPrompt("boot", false, "", burst, midTurnNotice(false, burst))
	if strings.Contains(idle, "previous turn") {
		t.Fatalf("idle-queued burst annotated:\n%s", idle)
	}
	if !strings.HasSuffix(idle, "---\n\n"+header+burst) {
		t.Fatalf("idle prompt:\n%s", idle)
	}

	notice := midTurnNotice(true, burst)
	fresh := firstPrompt("boot", false, "", burst, notice)
	if !strings.Contains(fresh, notice+"\n\n"+header+burst) {
		t.Fatalf("notice not right before the burst:\n%s", fresh)
	}
	if !strings.Contains(notice, "previous turn was still running") || !strings.Contains(notice, "#x, dm:kaz") {
		t.Fatalf("notice: %q", notice)
	}
	if got := midTurnNotice(true, "plain text"); !strings.Contains(got, "the recent channel history") {
		t.Fatalf("notice without channels: %q", got)
	}
	if midTurnNotice(true, "") != "" {
		t.Fatal("notice without a burst")
	}
	if got := firstPrompt("boot", false, "", "", midTurnNotice(true, burst)); strings.Contains(got, "previous turn") {
		t.Fatalf("notice without burst text in prompt:\n%s", got)
	}
}
