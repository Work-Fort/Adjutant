// SPDX-License-Identifier: Apache-2.0

package acpclient

import (
	"encoding/json"
	"testing"
)

func TestSessionModel(t *testing.T) {
	var s sessionModel
	step := func(name, want string, observe func()) {
		t.Helper()
		observe()
		if s.model != want {
			t.Fatalf("%s: model %q, want %q", name, s.model, want)
		}
	}
	result := func(method, raw string) func() { return func() { s.observeResult(method, json.RawMessage(raw)) } }
	update := func(raw string) func() { return func() { s.observeUpdate(json.RawMessage(raw)) } }

	step("new", "a", result("session/new", `{"sessionId":"s","configOptions":[{"id":"model","currentValue":"a"}],"models":{"currentModelId":"x"}}`))
	step("set", "b", result("session/set_config_option", `{"configOptions":[{"id":"model","currentValue":"b"}]}`))
	step("set without options", "b", result("session/set_config_option", `{}`))
	step("other result", "b", result("session/prompt", `{"configOptions":[{"id":"model","currentValue":"x"}]}`))
	step("fallback", "c", update(`{"sessionId":"s","update":{"sessionUpdate":"config_option_update","configOptions":[{"id":"model","currentValue":"c"}]}}`))
	step("another option", "c", update(`{"sessionId":"s","update":{"sessionUpdate":"config_option_update","configOptions":[{"id":"fast","currentValue":true}]}}`))
	step("child session", "c", update(`{"sessionId":"child","update":{"sessionUpdate":"config_option_update","configOptions":[{"id":"model","currentValue":"x"}]}}`))
	step("subagent", "c", update(`{"sessionId":"s","update":{"sessionUpdate":"config_option_update","configOptions":[{"id":"model","currentValue":"x"}],"_meta":{"claudeCode":{"parentToolUseId":"t"}}}}`))
	step("text", "c", update(`{"sessionId":"s","update":{"sessionUpdate":"agent_message_chunk","content":{"text":"config_option_update"}}}`))
	step("legacy", "d", result("session/new", `{"sessionId":"s2","models":{"currentModelId":"d"}}`))
	step("none reported", "", result("session/new", `{"sessionId":"s3"}`))
}
