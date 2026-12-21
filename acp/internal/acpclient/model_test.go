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

func TestSelectionEvidence(t *testing.T) {
	const requested = "claude-fable-5-2"
	c := &Client{calls: map[string]*pendingCall{}, session: sessionModel{id: "s"}}
	selectModel := func(value, reply string) {
		c.calls["1"] = &pendingCall{method: "session/set_config_option", selection: modelSelection{requested: requested, Value: value}, done: make(chan struct{})}
		c.dispatch(rpcEnvelope{ID: json.RawMessage(`1`), Result: json.RawMessage(reply)})
	}
	check := func(wantRequest, wantModel string, wantReport bool) {
		t.Helper()
		if req, model, reported := c.ModelIdentity(); req != wantRequest || model != wantModel || reported != wantReport {
			t.Fatalf("got (%q,%q,%v), want (%q,%q,%v)", req, model, reported, wantRequest, wantModel, wantReport)
		}
	}
	selectModel(requested, `{}`)
	check(requested, requested, false)
	selectModel("fable", `{"configOptions":[{"id":"model","currentValue":"fable"}]}`)
	check(requested, "fable", true)
	c.calls["2"] = &pendingCall{method: "session/set_model", selection: modelSelection{requested: requested, ModelID: requested}, done: make(chan struct{})}
	c.dispatch(rpcEnvelope{ID: json.RawMessage(`2`), Result: json.RawMessage(`{}`)})
	check(requested, requested, false)
	if c.Model() != requested {
		t.Fatal("legacy compatibility fallback lost")
	}
	c.session.observeResult("session/new", json.RawMessage(`{"sessionId":"next"}`))
	check("", "", false)
}
