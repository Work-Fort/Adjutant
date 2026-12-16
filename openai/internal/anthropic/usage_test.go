// SPDX-License-Identifier: Apache-2.0

package anthropic

import (
	"context"
	"strings"
	"testing"

	"github.com/Work-Fort/Adjutant/openai/internal/llm"
)

func TestUsageDetails(t *testing.T) {
	withThinking := strings.Replace(toolUseStream(), `"usage":{"output_tokens":20}`, `"usage":{"output_tokens":20,"output_tokens_details":{"thinking_tokens":12}}`, 1)
	srv := newServer(t, &captured{}, streamResp(withThinking), streamResp(textStream("hi")))
	c, err := NewClient(Options{BaseURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	complete := func() llm.ChatResponse {
		resp, err := c.Complete(context.Background(), llm.ChatRequest{Model: "m", Messages: []llm.Message{{Role: "user", Content: "hi"}}})
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	resp := complete()
	u := resp.Usage
	if resp.ID != "msg_1" || !u.Reported || u.PromptTokens != 105 || u.CachedTokens == nil || *u.CachedTokens != 90 || u.ReasoningTokens == nil || *u.ReasoningTokens != 12 {
		t.Errorf("id %s, usage %+v", resp.ID, u)
	}
	if u := complete().Usage; !u.Reported || u.CachedTokens != nil || u.ReasoningTokens != nil {
		t.Errorf("unreported details: %+v", u)
	}
}
