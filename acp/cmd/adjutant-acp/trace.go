// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"strings"
	"sync"

	"github.com/Work-Fort/Adjutant/acp/internal/flowclient"
	"github.com/Work-Fort/Adjutant/acp/internal/guard"
)

// ACP can omit inputs until a later update. Keep only one bounded in-flight
// assembly; ambiguous ordering or missing correlation freezes the prefix.
// Never release individual chunks, raw metadata or thought blocks.
type sessionTrace struct {
	mu                sync.Mutex
	sink              *flowclient.Trace
	handIn            string
	session, id, name string
	called            bool
	output, answer    string
}

func (t *sessionTrace) finish() {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.id != "" {
		t.sink.Stop()
		return
	}
	t.sink.Finish(t.answer)
}

func (t *sessionTrace) update(p *sessionUpdate, meta updateMeta) {
	if t == nil || meta.ClaudeCode.ParentToolUseID != "" || meta.ClaudeCode.Kind == "informational" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	u := p.Update
	if len(u.Content)+len(u.RawInput)+len(u.Args)+len(u.RawOutput) > 128<<10 {
		t.sink.Stop()
		return
	}
	switch u.Kind {
	case "agent_message_chunk":
		var b struct {
			Type string
			Text *string
		}
		if json.Unmarshal(u.Content, &b) != nil || b.Type != "text" || b.Text == nil || len(t.answer)+len(*b.Text) > 64<<10 {
			t.sink.Stop()
			return
		}
		t.answer += *b.Text
		return
	case "tool_call":
		if t.id != "" || u.ToolCallID == "" || len(u.ToolCallID)+len(p.SessionID)+len(u.Name) > 1024 {
			t.sink.Stop()
			return
		}
		t.id, t.session, t.name = u.ToolCallID, p.SessionID, u.Name
		t.called = false
		t.output = ""
		t.answer = ""
	case "tool_call_update":
		if t.id == "" || t.id != u.ToolCallID || t.session != p.SessionID {
			t.sink.Stop()
			return
		}
	default:
		return
	}
	terminal := u.Status == "completed" || u.Status == "failed"
	// An empty placeholder isn't evidence of a call. Wait for actual
	// arguments, or freeze the prefix if the terminal update lacks them.
	var input json.RawMessage
	for _, raw := range []json.RawMessage{u.RawInput, u.Args} {
		var fields map[string]json.RawMessage
		if json.Unmarshal(raw, &fields) == nil && len(fields) > 0 {
			input = raw
			break
		}
	}
	if terminal && !t.called && input == nil {
		t.sink.Stop()
		return
	}
	if t.name == "" && len(u.Name) <= 128 {
		t.name = u.Name
	}
	if t.called && len(input) != 0 {
		// Do not associate potentially changed arguments with previously approved output.
		t.sink.Stop()
		return
	}
	if !t.called && len(input) > 0 {
		t.sink.Call(t.name, input)
		t.called = true
		if guard.RunsTransition(commandOf(input), t.handIn) {
			t.sink.Flush()
		}
	}
	text, exit := rawOutput(u.RawOutput)
	if text == "" {
		text = visibleToolText(u.Content)
	}
	if len(t.output)+len(text) > 64<<10 {
		t.sink.Stop()
		return
	}
	t.output += text
	if terminal {
		if meta.JetBrains.Air.AsyncTasks.Backgrounded {
			t.sink.Stop()
			return
		}
		t.sink.Result(t.output, u.Status == "failed", exit)
		t.id = ""
		t.output = ""
	}
}

// Tool content is a list of typed ACP blocks. Never use arbitrary text
// members (e.g. embedded resources, annotations, reasoning).
func visibleToolText(raw json.RawMessage) string {
	type block struct{ Type, Text string }
	var blocks []struct {
		Type    string
		Content block
	}
	if json.Unmarshal(raw, &blocks) != nil {
		return ""
	}
	var out strings.Builder
	for _, b := range blocks {
		if b.Type == "content" && b.Content.Type == "text" {
			out.WriteString(b.Content.Text)
		}
	}
	return out.String()
}
