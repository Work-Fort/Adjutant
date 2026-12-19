// SPDX-License-Identifier: Apache-2.0

package drain

import (
	"testing"
	"time"
)

func requireHealth(t *testing.T, c *Controller, reason Reason, detail string) Health {
	t.Helper()
	_, h := c.Report()
	if h.Healthy != (reason == "") || h.Reason != reason || h.Detail != detail || h.Since.IsZero() != h.Healthy {
		t.Fatalf("health %+v, want reason %q, detail %q", h, reason, detail)
	}
	return h
}

func TestHealthOfFirstStart(t *testing.T) {
	c := NewController(Options{})
	since := requireHealth(t, c, ReasonStarting, "").Since
	c.SetBoot(Boot{}) // no result yet
	requireHealth(t, c, ReasonStarting, "")
	c.SetBoot(Boot{Error: "no folder"})
	requireHealth(t, c, ReasonStartFailed, "no folder")
	c.SetBoot(Boot{Error: "log in", Reason: ReasonSignIn})
	requireHealth(t, c, ReasonSignIn, "log in")
	c.TurnCompleted() // cannot happen; must not hide that ready is false
	if h := requireHealth(t, c, ReasonSignIn, "log in"); !h.Since.Equal(since) {
		t.Errorf("since moved from %s to %s", since, h.Since)
	}
	c.SetBoot(Boot{Ready: true}) // enough after a first start that failed
	requireHealth(t, c, "", "")
}

func TestHealthOfPrompts(t *testing.T) {
	boot := Boot{ProfileRevision: 7, Ready: true}
	c := NewController(Options{})
	c.SetBoot(boot)

	// Three in a row, not in total. The reason is that of the latest failure.
	c.PromptFailed(ReasonPromptFailed, "a")
	c.PromptFailed(ReasonProviderLimit, "b")
	requireHealth(t, c, "", "")
	c.TurnCompleted()
	c.PromptFailed(ReasonPromptFailed, "a")
	c.SetBoot(boot) // a new session does not restart the count
	c.PromptFailed(ReasonPromptFailed, "b")
	requireHealth(t, c, "", "")
	c.PromptFailed(ReasonProviderLimit, "c")
	since := requireHealth(t, c, ReasonProviderLimit, "c").Since

	time.Sleep(time.Millisecond)
	c.PromptFailed(ReasonPromptFailed, "d")
	c.StartFailed(ReasonStartFailed, "e")
	c.SetBoot(boot) // a new session alone is not enough
	if h := requireHealth(t, c, ReasonStartFailed, "e"); !h.Since.Equal(since) {
		t.Errorf("since moved from %s to %s", since, h.Since)
	}
	if got, _ := c.Report(); got != boot || c.Boot() != boot {
		t.Errorf("boot %+v, want %+v", got, boot)
	}
	c.TurnCompleted()
	requireHealth(t, c, "", "")

	c.PromptFailed(ReasonSignIn, "f") // at once
	if h := requireHealth(t, c, ReasonSignIn, "f"); !h.Since.After(since) {
		t.Errorf("since %s is from the earlier failure", h.Since)
	}
	c.TurnCompleted()
	c.StartFailed(ReasonStartFailed, "g") // at once
	requireHealth(t, c, ReasonStartFailed, "g")
	if s, _ := c.Status(); s != Running {
		t.Errorf("state %s", s)
	}
}

func TestHealthConditions(t *testing.T) {
	var changes []Change
	c := NewController(Options{OnChange: func(ch Change) { changes = append(changes, ch) }})
	c.SetCondition(ReasonWatchStalled, "watch down")
	requireHealth(t, c, ReasonStarting, "") // the agent's own health comes first
	c.SetBoot(Boot{Ready: true})
	since := requireHealth(t, c, ReasonWatchStalled, "watch down").Since
	c.TurnCompleted() // does not clear a runner condition
	c.SetCondition(ReasonWatchStalled, "still down")
	if h := requireHealth(t, c, ReasonWatchStalled, "still down"); !h.Since.Equal(since) {
		t.Errorf("since moved from %s to %s", since, h.Since)
	}
	c.SetCondition(ReasonCronFailed, "save failed")
	requireHealth(t, c, ReasonWatchStalled, "still down")
	c.PromptFailed(ReasonSignIn, "log in")
	requireHealth(t, c, ReasonSignIn, "log in")
	c.TurnCompleted()
	requireHealth(t, c, ReasonWatchStalled, "still down")
	c.ClearCondition(ReasonWatchStalled)
	requireHealth(t, c, ReasonCronFailed, "save failed")
	c.ClearCondition(ReasonCronFailed)
	c.ClearCondition(ReasonCronFailed) // no-op
	requireHealth(t, c, "", "")

	var got []Reason
	for _, ch := range changes {
		got = append(got, ch.Health.Reason)
	}
	// The ready boot reports the condition at once.
	want := []Reason{ReasonWatchStalled, ReasonSignIn, ReasonWatchStalled, ReasonCronFailed, ""}
	if len(got) != len(want) {
		t.Fatalf("health changes %q, want %q", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("health changes %q, want %q", got, want)
		}
	}
}
