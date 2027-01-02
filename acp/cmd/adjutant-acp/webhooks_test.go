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

	"github.com/Work-Fort/Adjutant/acp/internal/acpclient"
	"github.com/Work-Fort/Adjutant/acp/internal/config"
	"github.com/Work-Fort/Adjutant/acp/internal/drain"
	"github.com/Work-Fort/Adjutant/acp/internal/webhook"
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
	t.Cleanup(func() {
		webhooks = nil
		turnSession.Store(nil)
		turnUsage.Store(nil)
		webhookAgent.Store(nil)
		webhookAgentID.Store(nil)
	})
	return s
}

// TestTurnFinishedAlongsidePromptDone checks that a turn emits turn.finished
// and still runs the prompt_done hook unchanged.
func TestTurnFinishedAlongsidePromptDone(t *testing.T) {
	sink := withWebhooks(t)
	dir := t.TempDir()
	dump := filepath.Join(dir, "env.txt")
	hookPath := filepath.Join(dir, "hook.sh")
	if err := os.WriteFile(hookPath, []byte(fmt.Sprintf("#!/usr/bin/env bash\nenv > %q\n", dump)), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{
		ACPMode: "claude-agent-acp", Provider: "anthropic", Account: "claude-work", Model: "configured",
		AnthropicAPIKey: "sk-ant-api03-supersecretvalue", Workspace: dir,
		PromptDoneHook: hookPath, PromptDoneTimeout: 5 * time.Second,
	}
	turnSession.Store(&sessionInfo{id: "sess-1", model: "claude-x", harnessVersion: "1.2.3"})

	if res := runPromptDone(context.Background(), cfg, "agent-x", promptDoneAgent{Slug: "agent-x"}, 2*time.Second, "ok"); !res.Ran || res.Err != nil {
		t.Fatalf("hook %+v", res)
	}
	runPromptDone(context.Background(), cfg, "agent-x", promptDoneAgent{Slug: "agent-x"}, time.Second, "error",
		errors.New("provider said: invalid key sk-ant-api03-supersecretvalue"))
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
	if ok.GetRuntime() != "adjutant-acp" || ok.GetHarness() != "claude-agent-acp" || ok.GetProvider() != "anthropic" ||
		ok.GetAccount() != "claude-work" || ok.GetModel() != "claude-x" || ok.GetSessionId() != "sess-1" ||
		ok.GetHarnessVersion() != "1.2.3" || ok.GetAgentName() != "agent-x" || ok.GetStatus() != "ok" || ok.GetError() != "" ||
		ok.GetDuration().AsDuration() != 2*time.Second || ok.GetTokens() != nil {
		t.Errorf("ok turn %v", &ok)
	}
	if l := ok.GetLabels(); l["project"] != "adjutant" || l["agent"] != "agent-x" || l["work_item"] != "wi_1" || l["flow_instance"] != "ins_1" ||
		l["flow_worker_run"] != "run_1" || l["flow_team_id"] != "team_1" || l["flow_project_id"] != "proj_1" {
		t.Errorf("labels %v", l)
	}
	if failed.GetStatus() != "error" || !strings.Contains(failed.GetError(), "invalid key") {
		t.Errorf("failed turn %v", &failed)
	}
	for _, b := range bodies {
		if strings.Contains(string(b), "supersecret") || strings.Contains(string(b), dir) {
			t.Errorf("webhook leaks a secret or path: %s", b)
		}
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
	runPromptDone(context.Background(), config.Config{}, "agent-y", promptDoneAgent{Slug: "agent-y"}, time.Second, "ok") // filtered out
	stopWebhooks(ctl, time.Second)

	var got []string
	for _, b := range sink.list() {
		var ev adjutantv1.AgentStateChanged
		if typ, _, err := wire.UnmarshalStandardWebhook(b, &ev); err != nil || typ != webhook.EventAgentStateChanged {
			t.Fatalf("type %q err %v", typ, err)
		}
		if ev.GetAgentName() != "agent-y" || ev.GetRuntime() != "adjutant-acp" {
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

func TestAgentStateChangedCarriesTaskCountOnly(t *testing.T) {
	sink := withWebhooks(t, webhook.EventAgentStateChanged)
	setWebhookAgent("agent-y")
	tasks, known := []drain.Task{{Type: "shell", Name: "secret-name"}}, true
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

// TestTurnFinishedTokens checks the token counts of turn.finished, which only
// grok turns have.
func TestTurnFinishedTokens(t *testing.T) {
	n := func(v int) *int { return &v }
	usage := func() *acpclient.PromptUsage {
		return &acpclient.PromptUsage{Input: n(1000), Output: n(200), Total: n(1200), CachedRead: n(600), CachedWrite: n(0), Reasoning: n(50)}
	}
	grok := config.Config{ACPMode: config.HarnessGrok, Provider: config.ProviderGrok, AllotProvider: "grok"}
	grokKey := config.Config{ACPMode: config.HarnessGrok, Provider: config.ProviderGrok, XAIAPIKey: "xai-key"}
	claude := config.Config{ACPMode: "claude-agent-acp", Provider: "anthropic"}
	for _, tc := range []struct {
		name     string
		cfg      config.Config
		usage    *acpclient.PromptUsage
		status   string
		provider string
		tokens   bool
	}{
		{"grok subscription", grok, usage(), "ok", "xai", true},
		{"grok API key", grokKey, usage(), "ok", "xai", true},
		{"cancelled", grok, usage(), "cancelled", "xai", true},
		{"grok without usage", grok, nil, "ok", "xai", false},
		{"claude", claude, usage(), "ok", "anthropic", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sink := withWebhooks(t, webhook.EventTurnFinished)
			turnUsage.Store(tc.usage)
			emitTurnFinished(tc.cfg, "a", time.Second, tc.status, nil)
			emitTurnFinished(tc.cfg, "a", time.Second, "ok", nil) // for example a self-started turn
			webhooks.Close(context.Background())
			bodies := sink.list()
			if len(bodies) != 2 {
				t.Fatalf("%d webhooks", len(bodies))
			}
			var first, second adjutantv1.TurnFinished
			for i, ev := range []*adjutantv1.TurnFinished{&first, &second} {
				if _, _, err := wire.UnmarshalStandardWebhook(bodies[i], ev); err != nil {
					t.Fatal(err)
				}
			}
			if first.GetProvider() != tc.provider {
				t.Errorf("provider %q, want %q", first.GetProvider(), tc.provider)
			}
			if second.GetTokens() != nil {
				t.Errorf("the next turn has the tokens again: %v", second.GetTokens())
			}
			tok := first.GetTokens()
			if !tc.tokens {
				if tok != nil {
					t.Errorf("tokens %v", tok)
				}
				return
			}
			if tok.GetInputTokens() != 1000 || tok.GetOutputTokens() != 200 || tok.GetTotalTokens() != 1200 ||
				tok.GetCachedInputTokens() != 600 || tok.GetReasoningTokens() != 50 {
				t.Errorf("tokens %v", tok)
			}
		})
	}
}

// grokResultExtra is what grok 1.0.122 adds to a session/prompt result, shortened.
const grokResultExtra = `,"_meta":{"modelId":"grok-5","usage":{"inputTokens":1000,"outputTokens":200,"totalTokens":1200,"cachedReadTokens":600,"cacheCreationTokens":0,"reasoningTokens":50}}`

// turnSink is a webhook sink for a whole runner.
func turnSink(t *testing.T) (*webhookSink, string) {
	t.Helper()
	sink := &webhookSink{}
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		sink.mu.Lock()
		defer sink.mu.Unlock()
		sink.bodies = append(sink.bodies, body)
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() {
		webhooks = nil
		turnSession.Store(nil)
		turnUsage.Store(nil)
		webhookAgent.Store(nil)
		webhookAgentID.Store(nil)
	})
	return sink, srv.URL
}

// requireGrokTurns checks that sink got n turns, each with the usage of one prompt.
func requireGrokTurns(t *testing.T, sink *webhookSink, n int) {
	t.Helper()
	bodies := sink.list()
	if len(bodies) != n {
		t.Fatalf("%d turn.finished events, want %d", len(bodies), n)
	}
	for _, b := range bodies {
		var ev adjutantv1.TurnFinished
		if _, _, err := wire.UnmarshalStandardWebhook(b, &ev); err != nil {
			t.Fatal(err)
		}
		if ev.GetHarness() != "grok" || ev.GetProvider() != "xai" || ev.GetStatus() != "ok" ||
			ev.GetTokens().GetTotalTokens() != 1200 || ev.GetTokens().GetCachedInputTokens() != 600 {
			t.Errorf("event %v", &ev)
		}
	}
}

func grokWebhookEnv(url string) map[string]string {
	return map[string]string{
		"ADJUTANT_ACP_MODE":       "grok",
		"XAI_API_KEY":             "xai-test",
		"ADJUTANT_WEBHOOK_URLS":   url,
		"ADJUTANT_WEBHOOK_EVENTS": webhook.EventTurnFinished,
	}
}

// The message and handoff turns of a persistent agent report their usage.
func TestGrokUsageOfAgentTurns(t *testing.T) {
	sink, url := turnSink(t)
	h, _, _ := handoffDaemon(t, grokWebhookEnv(url))
	if err := os.WriteFile(filepath.Join(h.root, "result-extra"), []byte(grokResultExtra), 0o600); err != nil {
		t.Fatal(err)
	}
	h.start()
	h.work()
	h.drained() // after the handoff turn
	h.sigterm(10 * time.Second)
	requireGrokTurns(t, sink, 2)
}

func TestGrokUsageOfWorkerTurns(t *testing.T) {
	sink, url := turnSink(t)
	env := grokWebhookEnv(url)
	env["FAKE_ACP_RESULT_EXTRA"] = grokResultExtra
	h := newWorkerHarness(t, "ok", env)
	code, prompts, logs := runWorkerE2E(t, h)
	if code != 0 || len(prompts) == 0 {
		t.Fatalf("exit %d, %d prompts:\n%s", code, len(prompts), logs)
	}
	requireGrokTurns(t, sink, len(prompts))
}
