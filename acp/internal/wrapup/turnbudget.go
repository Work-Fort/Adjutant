// SPDX-License-Identifier: Apache-2.0

package wrapup

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sync"
	"time"
)

// TurnBudgetEnv is the variable with the turn budget of a persistent agent
// (0: none). A Hive profile's settings.turn_budget wins over it.
const TurnBudgetEnv = "ADJUTANT_TURN_BUDGET"

// TurnWrapupEnv is the variable with the time of the last turn after the turn
// budget; 0 gives no last turn.
const TurnWrapupEnv = "ADJUTANT_TURN_WRAPUP"

// DefaultTurnWrapup is the default of TurnWrapupEnv.
const DefaultTurnWrapup = 3 * time.Minute

// TurnWrapupPrompt is the last turn after the turn budget.
const TurnWrapupPrompt = "Turn budget reached. Stop the work of this turn now: save what you have (commit and push work in progress), post a short status where it is due, and end the turn. Go on in a later turn."

// TurnWarning is what a persistent agent is told when left is what remains of
// its turn budget, which ends at end.
func TurnWarning(left time.Duration, end time.Time) string {
	n := max(1, int(math.Round(left.Minutes())))
	unit := "minutes"
	if n == 1 {
		unit = "minute"
	}
	return fmt.Sprintf("About %d %s left of this turn's budget; the turn is stopped at %s. Finish what you are doing, save your work, post your status and end the turn.", n, unit, end.UTC().Format(time.RFC3339))
}

// TurnBudget bounds one turn of a persistent agent: it is warned at WarnShare
// of Limit, and stopped at Limit; then it has one last turn of at most Wrapup.
type TurnBudget struct {
	Limit  time.Duration // 0: no budget
	Wrapup time.Duration // 0: no last turn
	// Clean tells whether a prompt that was stopped ended cleanly, so that the
	// session can be prompted again. It must be set.
	Clean func(error) bool
	// Inject, if set, gives the warning to the running turn: Run calls it with
	// a function that returns the warning once, as soon as it is due, and with
	// nil at the end. Without it, the turn is stopped when the warning is due,
	// and the session is prompted again with it.
	Inject func(take func() string)
	Logf   func(string, ...any)
	Now    func() time.Time // the clock, time.Now if nil
}

// Run runs a turn, with text, within the budget. prompt runs one prompt of the
// session; Run calls it again with the warning or the last turn. A turn that the
// budget stopped is not an error: its last prompt, if it was stopped as well,
// gives nil. Any other error is the one of the last prompt.
func (b TurnBudget) Run(ctx context.Context, text string, prompt func(ctx context.Context, text string) error) error {
	if b.Limit <= 0 {
		return prompt(ctx, text)
	}
	now := b.Now
	if now == nil {
		now = time.Now
	}
	logf := b.Logf
	if logf == nil {
		logf = func(string, ...any) {}
	}
	start := now()
	end := start.Add(b.Limit)
	warnAt := start.Add(time.Duration(float64(b.Limit) * WarnShare))
	limitCtx, cancel := context.WithDeadline(ctx, end)
	defer cancel()
	// stopped tells whether the budget, through c, stopped a prompt cleanly.
	stopped := func(c context.Context, err error) bool {
		return err != nil && ctx.Err() == nil && errors.Is(c.Err(), context.DeadlineExceeded) && b.Clean(err)
	}

	var err error
	if b.Inject != nil {
		var mu sync.Mutex
		sent := false
		b.Inject(func() string {
			mu.Lock()
			defer mu.Unlock()
			t := now()
			if sent || t.Before(warnAt) {
				return ""
			}
			sent = true
			logf("80%% of the turn budget (%s) passed; warning the agent", b.Limit)
			return TurnWarning(end.Sub(t), end)
		})
		err = prompt(limitCtx, text)
		b.Inject(nil)
	} else {
		warnCtx, cancelWarn := context.WithDeadline(limitCtx, warnAt)
		err = prompt(warnCtx, text)
		cancelWarn()
		if stopped(warnCtx, err) && limitCtx.Err() == nil {
			logf("80%% of the turn budget (%s) passed; stopping the turn to warn the agent", b.Limit)
			err = prompt(limitCtx, TurnWarning(end.Sub(now()), end))
		}
	}
	if !stopped(limitCtx, err) {
		return err
	}
	if b.Wrapup <= 0 {
		logf("turn budget (%s) reached; the turn was stopped", b.Limit)
		return nil
	}
	logf("turn budget (%s) reached; giving the agent a last turn of at most %s to wrap up", b.Limit, b.Wrapup)
	wrapCtx, cancelWrap := context.WithTimeout(ctx, b.Wrapup)
	defer cancelWrap()
	err = prompt(wrapCtx, TurnWrapupPrompt)
	if stopped(wrapCtx, err) {
		logf("the last turn after the turn budget did not end by itself; it was stopped")
		return nil
	}
	return err
}
