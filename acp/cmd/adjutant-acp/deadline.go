// SPDX-License-Identifier: Apache-2.0

package main

import (
	"errors"
	"log"
	"time"

	"github.com/Work-Fort/Adjutant/acp/internal/acpclient"
	"github.com/Work-Fort/Adjutant/acp/internal/config"
	"github.com/Work-Fort/Adjutant/acp/internal/worker"
	"github.com/Work-Fort/Adjutant/acp/internal/wrapup"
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

// turnBudget bounds each turn of a persistent agent (cfg.TurnBudget): when the
// warning is due, the turn is stopped cleanly and the session is prompted
// again with it; at the budget the agent gets a last turn of cfg.TurnWrapup.
func turnBudget(cfg config.Config) wrapup.TurnBudget {
	return wrapup.TurnBudget{
		Limit:  cfg.TurnBudget,
		Wrapup: cfg.TurnWrapup,
		Clean:  func(err error) bool { return errors.Is(err, acpclient.ErrPromptCancelled) },
		Logf: func(format string, args ...any) {
			log.Printf("adjutant-acp: "+format, args...)
		},
	}
}
