// SPDX-License-Identifier: Apache-2.0

package loop

import (
	"strings"
	"testing"

	"github.com/Work-Fort/Adjutant/native/internal/llm"
)

func TestTranscriptForHandoff(t *testing.T) {
	r := &Runner{history: []llm.Message{
		{Role: "system", Content: "secret system prompt"},
		{Role: "user", Content: "first question"},
		{Role: "assistant", Content: "first answer"},
		{Role: "tool", Content: "tool output"},
		{Role: "user", Content: "second question"},
	}}
	got := r.TranscriptForHandoff(0)
	for _, want := range []string{"first question", "first answer", "second question"} {
		if !strings.Contains(got, want) {
			t.Errorf("transcript lacks %q:\n%s", want, got)
		}
	}
	for _, bad := range []string{"secret system prompt", "tool output"} {
		if strings.Contains(got, bad) {
			t.Errorf("transcript has %q", bad)
		}
	}
	if strings.Index(got, "first question") > strings.Index(got, "second question") {
		t.Errorf("transcript out of order:\n%s", got)
	}

	short := r.TranscriptForHandoff(150)
	if len(short) > 150 || !strings.Contains(short, "second question") || strings.Contains(short, "first question") {
		t.Errorf("clipped transcript (%d bytes):\n%s", len(short), short)
	}
	if (&Runner{history: []llm.Message{{Role: "system"}}}).TranscriptForHandoff(0) != "" {
		t.Error("empty conversation gave a transcript")
	}
}
