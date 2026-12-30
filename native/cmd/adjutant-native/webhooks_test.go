// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	adjutantv1 "github.com/Work-Fort/Proto/gen/go/workfort/adjutant/v1"
	"github.com/Work-Fort/Proto/wire"

	"github.com/Work-Fort/Adjutant/native/internal/config"
	"github.com/Work-Fort/Adjutant/native/internal/drain"
	"github.com/Work-Fort/Adjutant/native/internal/llm"
	"github.com/Work-Fort/Adjutant/native/internal/webhook"
)

type webhookSink struct {
	mu     sync.Mutex
	bodies [][]byte
}

func (s *webhookSink) list() [][]byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([][]byte(nil), s.bodies...)
}

// withWebhooks points the package emitter at a test sink for one test.
func withWebhooks(t *testing.T, events ...string) *webhookSink {
	t.Helper()
	s := &webhookSink{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		s.bodies = append(s.bodies, body)
		s.mu.Unlock()
	}))
	t.Cleanup(srv.Close)
	if len(events) == 0 {
		events = webhook.KnownEvents
	}
	webhooks = webhook.New(webhook.Options{
		Config: webhook.Config{URLs: []string{srv.URL}, Events: events, Timeout: 5 * time.Second},
		Labels: webhook.DefaultLabels("agent-x", "/home/agent/src/adjutant", "wi_1", "ins_1",
			webhook.FlowAttribution{WorkerRunID: "run_1", TeamID: "team_1", ProjectID: "proj_1"}),
	})
	t.Cleanup(func() { webhooks = nil; turnSession.Store(nil); webhookAgent.Store(nil); webhookAgentID.Store(nil) })
	return s
}

// TestTurnFinishedAlongsidePromptDone checks that a turn emits turn.finished
// with the counts of usage/*.jsonl and still runs the prompt_done hook.
func TestTurnFinishedAlongsidePromptDone(t *testing.T) {
	sink := withWebhooks(t)
	dir := t.TempDir()
	dump := filepath.Join(dir, "env.txt")
	hookPath := filepath.Join(dir, "hook.sh")
	if err := os.WriteFile(hookPath, []byte(fmt.Sprintf("#!/usr/bin/env bash\nenv > %q\n", dump)), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{
		Harness: config.HarnessOpenAILoop, Provider: "openai-compatible", Account: "acct",
		OpenAIAPIKey: "sk-proj-supersecretvalue", Workspace: dir,
		PromptDoneHook: hookPath, PromptDoneTimeout: 5 * time.Second,
	}
	turnSession.Store(&sessionInfo{id: "sess-1"})
	cached := 4
	usage := llm.Usage{PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15, CachedTokens: &cached, Reported: true}

	if res := runPromptDone(context.Background(), cfg, "agent-x", promptDoneAgent{Slug: "agent-x"}, "gpt-x", "turn-1", usage, 2*time.Second, nil); !res.Ran || res.Err != nil {
		t.Fatalf("hook %+v", res)
	}
	runPromptDone(context.Background(), cfg, "agent-x", promptDoneAgent{Slug: "agent-x"}, "gpt-x", "", llm.Usage{}, time.Second,
		errors.New("provider said: invalid key sk-proj-supersecretvalue"))
	webhooks.Close(context.Background())

	env, err := os.ReadFile(dump)
	if err != nil || !strings.Contains(string(env), "ADJUTANT_HOOK_EVENT=prompt_done\n") || !strings.Contains(string(env), "ADJUTANT_TURN_STATUS=error\n") {
		t.Fatalf("prompt_done hook env (%v):\n%s", err, env)
	}

	bodies := sink.list()
	if len(bodies) != 2 {
		t.Fatalf("%d webhooks", len(bodies))
	}
	var ok, failed adjutantv1.TurnFinished
	for i, ev := range []*adjutantv1.TurnFinished{&ok, &failed} {
		if typ, _, err := wire.UnmarshalStandardWebhook(bodies[i], ev); err != nil || typ != webhook.EventTurnFinished {
			t.Fatalf("type %q err %v", typ, err)
		}
	}
	if ok.GetRuntime() != "adjutant-native" || ok.GetHarness() != "openai-loop" || ok.GetProvider() != "openai-compatible" ||
		ok.GetAccount() != "acct" || ok.GetModel() != "gpt-x" || ok.GetSessionId() != "sess-1" || ok.GetTurnId() != "turn-1" ||
		ok.GetAgentName() != "agent-x" || ok.GetStatus() != "ok" || ok.GetError() != "" ||
		ok.GetDuration().AsDuration() != 2*time.Second {
		t.Errorf("ok turn %v", &ok)
	}
	tok := ok.GetTokens()
	if tok.GetInputTokens() != 10 || tok.GetOutputTokens() != 5 || tok.GetTotalTokens() != 15 || tok.GetCachedInputTokens() != 4 || tok.ReasoningTokens != nil {
		t.Errorf("tokens %v", tok)
	}
	if l := ok.GetLabels(); l["project"] != "adjutant" || l["agent"] != "agent-x" || l["work_item"] != "wi_1" || l["flow_instance"] != "ins_1" ||
		l["flow_worker_run"] != "run_1" || l["flow_team_id"] != "team_1" || l["flow_project_id"] != "proj_1" {
		t.Errorf("labels %v", l)
	}
	if failed.GetStatus() != "error" || !strings.Contains(failed.GetError(), "invalid key") || failed.GetTokens() != nil {
		t.Errorf("failed turn %v", &failed)
	}
	for _, b := range bodies {
		if strings.Contains(string(b), "supersecret") || strings.Contains(string(b), dir) {
			t.Errorf("webhook leaks a secret or path: %s", b)
		}
	}
}

func TestTurnTokens(t *testing.T) {
	if turnTokens(llm.Usage{}) != nil {
		t.Error("unreported usage has tokens")
	}
	reasoning := 2
	got := turnTokens(llm.Usage{PromptTokens: 3, CompletionTokens: 4, ReasoningTokens: &reasoning, Reported: true})
	if *got.Input != 3 || *got.Output != 4 || *got.Total != 7 || *got.Reasoning != 2 || got.CachedInput != nil {
		t.Errorf("tokens %+v", got)
	}
}

func TestAgentStateChangedFromDrain(t *testing.T) {
	sink := withWebhooks(t, webhook.EventAgentStateChanged)
	setWebhookAgent("agent-y")
	ctl := drain.NewController(drain.Options{OnChange: onStateChange})
	announceStart(ctl)
	ctl.SetBoot(drain.Boot{ProfileRevision: 4, Ready: true})
	ctl.Request()
	ctl.Cancel()
	runPromptDone(context.Background(), config.Config{}, "agent-y", promptDoneAgent{Slug: "agent-y"}, "m", "", llm.Usage{}, time.Second, nil) // filtered out
	stopWebhooks(ctl, time.Second)

	var got []string
	for _, b := range sink.list() {
		var ev adjutantv1.AgentStateChanged
		if typ, _, err := wire.UnmarshalStandardWebhook(b, &ev); err != nil || typ != webhook.EventAgentStateChanged {
			t.Fatalf("type %q err %v", typ, err)
		}
		if ev.GetAgentName() != "agent-y" || ev.GetRuntime() != "adjutant-native" {
			t.Errorf("event %v", &ev)
		}
		got = append(got, fmt.Sprintf("%s:%s->%s ready=%v healthy=%v rev=%d", ev.GetReason(), ev.GetPreviousState(), ev.GetState(), ev.GetReady(), ev.GetHealthy(), ev.GetProfileRevision()))
	}
	want := []string{
		"boot:->starting ready=false healthy=false rev=0",
		"boot:starting->running ready=true healthy=true rev=4",
		"drain_requested:running->draining ready=true healthy=true rev=4",
		"drain_cancelled:draining->running ready=true healthy=true rev=4",
		"shutdown:running->stopped ready=true healthy=true rev=4",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("events:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestRunningJobsNotKnownWithoutManager(t *testing.T) {
	if tasks, known := runningJobs(nil); known || tasks != nil {
		t.Fatalf("known without a job manager: %v", tasks)
	}
}

func TestAgentStateChangedCarriesTaskCountOnly(t *testing.T) {
	sink := withWebhooks(t, webhook.EventAgentStateChanged)
	setWebhookAgent("agent-y")
	tasks, known := []drain.Task{{Type: "job", Name: "secret-name"}}, true
	ctl := drain.NewController(drain.Options{
		OnChange:        onStateChange,
		BackgroundTasks: func() ([]drain.Task, bool) { return tasks, known },
	})
	ctl.Request()
	tasks = nil // ending a task sends nothing
	known = false
	ctl.Cancel()
	stopWebhooks(ctl, time.Second)

	var counts []string
	for _, b := range sink.list() {
		if strings.Contains(string(b), "secret-name") {
			t.Fatalf("a task name in %s", b)
		}
		var ev adjutantv1.AgentStateChanged
		if _, _, err := wire.UnmarshalStandardWebhook(b, &ev); err != nil {
			t.Fatal(err)
		}
		v, ok := ev.GetMetadata().AsMap()["background_task_count"]
		counts = append(counts, fmt.Sprintf("%s:%v:%v", ev.GetReason(), v, ok))
	}
	want := "drain_requested:1:true,drain_cancelled:<nil>:false,shutdown:<nil>:false"
	if got := strings.Join(counts, ","); got != want {
		t.Errorf("got %s, want %s", got, want)
	}
}
