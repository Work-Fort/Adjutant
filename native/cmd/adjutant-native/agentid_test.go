// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	adjutantv1 "github.com/Work-Fort/Proto/gen/go/workfort/adjutant/v1"
	"github.com/Work-Fort/Proto/wire"

	"github.com/Work-Fort/Adjutant/native/internal/config"
	"github.com/Work-Fort/Adjutant/native/internal/drain"
	"github.com/Work-Fort/Adjutant/native/internal/llm"
	"github.com/Work-Fort/Adjutant/native/internal/usagelog"
	"github.com/Work-Fort/Adjutant/native/internal/webhook"
)

// Both events carry Hive's agent ID, follow a refresh, and leave it empty
// without one instead of using a name.
func TestWebhookAgentID(t *testing.T) {
	sink := withWebhooks(t, webhook.EventTurnFinished)
	t.Setenv("ADJUTANT_AGENT_NAME", "slug")
	setWebhookAgent("Display Name")
	want := []string{"", "id-1", "id-2", ""}
	for i, id := range want {
		if i > 0 { // the first event is sent before any provisioning
			setWebhookAgentID(" " + id + " ")
		}
		if s := agentState(drain.Change{}, ""); s.AgentID != id || s.AgentName != "Display Name" {
			t.Errorf("state agent ID %q name %q, want ID %q", s.AgentID, s.AgentName, id)
		}
		emitTurnFinished(config.Config{}, "Display Name", "m", "", llm.Usage{}, time.Second, "ok", nil)
	}
	webhooks.Close(context.Background())

	bodies := sink.list()
	if len(bodies) != len(want) {
		t.Fatalf("%d webhooks, want %d", len(bodies), len(want))
	}
	for i, b := range bodies {
		var ev adjutantv1.TurnFinished
		if _, _, err := wire.UnmarshalStandardWebhook(b, &ev); err != nil {
			t.Fatal(err)
		}
		if ev.GetAgentId() != want[i] || ev.GetAgentName() != "Display Name" {
			t.Errorf("turn %d: agent_id %q name %q, want ID %q", i, ev.GetAgentId(), ev.GetAgentName(), want[i])
		}
	}
}

// A runner takes the ID from Hive's first answer and from later refreshes,
// for its webhooks and its prompt_done hook, and labels both events with
// Flow's attribution.
func TestRunnerReportsHiveAgentID(t *testing.T) {
	sink, url := startWebhookSink(t)
	h, hive, _ := handoffDaemon(t, map[string]string{
		"ADJUTANT_WEBHOOK_URLS": url,
		"FLOW_WORKER_RUN_ID":    "run_1",
		"FLOW_TEAM_ID":          " team_1 ",
		"FLOW_PROJECT_ID":       "",
	})
	dir := t.TempDir()
	ids := filepath.Join(dir, "ids")
	hook := filepath.Join(dir, "hook")
	script := "#!/usr/bin/env bash\necho \"$ADJUTANT_AGENT_ID $FLOW_WORKER_RUN_ID\" >> '" + ids + "'\n" +
		"echo \"$ADJUTANT_HOOK_EVENT $ADJUTANT_TURN_STATUS\" >> '" + h.hookLog + "'\n" // the harness counts turns there
	if err := os.WriteFile(hook, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	for k, v := range refreshEnv {
		t.Setenv(k, v)
	}
	t.Setenv("ADJUTANT_PROMPT_DONE_HOOK", hook)
	hive.set(func() { hive.agentID = "id-1" })
	h.start()
	h.work()
	before := logLines(t, h.state, usagelog.Dir)
	hive.set(func() { hive.agentID = "id-2" })
	h.forceRefresh()
	h.sigterm(10 * time.Second)

	hookIDs := strings.Split(strings.TrimSpace(readFile(t, ids)), "\n")
	if hookIDs[0] != "id-1 run_1" || hookIDs[len(hookIDs)-1] != "id-2 run_1" {
		t.Errorf("hook agent IDs %q, want the first id-1 and the last id-2", hookIDs)
	}
	var turns, states []string
	turnIDs := map[string]bool{}
	for _, b := range sink.list() {
		var turn adjutantv1.TurnFinished
		var state adjutantv1.AgentStateChanged
		var labels map[string]string
		if typ, _, err := wire.UnmarshalStandardWebhook(b, &turn); err == nil && typ == webhook.EventTurnFinished {
			turns = append(turns, turn.GetAgentId())
			turnIDs[turn.GetTurnId()] = true
			if turn.GetTurnId() == turn.GetMeta().GetMetadata().GetFields()["event_id"].GetStringValue() {
				t.Error("turn_id is the event ID")
			}
			labels = turn.GetLabels()
		} else if _, _, err := wire.UnmarshalStandardWebhook(b, &state); err != nil {
			t.Fatal(err)
		} else {
			states = append(states, state.GetState()+":"+state.GetAgentId())
			labels = state.GetLabels()
		}
		if _, ok := labels["flow_project_id"]; ok || labels["flow_worker_run"] != "run_1" || labels["flow_team_id"] != "team_1" {
			t.Errorf("labels %v", labels)
		}
	}
	if len(turns) < 2 || turns[0] != "id-1" || turns[len(turns)-1] != "id-2" {
		t.Errorf("turn agent IDs %q, want the first id-1 and the last id-2", turns)
	}
	// Hive has not answered yet at the first event.
	if len(states) < 3 || states[0] != "starting:" || states[1] != "running:id-1" || states[len(states)-1] != "stopped:id-2" {
		t.Errorf("states %q", states)
	}
	// The usage lines follow the refresh too, keep the earlier ones as they
	// were, and belong to the turns of the webhooks.
	lines := logLines(t, h.state, usagelog.Dir)
	if len(before) == 0 || len(lines) <= len(before) || !slices.Equal(lines[:len(before)], before) {
		t.Fatalf("usage lines before the refresh\n%q\nafter\n%q", before, lines)
	}
	for i, line := range lines {
		var e usagelog.Entry
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			t.Fatal(err)
		}
		if i < len(before) && e.AgentID != "id-1" || i == len(lines)-1 && e.AgentID != "id-2" ||
			!turnIDs[e.TurnID] || e.FlowTeamID != "team_1" || e.FlowWorkerRunID != "run_1" || e.FlowProjectID != "" {
			t.Errorf("usage line %d: %s", i, line)
		}
	}
	if len(turnIDs) != len(turns) {
		t.Errorf("%d turn IDs for %d turns", len(turnIDs), len(turns))
	}
}
