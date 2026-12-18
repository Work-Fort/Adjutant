// SPDX-License-Identifier: Apache-2.0

package drain

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

type changes struct {
	mu  sync.Mutex
	got []Change
}

func (c *changes) add(ch Change) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.got = append(c.got, ch)
}

func (c *changes) summary() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var parts []string
	for _, ch := range c.got {
		parts = append(parts, fmt.Sprintf("%s:%s->%s ready=%v healthy=%v %s", ch.Reason, ch.Previous, ch.State, ch.Boot.Ready, ch.Health.Healthy, ch.Health.Reason))
	}
	return strings.Join(parts, "\n")
}

func TestOnChange(t *testing.T) {
	var got changes
	c := NewController(Options{IdleTimeout: 50 * time.Millisecond, OnChange: got.add})

	c.SetBoot(Boot{AwaitingSignIn: true})
	c.SetBoot(Boot{AwaitingSignIn: true}) // no change
	c.SetBoot(Boot{ProfileRevision: 3, Ready: true})
	c.PromptFailed(ReasonPromptFailed, "one") // healthy until 3 in a row: no change
	c.PromptFailed(ReasonPromptFailed, "two")
	c.PromptFailed(ReasonPromptFailed, "three")
	c.PromptFailed(ReasonPromptFailed, "four") // only the detail changes
	c.TurnCompleted()
	c.TurnCompleted() // no change
	c.Request()
	c.Request() // idempotent
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go c.Hold(ctx, func() error { return nil })
	waitState(t, c, Drained)
	waitState(t, c, Running) // idle timeout
	c.Request()
	c.Cancel()
	c.StartFailed(ReasonStartFailed, "agent exited")

	want := strings.Join([]string{
		"boot:running->running ready=false healthy=false sign_in",
		"boot:running->running ready=true healthy=true ",
		"health_changed:running->running ready=true healthy=false prompt_failed",
		"health_changed:running->running ready=true healthy=true ",
		"drain_requested:running->draining ready=true healthy=true ",
		"drained:draining->drained ready=true healthy=true ",
		"idle_timeout:drained->running ready=true healthy=true ",
		"drain_requested:running->draining ready=true healthy=true ",
		"drain_cancelled:draining->running ready=true healthy=true ",
		"health_changed:running->running ready=true healthy=false start_failed",
	}, "\n")
	if s := got.summary(); s != want {
		t.Errorf("changes:\n%s\nwant:\n%s", s, want)
	}
	got.mu.Lock()
	defer got.mu.Unlock()
	if ch := got.got[1]; ch.Boot.ProfileRevision != 3 || ch.PreviousReady || ch.At.IsZero() || ch.Since.IsZero() {
		t.Errorf("change %+v", ch)
	}
}
