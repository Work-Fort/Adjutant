// SPDX-License-Identifier: Apache-2.0

package acpclient

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// loadAgent answers initialize with $CAPS, replays history before it answers
// session/load, refuses the session "gone", and sends live output on _live.
const loadAgent = `#!/usr/bin/env bash
update() { printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"old","update":{%s}}}\n' "$1"; }
while IFS= read -r line; do
  id=$(printf '%s' "$line" | sed -n 's/.*"id":\([0-9]*\).*/\1/p')
  case "$line" in
    *'"method":"initialize"'*) printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1,"agentCapabilities":%s}}\n' "$id" "$CAPS" ;;
    *'"sessionId":"gone"'*) update '"sessionUpdate":"agent_message_chunk"'; printf '{"jsonrpc":"2.0","id":%s,"error":{"code":-32002,"message":"Resource not found"}}\n' "$id" ;;
    *'"method":"session/load"'*)
      printf '%s\n' "$line" > "$LOG"
      update '"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"old"}'
      update '"sessionUpdate":"tool_call","toolCallId":"t","status":"pending"'
      update '"sessionUpdate":"async_task_spawned","asyncTaskId":"b","taskType":"shell"'
      update '"sessionUpdate":"config_option_update","configOptions":[{"id":"model","currentValue":"replayed"}]'
      printf '{"jsonrpc":"2.0","id":%s,"result":{"configOptions":[{"id":"model","currentValue":"now","options":[{"value":"now","name":"Now"}]}]}}\n' "$id" ;;
    *'"method":"session/set_config_option"'*)
      update '"sessionUpdate":"config_option_update","configOptions":[{"id":"model","currentValue":"live"}]'
      update '"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"live"}'
      printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id" ;;
  esac
done
`

func startLoadAgent(t *testing.T, caps string) (c *Client, log string) {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "agent")
	log = filepath.Join(dir, "log")
	if err := os.WriteFile(bin, []byte(loadAgent), 0o755); err != nil {
		t.Fatal(err)
	}
	c, err := Start(bin, nil, dir, []string{"CAPS=" + caps, "LOG=" + log})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	if err := c.Initialize(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	return c, log
}

func TestLoadSessionCapabilities(t *testing.T) {
	for _, c := range []struct {
		caps         string
		load, resume bool
	}{
		{`{"loadSession":true,"sessionCapabilities":{"resume":{},"list":{}}}`, true, true},
		{`{"loadSession":true}`, true, false},
		{`{"loadSession":false,"sessionCapabilities":{"resume":null}}`, false, false},
		{`{"loadSession":"yes"}`, false, false},
		{`{}`, false, false},
		{`null`, false, false},
	} {
		cl, _ := startLoadAgent(t, c.caps)
		if cl.SupportsLoadSession() != c.load || cl.SupportsResumeSession() != c.resume {
			t.Errorf("%s: load %v, resume %v", c.caps, cl.SupportsLoadSession(), cl.SupportsResumeSession())
		}
	}
}

func TestLoadSessionSuppressesReplay(t *testing.T) {
	c, log := startLoadAgent(t, `{"loadSession":true}`)
	updates, changes, signals := make(chan string, 9), make(chan struct{}, 9), make(chan string, 9)
	c.SetUpdateFunc(func(p json.RawMessage) { updates <- string(p) })
	c.SetModelChangeFunc(func() { changes <- struct{}{} })
	c.SetModelSignalFunc(func(m string) { signals <- m })

	var refused *CallError
	if err := c.LoadSession(t.Context(), "gone", "/w"); !errors.As(err, &refused) || refused.Code != -32002 {
		t.Fatalf("missing session: %v", err)
	}
	if err := c.LoadSession(t.Context(), "", "/w"); err == nil {
		t.Fatal("no session id accepted")
	}
	if err := c.LoadSession(t.Context(), "old", "/w"); err != nil {
		t.Fatal(err)
	}
	var req struct{ Params json.RawMessage }
	data, _ := os.ReadFile(log)
	if err := json.Unmarshal(data, &req); err != nil || string(req.Params) != `{"sessionId":"old","cwd":"/w","mcpServers":[]}` {
		t.Errorf("request %s %v", data, err)
	}
	if len(updates)+len(changes)+len(signals) != 0 || c.SelfTurnPending() || len(c.BackgroundTasks()) != 0 {
		t.Errorf("the replay was reported: %d updates, %d changes, %d signals, self turn %v, tasks %v", len(updates), len(changes), len(signals), c.SelfTurnPending(), c.BackgroundTasks())
	}
	if c.Model() != "now" || len(c.SessionModels()) != 1 {
		t.Errorf("model %q of %v", c.Model(), c.SessionModels())
	}

	// From the answer on, the session is live, under its old id.
	if _, err := c.SetModel(t.Context(), "old", "now"); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-signals:
		if got != "live" {
			t.Errorf("signal %q", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a live model change was not reported")
	}
	if len(updates) != 2 || !strings.Contains(<-updates, "live") || !c.SelfTurnPending() {
		t.Error("live output was not reported")
	}
}
