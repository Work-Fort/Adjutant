// SPDX-License-Identifier: Apache-2.0

// Package modelwatch reports provider refusals and model changes of the main
// ACP session, for operators only. It changes nothing: it never retries,
// reroutes, or selects a model, and Flow owns any future placement decision.
//
// It classifies only typed protocol signals (selection acknowledgements,
// config_option_update of the main session, the stopReason of a turn, the
// errorKind of an error). It never reads the agent's prose, and a model that
// differs from the requested one is reported as a change, never as a reason
// for it.
//
// An Event holds only allowlisted model IDs (anything else is "unknown"), its
// category, a timestamp and a correlation (session ID and turn number): no
// payload, prompt, output, credential or free-text reason.
package modelwatch

import (
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"
)

// Category is what kind of transition an Event reports.
type Category string

const (
	// Refusal is an explicit provider refusal (stopReason "refusal") with
	// no model change announced.
	Refusal Category = "provider_refusal"
	// Fallback is a model change the provider or CLI announced as a
	// fallback by a typed signal.
	Fallback Category = "provider_fallback"
	// Changed is a main-session model that differs from the requested one
	// without an operator selection or an announced fallback.
	Changed Category = "model_changed"
	// Restored is the main session back on the requested model after a
	// Changed or Fallback.
	Restored Category = "model_restored"
	// Unavailable is a model the agent refused to select or run because it
	// does not know it or cannot use it (errorKind model_not_found).
	Unavailable Category = "model_unavailable"
)

// Unknown stands for a model ID that was not reported or is not allowlisted.
const Unknown = "unknown"

// Event is one reported transition.
type Event struct {
	Category  Category
	Requested string // allowlisted model ID or Unknown
	Observed  string // allowlisted model ID or Unknown
	At        time.Time
	Session   string // ACP session ID if it looks like one, else ""
	Turn      int    // turns prompted or followed in this session; 0 = before the first
}

// String is the one-line form for the log and the hand-in report.
func (e Event) String() string {
	s := fmt.Sprintf("model event %s: requested=%s observed=%s at=%s", e.Category, e.Requested, e.Observed, e.At.UTC().Format(time.RFC3339))
	if e.Session != "" {
		s += " session=" + e.Session
	}
	return s + fmt.Sprintf(" turn=%d", e.Turn)
}

// Error kinds of claude-agent-acp (data.errorKind) that this package reads.
// Quota and overload kinds (rate_limit, overloaded, billing_error) are left
// to the health report on purpose: they are not policy refusals.
const kindModelNotFound = "model_not_found"

// StopRefusal is the ACP stopReason of a turn the model refused.
const StopRefusal = "refusal"

// Watcher follows one runner's main session. Its methods are safe for
// concurrent use; the methods of a nil Watcher do nothing.
type Watcher struct {
	mu       sync.Mutex
	emit     func(Event)
	now      func() time.Time
	session  string
	turn     int
	request  string // allowlisted requested model, or Unknown
	baseline string // what the requested model resolved to; "" = not yet known
	observed string // last observed main-session model; "" = none
	off      bool   // the main session is off the baseline
	refused  bool   // a refusal was reported and no turn completed since
	// unavailable tells that model_not_found was reported and no model was
	// observed since.
	unavailable bool
}

// New returns a Watcher that calls emit once per transition. emit runs with
// the Watcher's lock held: it must be quick and must not call the Watcher.
func New(emit func(Event)) *Watcher {
	return &Watcher{emit: emit, now: time.Now, request: Unknown}
}

// SetClock replaces time.Now, for tests.
func (w *Watcher) SetClock(now func() time.Time) {
	if w == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.now = now
}

// SessionStarted starts a new main session: requested is the operator's
// configured model ("" if none), observed what the agent reported after
// session/new and any selection ("" if nothing). A mismatch between a
// versioned request and a versioned acknowledgement is reported as Changed.
func (w *Watcher) SessionStarted(session, requested, observed string) {
	if w == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.session, w.turn, w.request = sessionID(session), 0, ID(requested)
	w.baseline, w.observed, w.off, w.refused, w.unavailable = "", "", false, false, false
	w.observe(observed, false)
}

// Selected is an operator selection acknowledged by the agent: a new request,
// never a change. observed is the acknowledged model ("" if not reported).
func (w *Watcher) Selected(requested, observed string) {
	if w == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.request, w.baseline, w.observed, w.off, w.unavailable = ID(requested), "", "", false, false
	w.observe(observed, false)
}

// TurnStarted counts a prompted or self-started turn, for correlation.
func (w *Watcher) TurnStarted() {
	if w == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.turn++
}

// Observed is a main-session model update (config_option_update). Updates of
// subagents must not be passed: they run on models of their own. An empty
// model is no evidence and changes nothing.
func (w *Watcher) Observed(model string) {
	if w == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.observe(model, false)
}

// FallbackAnnounced is a typed fallback signal of the agent naming the model
// it now uses. from is the model it left ("" if not named).
func (w *Watcher) FallbackAnnounced(from, to string) {
	if w == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.baseline == "" && from != "" {
		w.observe(from, false)
	}
	w.observe(to, true)
}

// TurnEnded is a turn that ended with stopReason. A refusal is reported once
// until a turn completes normally again.
func (w *Watcher) TurnEnded(stopReason string) {
	if w == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	switch stopReason {
	case StopRefusal:
		if !w.refused {
			w.refused = true
			w.report(Refusal, w.current())
		}
	case "end_turn":
		w.refused = false
	}
}

// CallFailed is an error the agent answered a request with: kind is its
// errorKind ("" if none). Only a model the agent cannot use is reported;
// quota, overload, sign-in and other errors are not refusals and not changes.
func (w *Watcher) CallFailed(kind string) {
	if w == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if kind == kindModelNotFound && !w.unavailable {
		w.unavailable = true
		w.report(Unavailable, w.current())
	}
}

// current is the observed model for an event. Called with w.mu held.
func (w *Watcher) current() string {
	if w.observed == "" {
		return Unknown
	}
	return w.observed
}

// observe applies a reported main-session model. Called with w.mu held.
func (w *Watcher) observe(model string, announced bool) {
	if strings.TrimSpace(model) == "" {
		return // no evidence
	}
	id := ID(model)
	if id == Unknown && !announced {
		return // not allowlisted: it can be neither compared nor recorded
	}
	w.unavailable = false
	if aliases[id] && w.baseline != "" && !announced {
		// An alias names no version. It only tells something when it
		// names another family than the baseline.
		if Resolves(id, w.baseline) || Resolves(id, w.observed) {
			return
		}
	}
	if w.baseline == "" {
		if !announced && Resolves(w.request, id) {
			// The first model names what the request (an alias, or
			// none) resolved to.
			w.baseline, w.observed = id, id
			return
		}
		w.baseline = w.request
	}
	prev := w.observed
	w.observed = id
	onBaseline := id != Unknown && Resolves(w.baseline, id)
	switch {
	case onBaseline:
		if w.off {
			w.off = false
			w.report(Restored, id)
		}
	case w.off && prev == id:
		// A repeated update, or the config update that follows an
		// announced fallback: the same transition.
	case announced:
		w.off = true
		w.report(Fallback, id)
	default:
		w.off = true
		w.report(Changed, id)
	}
}

// report emits an event. Called with w.mu held.
func (w *Watcher) report(c Category, observed string) {
	if w.emit != nil {
		w.emit(Event{Category: c, Requested: w.request, Observed: observed, At: w.now(), Session: w.session, Turn: w.turn})
	}
}

// Model IDs that may be recorded: versioned IDs of the Claude, Gemini and GPT
// families, optionally with a provider prefix and date, and the aliases that
// the agents accept. A context-window suffix such as "[1m]" is dropped.
var (
	versioned = regexp.MustCompile(`^(?:[a-z0-9-]{1,32}/)?(?:claude-(?:opus|sonnet|haiku|fable)-[0-9]{1,2}(?:[.-][0-9]{1,2})?|claude-[0-9]{1,2}(?:[.-][0-9]{1,2})?-(?:opus|sonnet|haiku|fable)|gemini-[0-9]{1,2}(?:\.[0-9]{1,2})?-(?:pro|flash|flash-lite)|gpt-[0-9]{1,2}(?:\.[0-9]{1,2})?(?:-(?:mini|nano|codex|pro))?)(?:-[0-9]{8})?(?:-preview)?$`)
	aliases   = map[string]bool{"default": true, "opus": true, "sonnet": true, "haiku": true, "fable": true, "opusplan": true, "best": true, "auto": true}
	window    = regexp.MustCompile(`\[[0-9]{1,4}[km]\]$`)
	sessionRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	dateRe    = regexp.MustCompile(`-[0-9]{8}$`)
)

// ID returns model as an allowlisted ID (lower case, without a context-window
// suffix), or Unknown.
func ID(model string) string {
	m := strings.ToLower(strings.TrimSpace(model))
	m = window.ReplaceAllString(m, "")
	if aliases[m] || versioned.MatchString(m) {
		return m
	}
	return Unknown
}

func sessionID(s string) string {
	if sessionRe.MatchString(s) {
		return s
	}
	return ""
}

// canonical drops what does not tell models apart: a provider prefix, a date
// and the separator of the version.
func canonical(id string) string {
	if i := strings.LastIndexByte(id, '/'); i >= 0 {
		id = id[i+1:]
	}
	id = dateRe.ReplaceAllString(id, "")
	return strings.ReplaceAll(id, ".", "-")
}

func same(a, b string) bool { return a != "" && canonical(a) == canonical(b) }

// family returns the Claude family a model or alias names, or "".
func family(id string) string {
	id = canonical(id)
	for _, f := range []string{"opus", "sonnet", "haiku", "fable"} {
		if id == f || strings.HasPrefix(id, "claude-"+f+"-") || strings.HasSuffix(id, "-"+f) {
			return f
		}
	}
	return ""
}

// Resolves tells whether observed is what requested asks for: the same ID,
// or a model of the family an alias names. Unknown, "default", "auto" and
// "best" accept anything: they name no model to compare with.
func Resolves(requested, observed string) bool {
	switch {
	case same(requested, observed):
		return true
	case requested == Unknown || requested == "" || requested == "default" || requested == "auto" || requested == "best":
		return true
	case aliases[requested]:
		f := family(requested)
		return f == "" || f == family(observed)
	}
	return false
}
