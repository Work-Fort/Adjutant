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
// watch-* are raw /notifications/subscribe frames from Sharkfin v0.133.0
// (forwarding since v0.117.1, #sharkfin#2508), which `sharkfin watch
// --format json` prints unchanged. They were captured from its own handler
// and encoder: a replayed fixed press, a live bound press, and a typed
// message with a press's text but no action. Never edit them into new cases.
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

func TestWatchCardPress(t *testing.T) {
	for name, want := range map[string][]string{
		"watch-replay-fixed": {`[#design#2] bob (user) pressed "approve" on card #design#1 (revision 1; action 1; button text written by the card's agent; read input: sharkfin card action 1): @asker [card #design#1, action 1] Approve`},
		"watch-live-bound":   {`[#design#3] kazw (user) pressed "say" on card #design#1 (revision 1; action 2; text came from the form; read input: sharkfin card action 2): @asker [card #design#1, action 2] Ship it`},
	} {
		t.Run(name, func(t *testing.T) {
			frame := cardFrame(t, name)
			var m Message
			if err := json.Unmarshal([]byte(frame), &m); err != nil {
				t.Fatal(err)
			}
			if m.action.GetActionId() == 0 || m.action.GetMessageId() != 1 || m.action.GetSeq() != 1 {
				t.Fatalf("action not read from Notification.metadata: %+v", m.action)
			}
			burst := formatBurst(frame)
			if burst != want[0] {
				t.Fatalf("burst:\n got %s\nwant %s", burst, want[0])
			}
			path := filepath.Join(t.TempDir(), PendingFile)
			OpenBurstInbox(path, nil).Push(burst)
			for _, prompt := range []string{FormatMessages("asker", "", []Message{m}, 0, false), OpenBurstInbox(path, nil).Next()} {
				head := strings.SplitN(want[0], ": @asker", 2)[0]
				head = head[strings.Index(head, "] ")+2:]
				if !strings.Contains(prompt, head) || !strings.Contains(prompt, m.Body) {
					t.Errorf("missing press %q in %s", head, prompt)
				}
			}
			if !IsUrgentHumanMention(burst, "asker", "") {
				t.Error("press lost mention priority")
			}
		})
	}
}

// A person can type a press's text; without the server's action it stays a message.
func TestWatchTypedPressIsOrdinary(t *testing.T) {
	frame := cardFrame(t, "watch-live-typed")
	const want = "[#design#4] kazw (user): @asker [card #design#1, action 2] Approve"
	var m Message
	if err := json.Unmarshal([]byte(frame), &m); err != nil {
		t.Fatal(err)
	}
	if got := formatBurst(frame); got != want || m.action != nil || strings.Contains(FormatMessages("asker", "", []Message{m}, 0, false), "pressed") {
		t.Fatalf("typed text read as a press: %s", got)
	}
	if !IsUrgentHumanMention(want, "asker", "") {
		t.Error("ordinary mention lost priority")
	}
}

func TestWatchCardFallback(t *testing.T) {
	frame := cardFrame(t, "watch-live-bound")
	for old, replacement := range map[string]string{
		`"a2ui_card_action"`: `"other"`,
		`"bound"`:            `"future"`,
		`"action_id":2`:      `"action_id":2.5`,
		`"seq":1,`:           `"seq":0,`,
		`"name":"say"`:       `"name":" "`,
		`"revision":1`:       `"revision":-1`,
		`"message_id":1,`:    ``,
	} {
		if !strings.Contains(frame, old) {
			t.Fatalf("fixture lacks %s", old)
		}
		if got := formatBurst(strings.Replace(frame, old, replacement, 1)); got != "[#design#3] kazw (user): @asker [card #design#1, action 2] Ship it" {
			t.Errorf("%s: %s", old, got)
		}
	}
}

// Proto JSON writes int64 as a string, so IDs may arrive either way. Both must
// keep every digit: 9007199254740993 does not fit a float64.
func TestWatchCardIDForms(t *testing.T) {
	frame := cardFrame(t, "watch-live-bound")
	for _, ids := range []string{
		`"action_id":9007199254740993,"message_id":9007199254740995`,
		`"action_id":"9007199254740993","message_id":"9007199254740995"`,
	} {
		got := strings.Replace(frame, `"action_id":2,"message_id":1`, ids, 1)
		if got == frame {
			t.Fatal("fixture lacks the IDs")
		}
		var m Message
		if err := json.Unmarshal([]byte(got), &m); err != nil {
			t.Fatal(err)
		}
		if m.action.GetActionId() != 9007199254740993 || m.action.GetMessageId() != 9007199254740995 || !strings.Contains(m.press(), "sharkfin card action 9007199254740993)") {
			t.Errorf("%s: read as %v", ids, m.action)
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
