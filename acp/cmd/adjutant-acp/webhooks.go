// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Work-Fort/Adjutant/acp/internal/acpclient"
	"github.com/Work-Fort/Adjutant/acp/internal/config"
	"github.com/Work-Fort/Adjutant/acp/internal/drain"
	"github.com/Work-Fort/Adjutant/acp/internal/hook"
	"github.com/Work-Fort/Adjutant/acp/internal/idle"
	"github.com/Work-Fort/Adjutant/acp/internal/profileboot"
	"github.com/Work-Fort/Adjutant/acp/internal/webhook"
)

// webhookRuntime is the runtime reported in webhook events.
const webhookRuntime = "adjutant-acp"

// maxWebhookFlush bounds how long the runner waits for queued webhooks at exit.
const maxWebhookFlush = 10 * time.Second

// webhooks emits turn.finished and agent.state_changed; nil (does nothing)
// when ADJUTANT_WEBHOOK_URLS is unset.
var webhooks *webhook.Emitter

// webhookAgent is the agent name reported in agent.state_changed events.
var webhookAgent atomic.Pointer[string]

// webhookAgentID is Hive's stable agent ID reported in both events; empty when
// Hive provided none. A name never takes its place.
var webhookAgentID atomic.Pointer[string]

// asleep is set when the runner exits to go to sleep: its last
// agent.state_changed (state stopped) then has reason idle.Reason.
var asleep atomic.Bool

// turnSession is the session reported in turn.finished events.
var turnSession atomic.Pointer[sessionInfo]

// turnUsage is the usage of the prompted turn that just ended, for its
// turn.finished event, which takes it. Self-started turns have none.
var turnUsage atomic.Pointer[acpclient.PromptUsage]

type sessionInfo struct {
	id, model, harnessVersion string
}

// startWebhooks returns the emitter for cfg, or nil when webhooks are off or
// misconfigured (logged; the runner continues without them).
func startWebhooks(cfg config.Config, logf func(string, ...any)) *webhook.Emitter {
	if cfg.WebhookErr != nil {
		logf("webhooks disabled: %s", profileboot.Sanitize(cfg.WebhookErr))
		return nil
	}
	if !cfg.Webhook.Enabled() {
		return nil
	}
	client, err := config.WebhookHTTPClient(cfg)
	if err != nil {
		logf("webhooks disabled: %s", profileboot.Sanitize(err))
		return nil
	}
	return webhook.New(webhook.Options{
		Config: cfg.Webhook,
		Client: client,
		Labels: webhook.DefaultLabels(os.Getenv("ADJUTANT_AGENT_NAME"), cfg.Workspace, cfg.FlowWorkItemID, cfg.FlowInstanceID, webhook.FlowAttributionFromEnv(os.Getenv)),
		Logf:   logf,
		Redact: profileboot.Sanitize,
	})
}

// announceStart reports the runner as starting.
func announceStart(ctl *drain.Controller) {
	boot, health := ctl.Report()
	state, since := ctl.Status()
	webhooks.AgentStateChanged(agentState(drain.Change{
		State: state, Since: since, Boot: boot, Health: health, Reason: drain.ChangeBoot, At: since,
	}, ""))
}

// stopWebhooks reports the runner as stopped and flushes the queue, bounded.
func stopWebhooks(ctl *drain.Controller, timeout time.Duration) {
	if webhooks == nil {
		return
	}
	if ctl != nil {
		state, _ := ctl.Status()
		boot, health := ctl.Report()
		reason := "shutdown"
		if asleep.Load() {
			reason = idle.Reason
		}
		webhooks.AgentStateChanged(agentState(drain.Change{
			Previous: state, State: state, Since: time.Now(), PreviousReady: boot.Ready,
			Boot: boot, Health: health, Reason: reason, At: time.Now(),
		}, "stopped"))
	}
	ctx, cancel := context.WithTimeout(context.Background(), min(2*max(timeout, time.Second), maxWebhookFlush))
	defer cancel()
	webhooks.Close(ctx)
}

// runnerState names the state of the runner: "starting" until the agent is
// ready, else the drain state.
func runnerState(s drain.State, ready bool) string {
	if s == drain.Running && !ready {
		return "starting"
	}
	return string(s)
}

// agentState maps a drain change to the agent.state_changed event; a
// non-empty state replaces the runner state (for "stopped").
func agentState(ch drain.Change, state string) webhook.State {
	if state == "" {
		state = runnerState(ch.State, ch.Boot.Ready)
	}
	s := webhook.State{
		AgentID:         currentWebhookAgentID(),
		Runtime:         webhookRuntime,
		PreviousState:   runnerState(ch.Previous, ch.PreviousReady),
		State:           state,
		Reason:          ch.Reason,
		Since:           ch.Since,
		OccurredAt:      ch.At,
		Ready:           ch.Boot.Ready,
		Healthy:         ch.Health.Healthy,
		UnhealthyReason: string(ch.Health.Reason),
		UnhealthySince:  ch.Health.Since,
		UnhealthyDetail: ch.Health.Detail,
		ProfileRevision: ch.Boot.ProfileRevision,
		AwaitingSignIn:  ch.Boot.AwaitingSignIn,
		BootError:       ch.Boot.Error,
		AdjutantVersion: adjutantVersion(),
	}
	if ch.BackgroundTasksKnown {
		n := ch.BackgroundTaskCount
		s.BackgroundTaskCount = &n
	}
	if name := webhookAgent.Load(); name != nil {
		s.AgentName = *name
	}
	return s
}

// onStateChange sends agent.state_changed for drain changes. Boot errors and
// health details hold no secrets (see drain.Boot and drain.Health).
func onStateChange(ch drain.Change) {
	webhooks.AgentStateChanged(agentState(ch, ""))
}

// emitTurnFinished sends turn.finished for a turn that just ended.
func emitTurnFinished(cfg config.Config, agentName string, dur time.Duration, status string, turnErr error) {
	usage := turnUsage.Swap(nil) // also when not sent: it is not the next turn's
	if !webhooks.Wants(webhook.EventTurnFinished) {
		return
	}
	finished := time.Now()
	t := webhook.Turn{
		AgentID:         currentWebhookAgentID(),
		AgentName:       agentName,
		Runtime:         webhookRuntime,
		Harness:         cfg.Harness(),
		Provider:        cfg.Provider,
		Account:         cfg.Account,
		Model:           cfg.Model,
		Status:          status,
		Started:         finished.Add(-dur),
		Finished:        finished,
		Tokens:          turnTokens(cfg, usage),
		AdjutantVersion: adjutantVersion(),
	}
	if s := turnSession.Load(); s != nil {
		t.SessionID, t.HarnessVersion = s.id, s.harnessVersion
		if s.model != "" {
			t.Model = s.model
		}
	}
	if status != hook.StatusOK {
		t.Error = turnErrorDetail(cfg, status, turnErr)
	}
	webhooks.TurnFinished(t)
}

// turnTokens returns the token counts reported in turn.finished, nil for none.
// Only those of grok: claude-agent-acp also reports usage with its prompt
// results, but Claude usage is counted from its transcripts.
func turnTokens(cfg config.Config, u *acpclient.PromptUsage) *webhook.Tokens {
	if u == nil || cfg.Harness() != config.HarnessGrok {
		return nil
	}
	return &webhook.Tokens{
		Input:       u.Input,
		Output:      u.Output,
		Total:       u.Total,
		CachedInput: u.CachedRead,
		Reasoning:   u.Reasoning,
	}
}

func turnErrorDetail(cfg config.Config, status string, err error) string {
	if err == nil {
		return status
	}
	if errors.Is(err, context.Canceled) && status == hook.StatusCancelled {
		return status
	}
	return healthDetail(cfg, err)
}

func setWebhookAgent(name string) { webhookAgent.Store(&name) }

// setWebhookAgentID records the agent ID of a provisioning response.
func setWebhookAgentID(id string) {
	id = strings.TrimSpace(id)
	webhookAgentID.Store(&id)
}

func currentWebhookAgentID() string {
	if id := webhookAgentID.Load(); id != nil {
		return *id
	}
	return ""
}
