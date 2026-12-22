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
type Reporter struct {
	cfg ReporterConfig
	// mu guards holds and is held while acking, so acks leave in order.
	mu    sync.Mutex
	holds map[string]*holdState
	order []string
}

type holdState struct {
	gen     uint32
	attempt *commonv1.AgentAttempt
	status  string
	reason  string
	detail  string
	// stopped: Flow answered 409, so nothing more is sent for this hold.
	stopped bool
}

// NewReporter returns a Reporter for cfg.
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
	return &Reporter{cfg: cfg, holds: map[string]*holdState{}}, nil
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
// latch the hold (a new hold, or a newer generation of it); the status sent
// is returned either way.
func (r *Reporter) Interrupt(ctx context.Context, in *adjutantv1.RunnerInterrupt) (*adjutantv1.RunnerControlStatus, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	id, gen := in.GetHoldId(), in.GetGeneration()
	if id == "" {
		return nil, false
	}
	if !r.ownAttempt(in.GetAttempt()) {
		return r.refuse(ctx, id, gen, ReasonAttemptMismatch), false
	}
	if hs := r.holds[id]; hs != nil {
		switch {
		case gen < hs.gen:
			return r.refuse(ctx, id, gen, ReasonStaleGeneration), false
		case gen == hs.gen:
			// Duplicate or late: answer with the current status.
			return r.send(ctx, id, hs), false
		}
	}
	hs := &holdState{gen: gen, attempt: r.attempt(in.GetAttempt())}
	r.remember(id, hs)
	r.advance(hs, StatusAccepted, "", "hold received")
	return r.send(ctx, id, hs), true
}

// Holding reports that the hold is latched: no new turns or tool calls start.
func (r *Reporter) Holding(ctx context.Context, holdID string, gen uint32) *adjutantv1.RunnerControlStatus {
	return r.step(ctx, holdID, gen, StatusHolding, "", "latched; no new turns or tool calls start")
}

// Quiesced reports that every local cancel was confirmed.
func (r *Reporter) Quiesced(ctx context.Context, holdID string, gen uint32) *adjutantv1.RunnerControlStatus {
	return r.step(ctx, holdID, gen, StatusQuiesced, "",
		"all local cancels confirmed; remote actions already taken are not undone")
}

// Partial reports that cleanup could not be confirmed in time; unconfirmed
// counts the local cancels still open (negative when unknown).
func (r *Reporter) Partial(ctx context.Context, holdID string, gen uint32, reason string, unconfirmed int) *adjutantv1.RunnerControlStatus {
	detail := "cleanup not confirmed in time; remote actions already taken are not undone"
	if unconfirmed >= 0 {
		detail = fmt.Sprintf("%d local cancels not confirmed in time; remote actions already taken are not undone", unconfirmed)
	}
	return r.step(ctx, holdID, gen, StatusPartial, code(reason), detail)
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
		return r.Quiesced(ctx, holdID, gen)
	}
	return r.Partial(ctx, holdID, gen, ReasonCleanupTimeout, open)
}

// Release answers a RunnerRelease. It reports true when the runner should
// resume; the status sent is returned either way.
func (r *Reporter) Release(ctx context.Context, rel *adjutantv1.RunnerRelease) (*adjutantv1.RunnerControlStatus, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	id, gen := rel.GetHoldId(), rel.GetGeneration()
	if id == "" {
		return nil, false
	}
	if !r.ownAttempt(rel.GetAttempt()) {
		return r.refuse(ctx, id, gen, ReasonAttemptMismatch), false
	}
	hs := r.holds[id]
	switch {
	case hs == nil || gen > hs.gen:
		// Never held, or a generation this runner never received.
		return r.refuse(ctx, id, gen, ReasonUnknownHold), false
	case gen < hs.gen:
		return r.refuse(ctx, id, gen, ReasonStaleGeneration), false
	case hs.status == StatusReleased:
		return r.send(ctx, id, hs), false
	}
	r.advance(hs, StatusReleased, "", "hold released; runner resumes")
	return r.send(ctx, id, hs), true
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
func (r *Reporter) step(ctx context.Context, holdID string, gen uint32, status, reason, detail string) *adjutantv1.RunnerControlStatus {
	r.mu.Lock()
	defer r.mu.Unlock()
	hs := r.holds[holdID]
	if hs == nil || hs.gen != gen {
		return nil
	}
	if !r.advance(hs, status, reason, detail) {
		return r.statusOf(holdID, hs)
	}
	return r.send(ctx, holdID, hs)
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
		r.order = r.order[1:]
	}
}

// refuse sends a refusal; it changes no hold.
func (r *Reporter) refuse(ctx context.Context, id string, gen uint32, reason string) *adjutantv1.RunnerControlStatus {
	if hs := r.holds[id]; hs != nil && hs.stopped {
		return nil
	}
	st := &adjutantv1.RunnerControlStatus{
		HoldId: id, Generation: gen, Attempt: r.attempt(nil), Status: StatusRefused,
		Reason: reason, Detail: "control not applied: " + reason, UpdatedAt: timestamppb.New(r.cfg.Now()),
	}
	if err := r.ack(ctx, st); err != nil {
		var ce *ConflictError
		if errors.As(err, &ce) {
			if hs := r.holds[id]; hs != nil {
				hs.stopped = true
			}
		}
	}
	return st
}

func (r *Reporter) statusOf(id string, hs *holdState) *adjutantv1.RunnerControlStatus {
	return &adjutantv1.RunnerControlStatus{
		HoldId: id, Generation: hs.gen, Attempt: proto.Clone(hs.attempt).(*commonv1.AgentAttempt),
		Status: hs.status, Reason: hs.reason, Detail: hs.detail, UpdatedAt: timestamppb.New(r.cfg.Now()),
	}
}

// send acks the hold's current status unless Flow stopped it with a 409.
func (r *Reporter) send(ctx context.Context, id string, hs *holdState) *adjutantv1.RunnerControlStatus {
	st := r.statusOf(id, hs)
	if hs.stopped {
		return st
	}
	var ce *ConflictError
	if err := r.ack(ctx, st); errors.As(err, &ce) {
		hs.stopped = true
	}
	return st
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
