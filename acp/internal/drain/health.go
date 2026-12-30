// SPDX-License-Identifier: Apache-2.0

package drain

import (
	"errors"
	"time"
)

// Reason says why an agent is unhealthy.
type Reason string

const (
	// ReasonStarting is the time before the first result of starting the agent.
	ReasonStarting Reason = "starting"
	// ReasonStartFailed means the agent, or a later session, did not start.
	ReasonStartFailed Reason = "start_failed"
	// ReasonSignIn means the provider refused the agent's credentials, or the
	// runner waits for them before the first start.
	ReasonSignIn Reason = "sign_in"
	// ReasonProviderLimit means a rate limit, a used-up quota or an overload.
	ReasonProviderLimit Reason = "provider_limit"
	// ReasonPromptFailed means prompts fail for any other reason.
	ReasonPromptFailed Reason = "prompt_failed"
	// ReasonWatchStalled means the runner's Sharkfin watch loop has failed
	// for longer than its threshold, so no messages reach the agent, or that
	// its state file cannot be saved.
	ReasonWatchStalled Reason = "watch_stalled"
	// ReasonCronFailed means schedules do not reach the agent: a firing was
	// not saved, the schedules could not be loaded, the local timer is stuck,
	// or (with FLOW_URL) the Flow wake stream is down or a wake was not saved.
	ReasonCronFailed Reason = "cron_failed"
)

// conditionOrder lists the runner conditions in the order they are reported
// when more than one is set. The agent's own health always comes first.
var conditionOrder = []Reason{ReasonWatchStalled, ReasonCronFailed}

// condition is a runner problem outside the agent session (see SetCondition).
type condition struct {
	since  time.Time
	detail string
}

// ErrNoSignIn marks an agent that cannot start because its sign-in files are
// not there yet.
var ErrNoSignIn = errors.New("no credentials")

// awaitingSignInDetail is the health detail while the runner waits for sign-in
// files before the first start.
const awaitingSignInDetail = "waiting for the sign-in file"

// maxPromptFailures is how many prompts in a row must fail before the agent is
// unhealthy. A sign-in failure counts at once.
const maxPromptFailures = 3

// Health tells whether the agent gets work done. It is only reported: nothing
// in the runner depends on it, and it never changes Boot.
type Health struct {
	Healthy bool   `json:"healthy"`
	Reason  Reason `json:"unhealthy_reason,omitempty"`
	// Since is when the agent became unhealthy. Further failures keep it.
	Since time.Time `json:"unhealthy_since,omitzero"`
	// Detail describes the latest failure. It holds no secrets.
	Detail string `json:"unhealthy_detail,omitempty"`
}

// Report returns the last boot result and the health that belongs to it.
func (c *Controller) Report() (Boot, Health) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.boot, c.healthLocked()
}

// healthLocked returns the reported health: the agent's own health if it is
// unhealthy, else the first runner condition that is set, else healthy.
func (c *Controller) healthLocked() Health {
	if !c.health.Healthy {
		return c.health
	}
	for _, reason := range conditionOrder {
		if cond, ok := c.conditions[reason]; ok {
			return Health{Reason: reason, Since: cond.since, Detail: cond.detail}
		}
	}
	return c.health
}

// SetCondition records a runner problem outside the agent session, such as
// ReasonWatchStalled or ReasonCronFailed. It is reported while the agent is
// otherwise healthy, and it stays until ClearCondition: a completed turn does
// not clear it. Setting it again keeps its time and updates the detail.
// detail must hold no secrets.
func (c *Controller) SetCondition(reason Reason, detail string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	prev := c.snapLocked()
	cond, ok := c.conditions[reason]
	if !ok {
		cond.since = time.Now()
	}
	cond.detail = detail
	if c.conditions == nil {
		c.conditions = map[Reason]condition{}
	}
	c.conditions[reason] = cond
	c.notifyLocked(prev, ChangeHealth)
}

// ClearCondition removes a condition set by SetCondition. It does nothing if
// the condition is not set.
func (c *Controller) ClearCondition(reason Reason) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.conditions[reason]; !ok {
		return
	}
	prev := c.snapLocked()
	delete(c.conditions, reason)
	c.notifyLocked(prev, ChangeHealth)
}

// StartFailed records that a session did not start. detail must hold no secrets.
func (c *Controller) StartFailed(reason Reason, detail string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	prev := c.snapLocked()
	c.unhealthyLocked(reason, detail)
	c.trackStartLocked(reason == ReasonStartFailed)
	c.notifyLocked(prev, ChangeHealth)
}

// StartFailingSince returns since when every attempt to start the agent has
// failed with ReasonStartFailed. Missing sign-in files do not count, and a
// drain, which pauses the attempts, starts the time again. It never blocks.
func (c *Controller) StartFailingSince() (time.Time, bool) {
	if since := c.startFailingSince.Load(); since != nil {
		return *since, true
	}
	return time.Time{}, false
}

// trackStartLocked records whether the last attempt to start the agent failed.
func (c *Controller) trackStartLocked(failing bool) {
	c.startFailing = failing
	switch {
	case !failing || c.state != Running:
		c.startFailingSince.Store(nil)
	case c.startFailingSince.Load() == nil:
		now := time.Now()
		c.startFailingSince.Store(&now)
	}
}

// PromptFailed records a failed prompt. Do not call it for a turn that was
// cancelled. detail must hold no secrets.
func (c *Controller) PromptFailed(reason Reason, detail string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	prev := c.snapLocked()
	c.promptFailures++
	if !c.health.Healthy || reason == ReasonSignIn || c.promptFailures >= maxPromptFailures {
		c.unhealthyLocked(reason, detail)
	}
	c.notifyLocked(prev, ChangeHealth)
}

// TurnCompleted records a completed turn, which makes a ready agent healthy.
func (c *Controller) TurnCompleted() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.boot.Ready {
		prev := c.snapLocked()
		c.healthyLocked()
		c.notifyLocked(prev, ChangeHealth)
	}
}

// bootChangedLocked updates the health after a new boot result. The first
// successful start makes the agent healthy; that of a later session does not.
func (c *Controller) bootChangedLocked(wasReady bool) {
	failing := false
	switch b := c.boot; {
	case b.Ready && !wasReady:
		c.healthyLocked()
	case b.Ready:
	case b.Error != "":
		reason := b.Reason
		if reason == "" {
			reason = ReasonStartFailed
		}
		c.unhealthyLocked(reason, b.Error)
		failing = reason == ReasonStartFailed && !b.AwaitingSignIn
	case b.AwaitingSignIn:
		c.unhealthyLocked(ReasonSignIn, awaitingSignInDetail)
	default:
		c.unhealthyLocked(ReasonStarting, "")
	}
	c.trackStartLocked(failing)
}

func (c *Controller) healthyLocked() {
	c.health = Health{Healthy: true}
	c.promptFailures = 0
}

func (c *Controller) unhealthyLocked(reason Reason, detail string) {
	since := c.health.Since
	if c.health.Healthy {
		since = time.Now()
	}
	c.health = Health{Reason: reason, Since: since, Detail: detail}
}
