// SPDX-License-Identifier: Apache-2.0

package holdclient

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	adjutantv1 "github.com/Work-Fort/Proto/gen/go/workfort/adjutant/v1"
	commonv1 "github.com/Work-Fort/Proto/gen/go/workfort/common/v1"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Runner control statuses (workfort.adjutant.v1 RunnerControlStatus.status).
const (
	StatusAccepted = "accepted"
	StatusHolding  = "holding"
	StatusQuiesced = "quiesced"
	StatusPartial  = "partial"
	StatusReleased = "released"
	StatusRefused  = "refused"
)

// Reasons for "refused" and "partial".
const (
	ReasonStaleGeneration = "stale_generation"
	ReasonAttemptMismatch = "attempt_mismatch"
	ReasonUnknownHold     = "unknown_hold"
	ReasonCleanupTimeout  = "cleanup_timeout"
)

// DefaultAckAttempts bounds the tries of one ack.
const DefaultAckAttempts = 5

// DefaultAckQueue bounds the acks waiting to be sent.
const DefaultAckQueue = 64

// maxHolds bounds the holds a Reporter remembers.
const maxHolds = 64

// Acker sends one RunnerControlStatus. *Client is one; a 409 is a
// *ConflictError.
type Acker interface {
	Ack(context.Context, *adjutantv1.RunnerControlStatus) error
}

// ReporterConfig sets up a Reporter.
type ReporterConfig struct {
	Ack Acker
	// Attempt is the runner's own current attempt.
	Attempt *commonv1.AgentAttempt
	// AckAttempts bounds the tries of one ack (default DefaultAckAttempts).
	AckAttempts int
	// AckQueue bounds the acks waiting to be sent (default DefaultAckQueue).
	// When it is full, only the newest status of each hold is kept.
	AckQueue int
	// MinBackoff and MaxBackoff bound the wait between tries.
	MinBackoff, MaxBackoff time.Duration
	// Now defaults to time.Now.
	Now func() time.Time
	// Logf logs one line. Defaults to discarding.
	Logf func(format string, args ...any)
}

// Reporter reports the runner's control status for each hold to Flow, in
// order: accepted, holding, then quiesced or partial; released after the
// release; refused for controls it will not act on. A status never moves
// back. Duplicate and reordered controls change nothing and are answered with
// the current status. Details are fixed, redacted text: never prompts or
// secrets, and never a claim that remote actions were undone.
//
// Decisions never wait on Flow: Interrupt, Release and the steps update the
// state under the lock with no I/O and return at once. Their acks go to an
// ordered, bounded queue that one goroutine drains. Call Close when done.
type Reporter struct {
	cfg ReporterConfig
	ctx context.Context
	end context.CancelFunc

	// mu guards everything below. It is never held across I/O.
	mu    sync.Mutex
	holds map[string]*holdState
	order []string
	// queue holds the acks still to send, oldest first.
	queue []*adjutantv1.RunnerControlStatus
	// busy: the drainer is sending an ack; idle is closed once the queue is
	// empty and nothing is in flight.
	busy bool
	idle chan struct{}
	// stopped maps a hold to the newest generation Flow answered 409 for;
	// nothing more is sent for that generation or older ones.
	stopped map[string]uint32
	closed  bool

	wake chan struct{}
	done chan struct{}
}

type holdState struct {
	gen     uint32
	attempt *commonv1.AgentAttempt
	status  string
	reason  string
	detail  string
}

// NewReporter returns a Reporter for cfg and starts its ack drainer.
func NewReporter(cfg ReporterConfig) (*Reporter, error) {
	if cfg.Ack == nil {
		return nil, errors.New("holds: reporter without an acker")
	}
	if cfg.Attempt == nil || cfg.Attempt.GetAttempt() == nil {
		return nil, errors.New("holds: reporter without an attempt")
	}
	if cfg.AckAttempts <= 0 {
		cfg.AckAttempts = DefaultAckAttempts
	}
	if cfg.AckQueue <= 0 {
		cfg.AckQueue = DefaultAckQueue
	}
	if cfg.MinBackoff <= 0 {
		cfg.MinBackoff = MinBackoff
	}
	if cfg.MaxBackoff < cfg.MinBackoff {
		cfg.MaxBackoff = max(MaxBackoff, cfg.MinBackoff)
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Logf == nil {
		cfg.Logf = func(string, ...any) {}
	}
	ctx, end := context.WithCancel(context.Background())
	idle := make(chan struct{})
	close(idle)
	r := &Reporter{
		cfg: cfg, ctx: ctx, end: end,
		holds: map[string]*holdState{}, stopped: map[string]uint32{}, idle: idle,
		wake: make(chan struct{}, 1), done: make(chan struct{}),
	}
	go r.drain()
	return r, nil
}

// Close stops the drainer; acks still queued or in flight are dropped.
func (r *Reporter) Close() {
	r.mu.Lock()
	r.closed = true
	r.mu.Unlock()
	r.end()
	<-r.done
}

// Flush waits until every queued ack was sent (or given up on), or ctx ends.
func (r *Reporter) Flush(ctx context.Context) error {
	r.mu.Lock()
	idle := r.idle
	r.mu.Unlock()
	select {
	case <-idle:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// rank orders the statuses of one hold; a status never moves back.
func rank(status string) int {
	switch status {
	case StatusAccepted:
		return 1
	case StatusHolding:
		return 2
	case StatusQuiesced, StatusPartial:
		return 3
	case StatusReleased:
		return 4
	}
	return 0
}

// Interrupt answers a RunnerInterrupt. It reports true when the runner should
// latch the hold (a new hold, or a newer generation of it); the status queued
// for Flow is returned either way. It never waits on Flow.
func (r *Reporter) Interrupt(in *adjutantv1.RunnerInterrupt) (*adjutantv1.RunnerControlStatus, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	id, gen := in.GetHoldId(), in.GetGeneration()
	if id == "" {
		return nil, false
	}
	if !r.ownAttempt(in.GetAttempt()) {
		return r.refuse(id, gen, ReasonAttemptMismatch), false
	}
	if hs := r.holds[id]; hs != nil {
		switch {
		case gen < hs.gen:
			return r.refuse(id, gen, ReasonStaleGeneration), false
		case gen == hs.gen:
			// Duplicate or late: answer with the current status.
			return r.send(id, hs), false
		}
	}
	hs := &holdState{gen: gen, attempt: r.attempt(in.GetAttempt())}
	r.remember(id, hs)
	r.advance(hs, StatusAccepted, "", "hold received")
	return r.send(id, hs), true
}

// Holding reports that the hold is latched: no new turns or tool calls start.
func (r *Reporter) Holding(holdID string, gen uint32) *adjutantv1.RunnerControlStatus {
	return r.step(holdID, gen, StatusHolding, "", "latched; no new turns or tool calls start")
}

// Quiesced reports that every local cancel was confirmed.
func (r *Reporter) Quiesced(holdID string, gen uint32) *adjutantv1.RunnerControlStatus {
	return r.step(holdID, gen, StatusQuiesced, "",
		"all local cancels confirmed; remote actions already taken are not undone")
}

// Partial reports that cleanup could not be confirmed in time; unconfirmed
// counts the local cancels still open (negative when unknown).
func (r *Reporter) Partial(holdID string, gen uint32, reason string, unconfirmed int) *adjutantv1.RunnerControlStatus {
	detail := "cleanup not confirmed in time; remote actions already taken are not undone"
	if unconfirmed >= 0 {
		detail = fmt.Sprintf("%d local cancels not confirmed in time; remote actions already taken are not undone", unconfirmed)
	}
	return r.step(holdID, gen, StatusPartial, code(reason), detail)
}

// Settle waits up to timeout for wait to confirm all cancels, then reports
// quiesced, or partial with cleanup_timeout. wait returns the cancels still
// unconfirmed (negative when unknown) with its error.
func (r *Reporter) Settle(ctx context.Context, holdID string, gen uint32, timeout time.Duration,
	wait func(context.Context) (int, error)) *adjutantv1.RunnerControlStatus {
	wctx, cancel := context.WithTimeout(ctx, timeout)
	open, err := wait(wctx)
	cancel()
	if err == nil {
		return r.Quiesced(holdID, gen)
	}
	return r.Partial(holdID, gen, ReasonCleanupTimeout, open)
}

// Release answers a RunnerRelease. It reports true when the runner should
// resume; the status queued for Flow is returned either way. It never waits
// on Flow.
func (r *Reporter) Release(rel *adjutantv1.RunnerRelease) (*adjutantv1.RunnerControlStatus, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	id, gen := rel.GetHoldId(), rel.GetGeneration()
	if id == "" {
		return nil, false
	}
	if !r.ownAttempt(rel.GetAttempt()) {
		return r.refuse(id, gen, ReasonAttemptMismatch), false
	}
	hs := r.holds[id]
	switch {
	case hs == nil || gen > hs.gen:
		// Never held, or a generation this runner never received.
		return r.refuse(id, gen, ReasonUnknownHold), false
	case gen < hs.gen:
		return r.refuse(id, gen, ReasonStaleGeneration), false
	case hs.status == StatusReleased:
		return r.send(id, hs), false
	}
	r.advance(hs, StatusReleased, "", "hold released; runner resumes")
	return r.send(id, hs), true
}

// Status is the current status of a hold, or nil when unknown.
func (r *Reporter) Status(holdID string) *adjutantv1.RunnerControlStatus {
	r.mu.Lock()
	defer r.mu.Unlock()
	hs := r.holds[holdID]
	if hs == nil {
		return nil
	}
	return r.statusOf(holdID, hs)
}

// step moves a known hold forward and reports its (possibly unchanged)
// status. Unknown holds and other generations are ignored.
func (r *Reporter) step(holdID string, gen uint32, status, reason, detail string) *adjutantv1.RunnerControlStatus {
	r.mu.Lock()
	defer r.mu.Unlock()
	hs := r.holds[holdID]
	if hs == nil || hs.gen != gen {
		return nil
	}
	if !r.advance(hs, status, reason, detail) {
		return r.statusOf(holdID, hs)
	}
	return r.send(holdID, hs)
}

// advance sets a later status; it reports false when status is not later.
func (r *Reporter) advance(hs *holdState, status, reason, detail string) bool {
	if rank(status) <= rank(hs.status) {
		return false
	}
	hs.status, hs.reason, hs.detail = status, reason, detail
	return true
}

func (r *Reporter) remember(id string, hs *holdState) {
	if _, ok := r.holds[id]; !ok {
		r.order = append(r.order, id)
	}
	r.holds[id] = hs
	for len(r.order) > maxHolds {
		delete(r.holds, r.order[0])
		delete(r.stopped, r.order[0])
		r.order = r.order[1:]
	}
}

// refuse queues a refusal; it changes no hold. Caller holds mu.
func (r *Reporter) refuse(id string, gen uint32, reason string) *adjutantv1.RunnerControlStatus {
	st := &adjutantv1.RunnerControlStatus{
		HoldId: id, Generation: gen, Attempt: r.attempt(nil), Status: StatusRefused,
		Reason: reason, Detail: "control not applied: " + reason, UpdatedAt: timestamppb.New(r.cfg.Now()),
	}
	r.enqueue(st)
	return st
}

func (r *Reporter) statusOf(id string, hs *holdState) *adjutantv1.RunnerControlStatus {
	return &adjutantv1.RunnerControlStatus{
		HoldId: id, Generation: hs.gen, Attempt: proto.Clone(hs.attempt).(*commonv1.AgentAttempt),
		Status: hs.status, Reason: hs.reason, Detail: hs.detail, UpdatedAt: timestamppb.New(r.cfg.Now()),
	}
}

// send queues the hold's current status. Caller holds mu.
func (r *Reporter) send(id string, hs *holdState) *adjutantv1.RunnerControlStatus {
	st := r.statusOf(id, hs)
	r.enqueue(st)
	return st
}

// ackKey groups the acks that replace each other when the queue is full: the
// statuses of one hold generation, or its refusals.
func ackKey(st *adjutantv1.RunnerControlStatus) string {
	return fmt.Sprintf("%s/%d/%t", st.GetHoldId(), st.GetGeneration(), st.GetStatus() == StatusRefused)
}

// enqueue adds st to the ack queue. When the queue is full it keeps only the
// newest ack of each hold (a status never moves back), then drops the oldest
// if still full. Caller holds mu; it never blocks.
func (r *Reporter) enqueue(st *adjutantv1.RunnerControlStatus) {
	if r.closed || r.isStopped(st) {
		return
	}
	if len(r.queue) >= r.cfg.AckQueue {
		r.queue = append(r.queue, st)
		r.compact()
		for len(r.queue) > r.cfg.AckQueue {
			old := r.queue[0]
			r.queue = r.queue[1:]
			r.cfg.Logf("holds: ack queue full; dropped %s for %s", old.GetStatus(), old.GetHoldId())
		}
	} else {
		r.queue = append(r.queue, st)
	}
	if !r.busy && len(r.queue) == 1 {
		r.idle = make(chan struct{})
	}
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

// compact keeps only the last ack per ackKey, in queue order.
func (r *Reporter) compact() {
	last := map[string]int{}
	for i, st := range r.queue {
		last[ackKey(st)] = i
	}
	out := r.queue[:0:0]
	for i, st := range r.queue {
		if last[ackKey(st)] == i {
			out = append(out, st)
		}
	}
	r.queue = out
}

// drain sends the queued acks one at a time, in order.
func (r *Reporter) drain() {
	defer close(r.done)
	for {
		r.mu.Lock()
		if len(r.queue) == 0 {
			r.busy = false
			select {
			case <-r.idle:
			default:
				close(r.idle)
			}
			r.mu.Unlock()
			select {
			case <-r.ctx.Done():
				return
			case <-r.wake:
				continue
			}
		}
		st := r.queue[0]
		r.queue = r.queue[1:]
		skip := r.isStopped(st)
		r.busy = true
		r.mu.Unlock()
		if skip {
			continue
		}
		if err := r.ack(r.ctx, st); err != nil {
			var ce *ConflictError
			if errors.As(err, &ce) {
				r.stop(st.GetHoldId(), st.GetGeneration())
			}
		}
		if r.ctx.Err() != nil {
			r.mu.Lock()
			r.queue = nil
			r.busy = false
			select {
			case <-r.idle:
			default:
				close(r.idle)
			}
			r.mu.Unlock()
			return
		}
	}
}

// stop marks a hold generation Flow answered 409 for and drops the queued
// acks of that generation and older ones; a newer generation of the hold is
// still reported. Only remembered holds are marked, so the set stays bounded.
func (r *Reporter) stop(id string, gen uint32) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.holds[id] == nil {
		return
	}
	if old, ok := r.stopped[id]; !ok || gen > old {
		r.stopped[id] = gen
	}
	out := r.queue[:0:0]
	for _, st := range r.queue {
		if !r.isStopped(st) {
			out = append(out, st)
		}
	}
	r.queue = out
}

// isStopped reports whether Flow answered 409 for st's hold generation or a
// newer one. Caller holds mu.
func (r *Reporter) isStopped(st *adjutantv1.RunnerControlStatus) bool {
	gen, ok := r.stopped[st.GetHoldId()]
	return ok && st.GetGeneration() <= gen
}

// ack sends st with bounded tries. A 409 or the end of ctx stops at once.
func (r *Reporter) ack(ctx context.Context, st *adjutantv1.RunnerControlStatus) error {
	backoff := time.Duration(0)
	var err error
	for try := 1; try <= r.cfg.AckAttempts; try++ {
		if err = r.cfg.Ack.Ack(ctx, st); err == nil {
			return nil
		}
		var ce *ConflictError
		if errors.As(err, &ce) {
			r.cfg.Logf("holds: %s for %s refused by Flow; no more acks for this hold", st.GetStatus(), st.GetHoldId())
			return err
		}
		if ctx.Err() != nil || try == r.cfg.AckAttempts {
			break
		}
		backoff = nextBackoff(backoff, r.cfg.MinBackoff, r.cfg.MaxBackoff)
		t := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			t.Stop()
		case <-t.C:
		}
	}
	r.cfg.Logf("holds: ack %s for %s failed: %v", st.GetStatus(), st.GetHoldId(), err)
	return err
}

func (r *Reporter) ownAttempt(a *commonv1.AgentAttempt) bool {
	return a == nil || a.GetAttempt() == nil || proto.Equal(a, r.cfg.Attempt)
}

func (r *Reporter) attempt(a *commonv1.AgentAttempt) *commonv1.AgentAttempt {
	if a == nil || a.GetAttempt() == nil {
		a = r.cfg.Attempt
	}
	return proto.Clone(a).(*commonv1.AgentAttempt)
}

// code keeps a reason to a short lowercase code, so no free text (prompts,
// secrets) reaches Flow.
func code(s string) string {
	if s == "" || len(s) > 64 {
		return "unspecified"
	}
	if strings.IndexFunc(s, func(c rune) bool { return (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '_' }) >= 0 {
		return "unspecified"
	}
	return s
}
