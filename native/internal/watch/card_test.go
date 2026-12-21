// SPDX-License-Identifier: Apache-2.0

package watch

import (
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// history-bound is Sharkfin v0.117.0 cardActionMetadata on restMessage.
// That release does not forward actions on watch; add a real notification
// fixture when Sharkfin forwards them (#sharkfin#2503).
func cardFrame(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name + ".json")
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(b))
}

func TestCardPress(t *testing.T) {
	for name, origin := range map[string]string{
		"fixed": "button text written by the card's agent",
		"bound": "text came from the form",
	} {
		t.Run(name, func(t *testing.T) {
			frame := strings.Replace(cardFrame(t, "history-bound"), "bound", name, 1)
			var m Message
			if err := json.Unmarshal([]byte(frame), &m); err != nil {
				t.Fatal(err)
			}
			burst := formatBurst(frame)
			path := filepath.Join(t.TempDir(), PendingFile)
			OpenBurstInbox(path, nil).Push(burst)
			for _, prompt := range []string{FormatMessages("design-lead", "", []Message{m}, 0, false), OpenBurstInbox(path, nil).Next()} {
				for _, want := range []string{`kazw (user) pressed "approve" on card #design#12`, origin, "sharkfin card action 17", "#design#13", m.Body} {
					if !strings.Contains(prompt, want) {
						t.Errorf("missing %q in %s", want, prompt)
					}
				}
			}
			if !IsUrgentHumanMention(burst, "design-lead", "") {
				t.Error("press lost mention priority")
			}
		})
	}
}

func TestCardFallback(t *testing.T) {
	frame := cardFrame(t, "history-bound")
	escape := func(s string) string { return strings.ReplaceAll(s, `"`, `\"`) }
	for old, replacement := range map[string]string{
		"a2ui_card_action":  "other",
		"bound":             "future",
		`"action_id":17`:    `"action_id":1.5`,
		`"seq":12`:          `"seq":0`,
		`"name":"approve"`:  `"name":[]`,
		`"revision":2`:      `"revision":null`,
		`"message_id":100,`: ``,
	} {
		if got := formatBurst(strings.Replace(frame, escape(old), escape(replacement), 1)); got != "[#design#13] kazw (user): @design-lead [card #design#12, action 17] Approve" {
			t.Errorf("%s: %s", old, got)
		}
	}
}

func TestBurstLineFormat(t *testing.T) {
	got := formatBurst(cardFrame(t, "notification") + "\n" + `{"id":"3","channel":"chat","channel_type":"dm","from":"bob","body":"hello\nthere"}`)
	if got != "[#general#17] alice (user): hello [📎 a.png image/png 2KB att_1]\n[id=3] dm:chat bob (user): hello there" {
		t.Fatal(got)
	}
}

func TestRecentPress(t *testing.T) {
	var m recentMessage
	if err := json.Unmarshal([]byte(cardFrame(t, "history-bound")), &m); err != nil {
		t.Fatal(err)
	}
	if line := m.line(); !strings.Contains(line, `pressed "approve"`) || !strings.Contains(line, "sharkfin card action 17") {
		t.Fatal(line)
	}
}

func TestMixedBurst(t *testing.T) {
	var logs strings.Builder
	prev := log.Writer()
	log.SetOutput(&logs)
	defer log.SetOutput(prev)
	const old = `[id=4] #chat bob (agent): hi`
	const broken = `{"id":"5","channel":"chat","from":"bob","body":"hello","metadata":{"seq":3,"a2ui_card_action":false}}`
	got := formatBurst(old + "\n" + strings.Repeat("{private\n", 100) + "unrecognized private\n" + broken + "\n" + cardFrame(t, "history-bound"))
	if !strings.HasPrefix(got, old+"\n[#chat#3] bob (user): hello\n[#design#13] kazw (user) pressed ") || strings.Count(got, "\n") != 2 {
		t.Fatal(got)
	}
	if strings.Contains(logs.String(), "private") || strings.Count(logs.String(), "\n") != 1 || !strings.Contains(logs.String(), "101 unreadable") {
		t.Fatal(logs.String())
	}
}

func TestQuotedSenderNotUrgent(t *testing.T) {
	for _, quote := range []string{`kazw (user): @design-lead`, `kazw (user) pressed "approve": @design-lead`} {
		if IsUrgentHumanMention("[#chat#1] alice (agent): "+quote, "design-lead", "") {
			t.Error(quote)
		}
	}
}

func TestOlderServerWithoutAction(t *testing.T) {
	const frame = `{"id":31,"channel":"design","from":"bob","body":"old message","sent_at":"2026-12-17T10:00:00Z"}`
	if got := formatBurst(frame); got != "[id=31] #design bob (user): old message" {
		t.Fatal(got)
	}
}
