// SPDX-License-Identifier: Apache-2.0

package wrapup

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

var errStopped = errors.New("stopped cleanly")

// agent is a fake session: each prompt takes the time in takes (in order; the
// last one repeats), and a stopped prompt ends with errStopped.
type agent struct {
	takes   []time.Duration
	prompts []string
	at      []time.Duration
	start   time.Time
}

func (a *agent) prompt(ctx context.Context, text string) error {
	a.prompts = append(a.prompts, text)
	a.at = append(a.at, time.Since(a.start))
	take := a.takes[min(len(a.prompts), len(a.takes))-1]
	select {
	case <-time.After(take):
		return nil
	case <-ctx.Done():
		return errStopped
	}
}

func clean(err error) bool { return errors.Is(err, errStopped) }

func TestTurnBudgetOff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := &agent{takes: []time.Duration{time.Hour}, start: time.Now()}
		if err := (TurnBudget{Clean: clean}).Run(t.Context(), "go", a.prompt); err != nil {
			t.Fatal(err)
		}
		if len(a.prompts) != 1 {
			t.Fatalf("prompts %q", a.prompts)
		}
	})
}

func TestTurnBudgetWithinBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := &agent{takes: []time.Duration{time.Minute}, start: time.Now()}
		if err := (TurnBudget{Limit: 10 * time.Minute, Wrapup: time.Minute, Clean: clean}).Run(t.Context(), "go", a.prompt); err != nil {
			t.Fatal(err)
		}
		if len(a.prompts) != 1 {
			t.Fatalf("prompts %q", a.prompts)
		}
	})
}

// Without Inject the turn is stopped at the warning, the agent is prompted
// with it, stopped at the limit and given the last turn.
func TestTurnBudgetStopsToWarnThenWrapsUp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		a := &agent{takes: []time.Duration{time.Hour}, start: start}
		err := (TurnBudget{Limit: 10 * time.Minute, Wrapup: time.Minute, Clean: clean}).Run(t.Context(), "go", a.prompt)
		if err != nil {
			t.Fatalf("a turn the budget stopped is no error: %v", err)
		}
		if len(a.prompts) != 3 || a.prompts[0] != "go" || a.prompts[2] != TurnWrapupPrompt {
			t.Fatalf("prompts %q", a.prompts)
		}
		end := start.Add(10 * time.Minute).UTC().Format(time.RFC3339)
		if want := "About 2 minutes left of this turn's budget; the turn is stopped at " + end + "."; !strings.HasPrefix(a.prompts[1], want) {
			t.Fatalf("warning %q, want prefix %q", a.prompts[1], want)
		}
		if a.at[1] != 8*time.Minute || a.at[2] != 10*time.Minute {
			t.Fatalf("prompted at %v", a.at)
		}
		if got := time.Since(start); got != 11*time.Minute {
			t.Fatalf("took %v, want the budget and the last turn", got)
		}
	})
}

func TestTurnBudgetWarnedTurnEndsInTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := &agent{takes: []time.Duration{time.Hour, time.Minute}, start: time.Now()}
		if err := (TurnBudget{Limit: 10 * time.Minute, Wrapup: time.Minute, Clean: clean}).Run(t.Context(), "go", a.prompt); err != nil {
			t.Fatal(err)
		}
		if len(a.prompts) != 2 {
			t.Fatalf("no last turn when the warned turn ends: %q", a.prompts)
		}
	})
}

func TestTurnBudgetNoWrapup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := &agent{takes: []time.Duration{time.Hour}, start: time.Now()}
		if err := (TurnBudget{Limit: 10 * time.Minute, Clean: clean}).Run(t.Context(), "go", a.prompt); err != nil {
			t.Fatal(err)
		}
		if len(a.prompts) != 2 {
			t.Fatalf("prompts %q", a.prompts)
		}
	})
}

// With Inject the running turn takes the warning and is stopped only at the
// limit.
func TestTurnBudgetInject(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var take func() string
		var warnings []string
		a := &agent{start: time.Now()}
		prompt := func(ctx context.Context, text string) error {
			a.prompts = append(a.prompts, text)
			for {
				if take != nil {
					if w := take(); w != "" {
						warnings = append(warnings, w)
					}
				}
				select {
				case <-time.After(time.Minute):
				case <-ctx.Done():
					return errStopped
				}
			}
		}
		b := TurnBudget{Limit: 10 * time.Minute, Wrapup: time.Minute, Clean: clean, Inject: func(f func() string) { take = f }}
		if err := b.Run(t.Context(), "go", prompt); err != nil {
			t.Fatal(err)
		}
		if len(a.prompts) != 2 || a.prompts[1] != TurnWrapupPrompt {
			t.Fatalf("prompts %q", a.prompts)
		}
		if len(warnings) != 1 || !strings.HasPrefix(warnings[0], "About 2 minutes left of this turn's budget") {
			t.Fatalf("warnings %q", warnings)
		}
		if take != nil {
			t.Fatal("Inject was not reset")
		}
	})
}

// A stop that is not clean, or one by the caller, is the turn's error.
func TestTurnBudgetErrors(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := &agent{takes: []time.Duration{time.Hour}, start: time.Now()}
		b := TurnBudget{Limit: 10 * time.Minute, Wrapup: time.Minute, Clean: func(error) bool { return false }}
		if err := b.Run(t.Context(), "go", a.prompt); !errors.Is(err, errStopped) || len(a.prompts) != 1 {
			t.Fatalf("err %v, prompts %q", err, a.prompts)
		}

		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		a = &agent{takes: []time.Duration{time.Hour}, start: time.Now()}
		b.Clean = clean
		if err := b.Run(ctx, "go", a.prompt); !errors.Is(err, errStopped) || len(a.prompts) != 1 {
			t.Fatalf("caller's stop: err %v, prompts %q", err, a.prompts)
		}
	})
}
