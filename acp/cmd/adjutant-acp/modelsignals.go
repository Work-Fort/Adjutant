// SPDX-License-Identifier: Apache-2.0

package main

import (
	"errors"
	"log"

	"github.com/Work-Fort/Adjutant/acp/internal/acpclient"
	"github.com/Work-Fort/Adjutant/acp/internal/modelwatch"
	"github.com/Work-Fort/Adjutant/acp/internal/workrecord"
)

// newModelWatcher returns the watcher of provider refusals and model changes
// of the main session. Each transition is logged once and, for a worker, kept
// for the facts of the hand-in report. It only reports: nothing is retried,
// rerouted or selected because of an event.
func newModelWatcher(record *workrecord.Recorder) *modelwatch.Watcher {
	return modelwatch.New(func(e modelwatch.Event) {
		line := e.String()
		log.Printf("adjutant-acp: %s", line)
		record.ModelEvent(line)
	})
}

// modelSessionStarted tells w about a new session of c, after session/new and
// the selection of requested ("" when the runner selects none).
func modelSessionStarted(w *modelwatch.Watcher, c *acpclient.Client, sid, requested string) {
	_, model, reported := c.ModelIdentity()
	if !reported {
		model = ""
	}
	w.SessionStarted(sid, requested, model)
	c.SetModelSignalFunc(w.Observed)
}

// modelSelected tells w about an operator selection the live session took.
func modelSelected(w *modelwatch.Watcher, c *acpclient.Client, requested string) {
	_, model, reported := c.ModelIdentity()
	if !reported {
		model = ""
	}
	w.Selected(requested, model)
}

// modelTurnEnded tells w how a prompted turn of c ended.
func modelTurnEnded(w *modelwatch.Watcher, c *acpclient.Client, err error) {
	switch {
	case err == nil, errors.Is(err, acpclient.ErrStoppedEarly):
		w.TurnEnded(c.StopReason())
	default:
		w.CallFailed(acpclient.ErrorKind(err))
	}
}
