// SPDX-License-Identifier: Apache-2.0

package main

import (
	"log"
	"time"

	"github.com/Work-Fort/Adjutant/native/internal/config"
	"github.com/Work-Fort/Adjutant/native/internal/worker"
	"github.com/Work-Fort/Adjutant/native/internal/wrapup"
)

// itemTimeout is the time limit of a worker that starts at start with item:
// timeout (ADJUTANT_WORKER_TIMEOUT, 0: unlimited), or less if the item's
// time_budget is shorter. due_at does not change it.
func itemTimeout(timeout time.Duration, item worker.WorkItem, start time.Time, logf func(string, ...any)) time.Duration {
	deadline, ignored := item.Deadline(start)
	for _, why := range ignored {
		logf("work item %s: ignoring its %s", item.ID, why)
	}
	limit := wrapup.Limit(timeout, start, deadline)
	if limit != timeout {
		logf("work item %s has a time budget until %s: the worker timeout is %s instead of %s", item.ID, deadline.UTC().Format(time.RFC3339), limit.Round(time.Second), wrapup.LimitText(timeout))
	}
	return limit
}

// turnBudget bounds each turn of a persistent agent (cfg.TurnBudget): the
// warning comes before the next model call once it is due (setNotice), and at
// the budget the turn is stopped and the agent gets a last turn of
// cfg.TurnWrapup.
func turnBudget(cfg config.Config, setNotice func(func(int) string)) wrapup.TurnBudget {
	return wrapup.TurnBudget{
		Limit:  cfg.TurnBudget,
		Wrapup: cfg.TurnWrapup,
		// The loop ends a turn whose time is up with whatever error the model
		// call or tool had; Run only asks after the budget's own deadline.
		Clean: func(error) bool { return true },
		Inject: func(take func() string) {
			if take == nil {
				setNotice(nil)
				return
			}
			setNotice(func(int) string { return take() })
		},
		Logf: func(format string, args ...any) {
			log.Printf("adjutant-native: "+format, args...)
		},
	}
}
