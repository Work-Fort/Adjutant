// SPDX-License-Identifier: Apache-2.0

package worker

import (
	"fmt"
	"regexp"
	"strings"
)

// The variables with which a Flow instance describes its template to a worker.
const (
	WorkingStepEnv = "FLOW_WORKING_STEP"
	HandInEnv      = "FLOW_HAND_IN_TRANSITION"
	OutputEnv      = "FLOW_WORKER_OUTPUT"
)

// The dual-forge SDLC template, which applies if no variable is set.
const (
	defaultWorkingStep = "stp_df_in_progress"
	defaultHandIn      = "trn_df_review"
	defaultRework      = "trn_df_rework"
)

// Template is what a worker has to know about the Flow template of its item.
// The zero value is the dual-forge SDLC template.
type Template struct {
	// WorkingStep is the step in which the worker does its work.
	WorkingStep string
	// HandIn is the transition that hands the item in.
	HandIn string
	// NoGit means that the result is not delivered with git: there is no
	// repository for the item.
	NoGit bool
}

var flowID = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// LoadTemplate reads the template from the environment. Unset and blank
// variables give the values of the dual-forge SDLC template.
func LoadTemplate(getenv func(string) string) (Template, error) {
	step := strings.TrimSpace(getenv(WorkingStepEnv))
	handIn := strings.TrimSpace(getenv(HandInEnv))
	output := strings.TrimSpace(getenv(OutputEnv))
	for _, v := range []struct{ name, value string }{{WorkingStepEnv, step}, {HandInEnv, handIn}} {
		if v.value != "" && !flowID.MatchString(v.value) {
			return Template{}, fmt.Errorf("%s=%q may only have letters, digits, _ and -", v.name, v.value)
		}
	}
	switch output {
	case "", "git", "none":
	default:
		return Template{}, fmt.Errorf("%s must be git or none, got %q", OutputEnv, output)
	}
	if output == "none" && handIn == "" {
		return Template{}, fmt.Errorf("%s=none requires %s", OutputEnv, HandInEnv)
	}
	t := Template{WorkingStep: step, HandIn: handIn, NoGit: output == "none"}
	return t.withDefaults(), nil
}

func (t Template) withDefaults() Template {
	if t.WorkingStep == "" {
		t.WorkingStep = defaultWorkingStep
	}
	if t.HandIn == "" {
		t.HandIn = defaultHandIn
	}
	return t
}

// HandInTransition reads only the hand-in transition, for a process that the
// runner gave HandInEnviron.
func HandInTransition(getenv func(string) string) string {
	return Template{HandIn: strings.TrimSpace(getenv(HandInEnv))}.withDefaults().HandIn
}

// HandInEnviron is what processes that look for the hand-in by themselves (the
// Bash guard hook) need in their environment; nothing for the default.
func (t Template) HandInEnviron() []string {
	if t = t.withDefaults(); t.HandIn == defaultHandIn {
		return nil
	}
	return []string{HandInEnv + "=" + t.HandIn}
}

// HandedIn reports whether an item that was at step start when the worker
// began, and is at step now, has left the worker's hands.
func (t Template) HandedIn(start, now string) bool {
	return now != "" && now != start && now != t.withDefaults().WorkingStep
}

// sentBack tells whether the item came back after a hand-in. shown is the part
// of history that the prompt has.
func (t Template) sentBack(history, shown []Transition) bool {
	t = t.withDefaults()
	if t.HandIn == defaultHandIn {
		for _, h := range shown {
			if h.TransitionID == defaultRework {
				return true
			}
		}
		return false
	}
	handedIn := false
	for _, h := range history {
		if handedIn && h.ToStepID == t.WorkingStep {
			return true
		}
		handedIn = handedIn || h.TransitionID == t.HandIn
	}
	return false
}
