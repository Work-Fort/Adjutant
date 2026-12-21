// SPDX-License-Identifier: Apache-2.0

package watch

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
)

func TestMessageFormats(t *testing.T) {
	want := Message{ID: 19302, Seq: 247, Channel: "pylon", ChannelType: "channel", From: "lead", FromType: "agent", Body: "@dev hi", SentAt: "2026-12-20T10:54:09Z"}
	const rest = `"channel":"pylon","channel_type":"channel","from":"lead","from_type":"agent","body":"@dev hi","sent_at":"2026-12-20T10:54:09Z"`
	for name, line := range map[string]string{
		"legacy":         `{"id":19302,"seq":247,` + rest + `}`,
		"common.v1":      `{"id":"19302","metadata":{"seq":247,"attachments":[{"id":"att_1","size_bytes":3}]},` + rest + `}`,
		"float metadata": `{"id":"19302","metadata":{"seq":247.0},` + rest + `}`,
		"unknown field":  `{"id":"19302","future":true,"metadata":{"seq":"247"},` + rest + `}`,
	} {
		var got Message
		if err := json.Unmarshal([]byte(line), &got); err != nil || got != want {
			t.Errorf("%s: got %+v, %v", name, got, err)
		}
	}
	for _, line := range []string{`{"id":"x1"}`, `{"id":1.5}`, `[]`, `{"id":"7","metadata":{"seq":1.5}}`} {
		if json.Unmarshal([]byte(line), new(Message)) == nil {
			t.Errorf("%s: no error", line)
		}
	}
}

func TestFollowerLogsUnreadableLines(t *testing.T) {
	var logs []string
	f := &Follower{opts: FollowerOptions{Identity: "dev", Logf: func(format string, args ...any) { logs = append(logs, fmt.Sprintf(format, args...)) }}}
	f.receive([]byte("  "))
	for range 5 {
		f.receive([]byte(`{"id":"secret-text"}`))
	}
	if len(logs) != followerMaxUnreadLogs || strings.Contains(strings.Join(logs, ""), "secret-text") {
		t.Fatalf("logs %q", logs)
	}
	f.receive([]byte(`{"id":"7","metadata":{"seq":3},"channel":"c","channel_type":"channel","from":"lead","body":"@dev hi"}`))
	if f.Pending() != 1 {
		t.Fatal("the message after unreadable lines was lost")
	}
}

func TestRecentMessageReadsTheSameFormats(t *testing.T) {
	var got recentMessage
	line := `{"id":"19302","channel":"pylon","from":"lead","body":"hi","metadata":{"seq":247}}`
	if err := json.Unmarshal([]byte(line), &got); err != nil || got.ID != 19302 || got.Seq != 247 || got.Channel != "pylon" {
		t.Fatalf("got %+v, %v", got, err)
	}
}

// Sharkfin abb19e7: notificationToProto + wire.Marshal with the payload
// from pkg/daemon.TestNotificationToProtoDecodesThroughWireAndWatch.
func TestSharkfinNotification(t *testing.T) {
	data, err := os.ReadFile("testdata/notification.json")
	if err != nil {
		t.Fatal(err)
	}
	want := Message{ID: 9007199254740993, Seq: 17, Channel: "general", ChannelType: "channel", From: "alice", FromType: "user", Body: "hello", SentAt: "2026-12-17T10:00:00.5Z"}
	var got Message
	if err := json.Unmarshal(data, &got); err != nil || got != want {
		t.Fatalf("got %+v, %v", got, err)
	}
}
