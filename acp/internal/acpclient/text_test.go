// SPDX-License-Identifier: Apache-2.0

package acpclient

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestPromptForText(t *testing.T) {
	for stopReason, wantText := range map[string]string{"end_turn": "final note", "refusal": "", "max_tokens": ""} {
		dir := t.TempDir()
		bin := filepath.Join(dir, "acp")
		script := `#!/usr/bin/env bash
update() { printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s","update":%s}}\n' "$1"; }
read -r line
update '{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"let me look"}}'
update '{"sessionUpdate":"tool_call","toolCallId":"1","content":[]}'
update '{"sessionUpdate":"agent_thought_chunk","content":{"type":"text","text":"hmm"}}'
update '{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"final "}}'
update '{"sessionUpdate":"tool_call_update","toolCallId":"1","content":[]}'
update '{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"note"}}'
printf '{"jsonrpc":"2.0","id":1,"result":{"stopReason":"` + stopReason + `"}}\n'
read -r line
`
		if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		c, err := Start(bin, nil, dir, nil)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		got, err := c.PromptForText(ctx, "s", "hi", 0)
		cancel()
		_ = c.Close()
		if got != wantText || (err == nil) != (wantText != "") {
			t.Errorf("%s: got %q, %v", stopReason, got, err)
		}
		if c.StopReason() != stopReason || (err != nil) != errors.Is(err, ErrStoppedEarly) {
			t.Errorf("%s: stop reason %q, %v", stopReason, c.StopReason(), err)
		}
	}
}
