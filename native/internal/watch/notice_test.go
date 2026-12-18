// SPDX-License-Identifier: Apache-2.0

package watch

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestChannelFromBurst(t *testing.T) {
	cases := map[string]string{
		"[#adjutant#210] kazw (user): hi":                                    "adjutant",
		"[#general#5] a (user): x\n[#adjutant/7] b (user): y":                "adjutant",
		"[dm:kazw-adjutant-lead#3] kazw (user): ping":                        "kazw-adjutant-lead",
		"[id=3166] #sharkfin kazw (user): @agent-sharkfin-openai Please run": "sharkfin",
		"no channel here": "",
	}
	for in, want := range cases {
		if got := ChannelFromBurst(in); got != want {
			t.Errorf("ChannelFromBurst(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestNotifierCooldown(t *testing.T) {
	now := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	var sent []string
	n := &Notifier{
		Cooldown: 15 * time.Minute,
		Now:      func() time.Time { return now },
		Send: func(_ context.Context, _, channel, text string) error {
			sent = append(sent, channel+":"+text)
			return nil
		},
	}
	ctx := context.Background()
	if ok, _ := n.Notify(ctx, "adjutant", "quota"); !ok {
		t.Fatal("first notice must send")
	}
	if ok, _ := n.Notify(ctx, "adjutant", "quota"); ok {
		t.Fatal("second notice within cooldown must be suppressed")
	}
	if ok, _ := n.Notify(ctx, "general", "quota"); !ok {
		t.Fatal("cooldown is per channel")
	}
	now = now.Add(16 * time.Minute)
	if ok, _ := n.Notify(ctx, "adjutant", "quota"); !ok {
		t.Fatal("notice after cooldown must send")
	}
	if ok, _ := n.Notify(ctx, "", "quota"); ok {
		t.Fatal("empty channel must not send")
	}
	if len(sent) != 3 {
		t.Fatalf("sent = %v", sent)
	}
}

func TestSendMessageUsesStdin(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "out.txt")
	bin := filepath.Join(dir, "sharkfin")
	script := "#!/bin/sh\necho \"$*\" > " + out + "\ncat >> " + out + "\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := SendMessage(context.Background(), bin, "adjutant", "quota exhausted"); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(string(b)); got != "send adjutant\nquota exhausted" {
		t.Fatalf("unexpected sharkfin invocation: %q", got)
	}
}

// A quota notice for a DM burst goes to the DM channel name with the "dm:"
// display prefix removed; `sharkfin send <dm-channel-name>` posts to the DM
// (the target is the channel or DM channel name, positional).
func TestNotifierDMBurstTargetsDMChannel(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "out.txt")
	bin := filepath.Join(dir, "sharkfin")
	script := "#!/bin/sh\necho \"$*\" > " + out + "\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	channel := ChannelFromBurst("[#adjutant#9] a (user): x\n[dm:kazw-adjutant-lead#3] kazw (user): ping")
	n := &Notifier{SharkfinBin: bin}
	if ok, err := n.Notify(context.Background(), channel, "quota"); !ok || err != nil {
		t.Fatalf("notify: %v %v", ok, err)
	}
	b, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(string(b)); got != "send kazw-adjutant-lead" {
		t.Fatalf("unexpected sharkfin invocation: %q", got)
	}
}
