// SPDX-License-Identifier: Apache-2.0

package watch

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Sharkfin v0.117.0 pkg/daemon: cardActionMetadata on restMessage for
// history; for watch, copy its splitMessageMetadata action field into
// notificationToProto's metadata before wire.Marshal. v0.117.0 itself
// forwards only seq and attachments on watch.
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
		"fixed":         "button text written by the card's agent",
		"bound":         "text came from the form",
		"history-bound": "text came from the form",
	} {
		t.Run(name, func(t *testing.T) {
			frame := cardFrame(t, name)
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
	frame := cardFrame(t, "fixed")
	for old, replacement := range map[string]string{
		"a2ui_card_action":  "other",
		"fixed":             "future",
		`"action_id":17`:    `"action_id":1.5`,
		`"seq":12`:          `"seq":0`,
		`"name":"approve"`:  `"name":[]`,
		`"revision":2`:      `"revision":null`,
		`"message_id":100,`: ``,
	} {
		if got := formatBurst(strings.Replace(frame, old, replacement, 1)); got != "[#design#13] kazw (user): @design-lead [card #design#12, action 17] Approve" {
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
	for _, name := range []string{"history-bound", "bound"} {
		var m recentMessage
		if err := json.Unmarshal([]byte(cardFrame(t, name)), &m); err != nil {
			t.Fatal(err)
		}
		if line := m.line(); !strings.Contains(line, `pressed "approve"`) || !strings.Contains(line, "sharkfin card action 17") {
			t.Fatal(line)
		}
	}
}
