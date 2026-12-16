// SPDX-License-Identifier: Apache-2.0

package acpclient

import (
	"context"
	"encoding/json"
	"strings"
	"syscall"
	"time"
)

// maxAskText bounds the text returned by Ask.
const maxAskText = 4 << 10

// Ask sends text and returns the beginning of what the agent says, and why the
// turn ended. Unlike the other prompt methods it returns as soon as ctx ends,
// without cancelling the turn: close the client then.
func (c *Client) Ask(ctx context.Context, sessionID, text string) (answer, stopReason string, err error) {
	var said strings.Builder
	params := map[string]any{
		"sessionId": sessionID,
		"prompt":    []map[string]string{{"type": "text", "text": text}},
	}
	raw, err := c.callSent(ctx, "session/prompt", params, "", 0, nil, func(method string, raw json.RawMessage) {
		var p struct {
			Update struct {
				SessionUpdate string `json:"sessionUpdate"`
				Content       struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"update"`
		}
		if method == "session/update" && json.Unmarshal(raw, &p) == nil &&
			p.Update.SessionUpdate == "agent_message_chunk" && said.Len()+len(p.Update.Content.Text) <= maxAskText {
			said.WriteString(p.Update.Content.Text)
		}
	})
	if err != nil {
		return "", "", err
	}
	var result struct {
		StopReason string `json:"stopReason"`
	}
	_ = json.Unmarshal(raw, &result) // "" is not a normal end
	return strings.TrimSpace(said.String()), result.StopReason, nil
}

// CloseGroup is Close, but also waits for the processes that the agent started:
// one of them may be saving a renewed sign-in. What is left after grace is
// killed.
func (c *Client) CloseGroup(grace time.Duration) {
	deadline := time.Now().Add(grace)
	_ = c.terminate(grace)
	group := -c.cmd.Process.Pid
	for syscall.Kill(group, 0) == nil {
		if !time.Now().Before(deadline) {
			_ = syscall.Kill(group, syscall.SIGKILL)
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
}
