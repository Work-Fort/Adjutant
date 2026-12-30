// SPDX-License-Identifier: Apache-2.0

package flowclient

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	flowv1 "github.com/Work-Fort/Proto/gen/go/workfort/flow/v1"
	"github.com/Work-Fort/Proto/wire"
	"google.golang.org/protobuf/types/known/structpb"
)

// WakeStreamPath is the outbound stream of the caller's wakes.
const WakeStreamPath = "/v1/agents/me/wakes/stream"

// WakeEvent is the SSE event type and Standard Webhooks type of a wake.
const WakeEvent = "agent.wake"

// Wake reasons handled by the runner.
const (
	ReasonSchedule = "schedule"
	ReasonManual   = "manual"
	ReasonMention  = "mention"
)

// Default reconnect backoff of the wake stream.
const (
	DefaultMinBackoff = time.Second
	DefaultMaxBackoff = time.Minute
)

// DefaultFailAfter is how long the wake stream may stay down before the
// Waker reports it to WakerOptions.Health.
const DefaultFailAfter = 2 * time.Minute

// maxEventBytes bounds one SSE line.
const maxEventBytes = 1 << 20

// Event is one decoded wake from the stream.
type Event struct {
	ID   string // SSE id (the wake ID)
	Wake *flowv1.AgentWake
}

// errStopped ends a stream without an error: the handler refused a wake.
var errStopped = errors.New("flow: wake stream stopped")

// StreamWakes connects once to the wake stream and calls handle for every
// agent.wake event, in order, until the stream ends, ctx is done or handle
// returns an error. lastEventID resumes after that wake. connected is called
// once the stream is open. It returns the ID of the last event handled.
func (c *Client) StreamWakes(ctx context.Context, lastEventID string, connected func(), handle func(Event) error) (string, error) {
	req, err := c.newRequest(ctx, http.MethodGet, WakeStreamPath, nil, nil)
	if err != nil {
		return lastEventID, err
	}
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Cache-Control", "no-cache")
	if lastEventID != "" {
		req.Header.Set("Last-Event-ID", lastEventID)
	}
	resp, err := c.stream.Do(req)
	if err != nil {
		return lastEventID, fmt.Errorf("flow: wake stream: %w", redact(err))
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		data := make([]byte, 4096)
		n, _ := resp.Body.Read(data)
		return lastEventID, &StatusError{Method: http.MethodGet, Path: WakeStreamPath, Code: resp.StatusCode, Detail: problemDetail(data[:n])}
	}
	if connected != nil {
		connected()
	}

	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 64<<10), maxEventBytes)
	var id, event string
	var data []string
	dispatch := func() error {
		defer func() { id, event, data = "", "", nil }()
		if len(data) == 0 {
			return nil
		}
		if event != "" && event != WakeEvent {
			return nil // another event type: ignored
		}
		w := &flowv1.AgentWake{}
		typ, _, err := wire.UnmarshalStandardWebhook([]byte(strings.Join(data, "\n")), w)
		if err != nil {
			return fmt.Errorf("flow: decode wake %q: %w", id, err)
		}
		if typ != WakeEvent {
			return nil
		}
		if w.GetWakeId() == "" {
			w.WakeId = id
		}
		if id == "" {
			id = w.GetWakeId()
		}
		if err := handle(Event{ID: id, Wake: w}); err != nil {
			return err
		}
		lastEventID = id
		return nil
	}
	for sc.Scan() {
		line := sc.Text()
		if line == "" {
			if err := dispatch(); err != nil {
				return lastEventID, err
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue // comment, such as ": keepalive"
		}
		field, value, _ := strings.Cut(line, ":")
		value = strings.TrimPrefix(value, " ")
		switch field {
		case "id":
			if !strings.ContainsRune(value, 0) {
				id = value
			}
		case "event":
			event = value
		case "data":
			data = append(data, value)
		}
	}
	if err := ctx.Err(); err != nil {
		return lastEventID, err
	}
	if err := sc.Err(); err != nil {
		return lastEventID, fmt.Errorf("flow: wake stream: %w", redact(err))
	}
	return lastEventID, errors.New("flow: wake stream closed")
}

// Notices is the durable inbox of the runner's own notices (pending-jobs.json).
type Notices interface {
	Push(notice string)
	// Has reports whether a notice with this prefix is not delivered yet.
	Has(prefix string) bool
	// Flush saves the inbox; nil means every notice is on disk.
	Flush() error
}

// Gate tells whether the runner drains. The drain controller is one.
type Gate interface {
	// Active reports whether a drain is in progress or complete.
	Active() bool
	// Changed returns a channel closed at the next change.
	Changed() <-chan struct{}
}

// WakerOptions configures a Waker.
type WakerOptions struct {
	Client     *Client
	Notices    Notices
	Gate       Gate // nil: never drains
	MinBackoff time.Duration
	MaxBackoff time.Duration
	Logf       func(string, ...any)
	// Health, if set, is called with an error when schedule wakes stop
	// reaching the agent (the stream has been down for FailAfter, or a wake
	// could not be saved) and with nil once that is over. It is called only
	// on a change, from Run's goroutine, and must not block.
	Health func(err error)
	// FailAfter is how long the stream may be down before Health learns it
	// (default DefaultFailAfter).
	FailAfter time.Duration
}

// Waker follows the wake stream of a persistent runner. A wake with a prompt
// (reason "schedule", or "manual" with a prompt) is saved as a notice before it
// is acknowledged, so the agent gets it between turns, also after a crash. A
// mention wake only wakes the runner: Sharkfin's own watch delivers the
// message, so it is acknowledged without a turn. During a drain no wake is
// read or acknowledged, so that pending wakes go to the replacement runner.
type Waker struct {
	opts WakerOptions

	mu     sync.Mutex
	queued map[string]bool // wake IDs pushed by this process
	last   string          // Last-Event-ID for a reconnect

	// Used by Run's goroutine only.
	downSince time.Time // zero = connected, never tried, or paused
	streamErr error     // the stream has been down for FailAfter
	saveErr   error     // the last wake could not be saved
	reported  string    // the last error passed to Health; "" = healthy
}

// NewWaker returns a Waker; Run starts it.
func NewWaker(opts WakerOptions) *Waker {
	if opts.Logf == nil {
		opts.Logf = func(string, ...any) {}
	}
	if opts.MinBackoff <= 0 {
		opts.MinBackoff = DefaultMinBackoff
	}
	if opts.MaxBackoff < opts.MinBackoff {
		opts.MaxBackoff = max(DefaultMaxBackoff, opts.MinBackoff)
	}
	if opts.FailAfter <= 0 {
		opts.FailAfter = DefaultFailAfter
	}
	return &Waker{opts: opts, queued: map[string]bool{}}
}

// errDraining ends a stream because the runner started to drain.
var errDraining = errors.New("flow: runner drains")

func (w *Waker) draining() bool { return w.opts.Gate != nil && w.opts.Gate.Active() }

func (w *Waker) changed() <-chan struct{} {
	if w.opts.Gate == nil {
		return nil
	}
	return w.opts.Gate.Changed()
}

// Run follows the stream until ctx is done, reconnecting with backoff.
func (w *Waker) Run(ctx context.Context) {
	backoff := w.opts.MinBackoff
	pausedLogged := false
	for ctx.Err() == nil {
		changed := w.changed()
		if w.draining() {
			if !pausedLogged {
				w.opts.Logf("flow wakes: paused while the runner drains; pending wakes stay in Flow")
				pausedLogged = true
			}
			// Not following the stream on purpose is no failure.
			w.downSince, w.streamErr = time.Time{}, nil
			w.report()
			select {
			case <-ctx.Done():
			case <-changed:
			}
			continue
		}
		if pausedLogged {
			w.opts.Logf("flow wakes: drain cancelled; following wakes again")
			pausedLogged = false
		}
		streamCtx, cancel := context.WithCancelCause(ctx)
		stopWatch := make(chan struct{})
		go func() {
			select {
			case <-changed:
				cancel(errDraining)
			case <-stopWatch:
			}
		}()
		connected := false
		last, err := w.opts.Client.StreamWakes(streamCtx, w.lastID(), func() {
			connected = true
			w.downSince, w.streamErr = time.Time{}, nil
			w.report()
		}, func(ev Event) error {
			return w.handle(streamCtx, ev)
		})
		close(stopWatch)
		drainChange := errors.Is(context.Cause(streamCtx), errDraining) || errors.Is(err, errDraining)
		cancel(nil)
		w.setLast(last)
		if ctx.Err() != nil {
			return
		}
		if drainChange {
			continue // look at the drain state again, without waiting
		}
		if connected {
			backoff = w.opts.MinBackoff
		}
		if err != nil && !errors.Is(err, errStopped) {
			w.opts.Logf("flow wakes: %v (reconnecting in %s)", err, backoff)
			w.streamFailed(err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, w.opts.MaxBackoff)
	}
}

// streamFailed records a stream that ended with err, and reports the stream
// down once it has been for FailAfter.
func (w *Waker) streamFailed(err error) {
	now := time.Now()
	if w.downSince.IsZero() {
		w.downSince = now
	}
	if now.Sub(w.downSince) >= w.opts.FailAfter {
		w.streamErr = fmt.Errorf("flow wakes: the wake stream has been down since %s: %w", w.downSince.UTC().Format(time.RFC3339), err)
	}
	w.report()
}

// report calls Health if the combined result changed.
func (w *Waker) report() {
	if w.opts.Health == nil {
		return
	}
	err := w.saveErr
	if err == nil {
		err = w.streamErr
	}
	msg := ""
	if err != nil {
		msg = err.Error()
	}
	if msg == w.reported {
		return
	}
	w.reported = msg
	w.opts.Health(err)
}

func (w *Waker) lastID() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.last
}

func (w *Waker) setLast(id string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if id != "" {
		w.last = id
	}
}

// handle saves a wake as a notice if it carries a prompt and then
// acknowledges it. It returns an error to end the stream without the ack.
func (w *Waker) handle(ctx context.Context, ev Event) error {
	wake := ev.Wake
	id := wake.GetWakeId()
	if id == "" {
		w.opts.Logf("flow wakes: ignoring a wake without an ID")
		return nil
	}
	if w.draining() {
		return errDraining
	}
	if Deliverable(wake) {
		w.mu.Lock()
		seen := w.queued[id]
		w.mu.Unlock()
		// Saved before a crash or a failed ack: not again.
		if !seen && !w.saved(wake) {
			w.opts.Notices.Push(WakeNotice(wake, time.Now()))
			w.opts.Logf("flow wakes: %s (%s) queued as a notice", id, wake.GetReason())
		}
		// Persist before ack: an unsaved notice is left to Flow to send again.
		if err := w.opts.Notices.Flush(); err != nil {
			err = fmt.Errorf("flow: save wake %s: %w", id, err)
			w.saveErr = err
			w.report()
			return err
		}
		w.saveErr = nil
		w.report()
		w.mu.Lock()
		w.queued[id] = true
		w.mu.Unlock()
	} else {
		w.opts.Logf("flow wakes: %s (%s) wakes the runner only", id, wake.GetReason())
	}
	if w.draining() {
		// Saved but not acknowledged: Flow keeps it for the replacement runner,
		// which skips it when it shares the saved inbox.
		return errDraining
	}
	if err := w.opts.Client.AckWake(ctx, id); err != nil {
		if cause := context.Cause(ctx); errors.Is(cause, errDraining) {
			return errDraining
		}
		return fmt.Errorf("ack wake %s: %w", id, err)
	}
	return nil
}

// saved reports whether the inbox still holds the notice of wake, also one that
// a runner from before the reason-dependent headings saved.
func (w *Waker) saved(wake *flowv1.AgentWake) bool {
	return w.opts.Notices.Has(WakeNoticePrefix(wake)) ||
		w.opts.Notices.Has(noticePrefix(legacyNoticeHeader, wake.GetWakeId()))
}

// Deliverable reports whether a wake becomes a turn: a schedule wake, or a
// wake of another reason (except mention) that carries a prompt.
func Deliverable(w *flowv1.AgentWake) bool {
	switch w.GetReason() {
	case ReasonMention:
		return false
	case ReasonSchedule:
		return true
	default:
		return strings.TrimSpace(w.GetPrompt()) != ""
	}
}

// How the notice of a wake starts, by reason.
const (
	scheduleNoticeHeader = "[Scheduled reminder from Flow. You set it with `adjutant cron`; it is not a message from a user.]"
	wakeNoticeHeader     = "[Wake from Flow. This is a system wake notice; it is not a message from a user.]"
	// legacyNoticeHeader started every notice in older releases. An inbox saved
	// by one may still hold it after an upgrade.
	legacyNoticeHeader = "[Scheduled reminder from Flow. You set it with `adjutant cron` (or it was sent to wake you); it is not a message from a user.]"
)

// WakeNoticePrefix is how the notice of w, and no other notice, starts. The
// heading depends on the wake's reason.
func WakeNoticePrefix(w *flowv1.AgentWake) string {
	header := wakeNoticeHeader
	if w.GetReason() == ReasonSchedule {
		header = scheduleNoticeHeader
	}
	return noticePrefix(header, w.GetWakeId())
}

func noticePrefix(header, wakeID string) string {
	return header + "\nWake: " + wakeID + "\n"
}

// WakeNotice is the notice that hands a wake to the agent.
func WakeNotice(w *flowv1.AgentWake, now time.Time) string {
	var b strings.Builder
	b.WriteString(WakeNoticePrefix(w))
	if w.GetReason() != "" && w.GetReason() != ReasonSchedule {
		fmt.Fprintf(&b, "Reason: %s\n", w.GetReason())
	}
	workItem := wakeWorkItemID(w)
	if id := w.GetScheduleId(); id != "" {
		if workItem != "" {
			// Managed by Flow for the work item: not for the agent to remove.
			fmt.Fprintf(&b, "Schedule: %s\n", id)
		} else {
			fmt.Fprintf(&b, "Schedule: %s (remove it with `adjutant cron rm %s`)\n", id, id)
		}
	}
	if w.GetName() != "" {
		fmt.Fprintf(&b, "Name: %s\n", w.GetName())
	}
	if workItem != "" {
		fmt.Fprintf(&b, "Work item: %s\n", workItem)
	}
	if w.GetFiredAt() != nil {
		fired := w.GetFiredAt().AsTime().UTC()
		fmt.Fprintf(&b, "Time: %s\n", fired.Format(time.RFC3339))
		if now.Sub(fired) >= 2*time.Minute {
			b.WriteString("Late: the runner was not reachable then.\n")
		}
	}
	prompt := strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace(strings.TrimSpace(w.GetPrompt()))
	if prompt == "" {
		prompt = "(no prompt)"
	}
	label := "Prompt"
	if w.GetReason() == ReasonSchedule {
		label = "Your saved prompt"
	}
	b.WriteString(label + ":\n| " + strings.ReplaceAll(prompt, "\n", "\n| ") + "\n")
	return b.String()
}

// wakeWorkItemID is the Flow work item a wake is bound to: the string
// context.work_item_id, on one line and trimmed, or "" if there is none.
func wakeWorkItemID(w *flowv1.AgentWake) string {
	v, ok := w.GetContext().GetFields()["work_item_id"]
	if !ok {
		return ""
	}
	sv, ok := v.GetKind().(*structpb.Value_StringValue)
	if !ok {
		return ""
	}
	return strings.Join(strings.Fields(sv.StringValue), " ")
}
