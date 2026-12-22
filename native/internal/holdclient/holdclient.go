// SPDX-License-Identifier: Apache-2.0

// Package holdclient follows Flow's holds for the runner's own target
// (Work-Fort/Proto workfort.flow.v1 Hold, workfort.adjutant.v1 runner
// control). The runner pulls (#adjutant#1486, #adjutant#1487):
//
//   - it long-polls GET /v1/holds?target=<FLOW_HOLD_TARGET>&active=true&wait=30s
//     (ActiveHoldResponse) until a hold opens;
//   - while it holds hold X it long-polls GET /v1/holds/X?wait=30s (Hold)
//     until state is "released" with the same hold_id and generation. A bare
//     {"active":false} is never a release;
//   - it acks with POST /v1/holds/X/runner-status (RunnerControlStatus).
//
// The client only ever uses the runner's own Flow credential, read from the
// runner's environment at start (worker_identity for workers, the agent's own
// identity for persistent runners). No tool, message or model output can pass
// one in. It never follows redirects, caps response sizes, backs off on
// errors, and never logs prompts, bodies or credentials.
//
// The package is the same in adjutant-acp and adjutant-native (checked by
// copy_test.go in adjutant-native).
package holdclient

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode"

	adjutantv1 "github.com/Work-Fort/Proto/gen/go/workfort/adjutant/v1"
	commonv1 "github.com/Work-Fort/Proto/gen/go/workfort/common/v1"
	flowv1 "github.com/Work-Fort/Proto/gen/go/workfort/flow/v1"
	"github.com/Work-Fort/Proto/wire"
	"google.golang.org/protobuf/proto"

	"github.com/Work-Fort/Adjutant/native/internal/flowclient"
)

// Environment names. FLOW_HOLD_TARGET and FLOW_SPAWN_ATTEMPT_ID are set by
// Flow, NEXUS_VM_ID by Nexus (#adjutant#1489).
const (
	EnvTarget         = "FLOW_HOLD_TARGET"
	EnvSpawnAttemptID = "FLOW_SPAWN_ATTEMPT_ID"
	EnvVMID           = "NEXUS_VM_ID"
)

// HeaderRunnerAttempt carries a persistent runner's incarnation_id on every
// long-poll, so Flow records the newest one per agent target.
const HeaderRunnerAttempt = "X-Flow-Runner-Attempt"

const (
	// Wait is the long-poll wait asked of Flow (Flow caps it at 30s).
	Wait = 30 * time.Second
	// requestTimeout bounds one request: the wait plus slack.
	requestTimeout = Wait + 15*time.Second
	// MaxResponse caps a response body.
	MaxResponse = 1 << 20
	// Backoff bounds after errors.
	MinBackoff = time.Second
	MaxBackoff = 30 * time.Second
)

// Kind of an Event.
type Kind int

const (
	// KindHold: a hold opened on the runner's target.
	KindHold Kind = iota + 1
	// KindRelease: the held hold was released, hold_id and generation matching.
	KindRelease
)

// Event is a hold or a release, delivered to the runner.
type Event struct {
	Kind Kind
	// Hold is Flow's record as received.
	Hold *flowv1.Hold
	// Interrupt is set for KindHold.
	Interrupt *adjutantv1.RunnerInterrupt
	// Release is set for KindRelease.
	Release *adjutantv1.RunnerRelease
}

// Target is a hold target "<kind>:<id>".
type Target struct {
	Kind string // "agent" or "worker"
	ID   string
}

func (t Target) String() string { return t.Kind + ":" + t.ID }

// ParseTarget parses FLOW_HOLD_TARGET.
func ParseTarget(s string) (Target, error) {
	kind, id, ok := strings.Cut(strings.TrimSpace(s), ":")
	if !ok || (kind != "agent" && kind != "worker") || id == "" || len(id) > 256 {
		return Target{}, errors.New("holds: FLOW_HOLD_TARGET is not <agent|worker>:<id>")
	}
	for _, r := range id {
		if unicode.IsSpace(r) || unicode.IsControl(r) || r > unicode.MaxASCII {
			return Target{}, errors.New("holds: FLOW_HOLD_TARGET has an invalid id")
		}
	}
	return Target{Kind: kind, ID: id}, nil
}

// Config sets up a Client.
type Config struct {
	Flow   flowclient.Config
	Target Target
	// Attempt is the runner's own current attempt.
	Attempt *commonv1.AgentAttempt
	// Deliver receives holds and releases, in order. Required.
	Deliver func(context.Context, Event)
	// Logf logs one line. Defaults to discarding.
	Logf func(format string, args ...any)
	// MinBackoff and MaxBackoff override the error backoff (tests).
	MinBackoff, MaxBackoff time.Duration
	// HTTPClient overrides the transport (tests). Redirects are refused on it
	// all the same.
	HTTPClient *http.Client
}

// Client follows the holds of one target.
type Client struct {
	cfg    Config
	base   *url.URL
	token  string
	http   *http.Client
	logged sync.Map     // one-time log keys
	resume *flowv1.Hold // a stored hold to follow first (Resume)
}

// FromEnv builds the client from the runner's environment. It returns nil,
// after logging the reason once, when holds are off: FLOW_URL or
// FLOW_HOLD_TARGET missing or invalid, or a worker without
// FLOW_SPAWN_ATTEMPT_ID or NEXUS_VM_ID. Persistent runners get a fresh random
// incarnation_id, never reused.
func FromEnv(getenv func(string) string, deliver func(context.Context, Event), logf func(string, ...any)) *Client {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	cfg, err := ConfigFromEnv(getenv)
	if err != nil {
		logf("holds: off: %s", err.Error())
		return nil
	}
	cfg.Deliver, cfg.Logf = deliver, logf
	c, err := New(cfg)
	if err != nil {
		logf("holds: off: %s", err.Error())
		return nil
	}
	return c
}

// ConfigFromEnv reads the Flow connection, the target and the attempt from
// the runner's environment, as FromEnv does; Deliver and Logf are left unset.
// The error says why holds are off.
func ConfigFromEnv(getenv func(string) string) (Config, error) {
	env := func(k string) string { return strings.TrimSpace(getenv(k)) }
	if env(EnvTarget) == "" {
		return Config{}, errors.New(EnvTarget + " is not set")
	}
	target, err := ParseTarget(env(EnvTarget))
	if err != nil {
		return Config{}, err
	}
	flow, err := flowclient.ConfigFromEnv(getenv)
	if err != nil {
		return Config{}, errors.New("flow credential: " + err.Error())
	}
	if !flow.Enabled() {
		return Config{}, errors.New("FLOW_URL is not set")
	}
	var attempt *commonv1.AgentAttempt
	switch target.Kind {
	case "worker":
		spawn, vm := env(EnvSpawnAttemptID), env(EnvVMID)
		if spawn == "" || vm == "" {
			return Config{}, errors.New(EnvSpawnAttemptID + " or " + EnvVMID + " is not set")
		}
		attempt = WorkerAttempt(spawn, vm)
	default:
		attempt = AgentAttempt(NewIncarnationID())
	}
	return Config{Flow: flow, Target: target, Attempt: attempt}, nil
}

// WorkerAttempt is a worker's attempt.
func WorkerAttempt(spawnAttemptID, vmID string) *commonv1.AgentAttempt {
	return &commonv1.AgentAttempt{Attempt: &commonv1.AgentAttempt_Worker{
		Worker: &commonv1.WorkerAttempt{SpawnAttemptId: spawnAttemptID, VmId: vmID}}}
}

// AgentAttempt is a persistent runner's attempt.
func AgentAttempt(incarnationID string) *commonv1.AgentAttempt {
	return &commonv1.AgentAttempt{Attempt: &commonv1.AgentAttempt_Agent{
		Agent: &commonv1.RunnerIncarnation{IncarnationId: incarnationID}}}
}

// NewIncarnationID returns a fresh random "inc_<hex>".
func NewIncarnationID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b) // never fails
	return "inc_" + hex.EncodeToString(b)
}

// New returns a Client for cfg.
func New(cfg Config) (*Client, error) {
	if cfg.Deliver == nil {
		return nil, errors.New("holds: no delivery callback")
	}
	if cfg.Attempt == nil || cfg.Attempt.GetAttempt() == nil {
		return nil, errors.New("holds: no attempt")
	}
	if _, err := ParseTarget(cfg.Target.String()); err != nil {
		return nil, err
	}
	if cfg.Logf == nil {
		cfg.Logf = func(string, ...any) {}
	}
	if cfg.MinBackoff <= 0 {
		cfg.MinBackoff = MinBackoff
	}
	if cfg.MaxBackoff < cfg.MinBackoff {
		cfg.MaxBackoff = max(MaxBackoff, cfg.MinBackoff)
	}
	base, err := url.Parse(cfg.Flow.URL)
	if err != nil || base.Scheme == "" || base.Host == "" {
		return nil, errors.New("holds: invalid FLOW_URL")
	}
	var hc http.Client
	if cfg.HTTPClient != nil {
		hc = *cfg.HTTPClient
	} else {
		tlsCfg, err := cfg.Flow.TLSConfig()
		if err != nil {
			return nil, err
		}
		transport := http.DefaultTransport.(*http.Transport).Clone()
		transport.TLSClientConfig = tlsCfg
		transport.ForceAttemptHTTP2 = true
		hc = http.Client{Transport: transport, Timeout: requestTimeout}
	}
	// Never follow a redirect: the credential stays with Flow.
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &Client{cfg: cfg, base: base, token: cfg.Flow.Token, http: &hc}, nil
}

// Target is the client's hold target.
func (c *Client) Target() Target { return c.cfg.Target }

// Attempt is the runner's own attempt (a copy).
func (c *Client) Attempt() *commonv1.AgentAttempt {
	return proto.Clone(c.cfg.Attempt).(*commonv1.AgentAttempt)
}

// Resume makes Run follow the release of held first, a hold the runner
// stored before a restart, instead of waiting for a new one. Call it before
// Run; nil does nothing.
func (c *Client) Resume(held *flowv1.Hold) {
	if held == nil || held.GetHoldId() == "" {
		return
	}
	c.resume = proto.Clone(held).(*flowv1.Hold)
}

// Run follows holds until ctx ends. It returns ctx's error.
func (c *Client) Run(ctx context.Context) error {
	held := c.resume
	backoff := time.Duration(0)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		var err error
		if held == nil {
			held, err = c.waitHold(ctx)
		} else {
			var released bool
			released, err = c.waitRelease(ctx, held)
			if err == nil && released {
				held = nil
			}
		}
		if err == nil {
			backoff = 0
			continue
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		backoff = nextBackoff(backoff, c.cfg.MinBackoff, c.cfg.MaxBackoff)
		c.cfg.Logf("holds: %v; retrying in %s", err, backoff)
		t := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		case <-t.C:
		}
	}
}

// nextBackoff doubles from min up to max.
func nextBackoff(cur, lo, hi time.Duration) time.Duration {
	if cur < lo {
		return lo
	}
	return min(cur*2, hi)
}

// waitHold long-polls for an open hold. It returns the hold once delivered,
// or nil when the wait ran out without one.
func (c *Client) waitHold(ctx context.Context) (*flowv1.Hold, error) {
	q := url.Values{"target": {c.cfg.Target.String()}, "active": {"true"}, "wait": {waitParam()}}
	var resp flowv1.ActiveHoldResponse
	if _, err := c.call(ctx, http.MethodGet, "/v1/holds", q, nil, &resp, http.StatusOK); err != nil {
		return nil, err
	}
	h := resp.GetHold()
	if !resp.GetActive() || h == nil {
		return nil, nil
	}
	if h.GetHoldId() == "" || h.GetState() == "released" {
		return nil, nil
	}
	if t := h.GetTarget(); t != nil && (t.GetKind() != c.cfg.Target.Kind || t.GetId() != c.cfg.Target.ID) {
		c.logOnce("target:"+h.GetHoldId(), "holds: ignoring hold %s for another target", h.GetHoldId())
		return nil, nil
	}
	attempt := h.GetAttempt()
	if attempt == nil || attempt.GetAttempt() == nil {
		// No running attempt was recorded: the hold covers this run.
		attempt = c.Attempt()
	}
	c.cfg.Logf("holds: hold %s generation %d", h.GetHoldId(), h.GetGeneration())
	c.cfg.Deliver(ctx, Event{Kind: KindHold, Hold: h, Interrupt: &adjutantv1.RunnerInterrupt{
		HoldId: h.GetHoldId(), Generation: h.GetGeneration(), Attempt: attempt, Reason: h.GetReason(),
	}})
	return h, nil
}

// waitRelease long-polls the held hold. It reports true once it delivered a
// release whose hold_id and generation match.
func (c *Client) waitRelease(ctx context.Context, held *flowv1.Hold) (bool, error) {
	q := url.Values{"wait": {waitParam()}}
	var h flowv1.Hold
	if _, err := c.call(ctx, http.MethodGet, "/v1/holds/"+url.PathEscape(held.GetHoldId()), q, nil, &h, http.StatusOK); err != nil {
		return false, err
	}
	if h.GetState() != "released" {
		return false, nil
	}
	if h.GetHoldId() != held.GetHoldId() || h.GetGeneration() != held.GetGeneration() {
		c.logOnce(fmt.Sprintf("mismatch:%s:%d", held.GetHoldId(), h.GetGeneration()),
			"holds: ignoring release of %s generation %d (held generation %d)",
			held.GetHoldId(), h.GetGeneration(), held.GetGeneration())
		return false, nil
	}
	attempt := held.GetAttempt()
	if attempt == nil || attempt.GetAttempt() == nil {
		attempt = c.Attempt()
	}
	c.cfg.Logf("holds: release of %s generation %d", h.GetHoldId(), h.GetGeneration())
	c.cfg.Deliver(ctx, Event{Kind: KindRelease, Hold: &h, Release: &adjutantv1.RunnerRelease{
		HoldId: h.GetHoldId(), Generation: h.GetGeneration(), Attempt: attempt,
	}})
	return true, nil
}

// ConflictError is Flow's 409 answer to an ack: the attempt is not the
// target's current one, or the hold or generation is stale. Nothing changed.
type ConflictError struct {
	// Conflict is Flow's body, when it sent a HoldConflict.
	Conflict *flowv1.HoldConflict
}

func (e *ConflictError) Error() string {
	if code := e.Conflict.GetCode(); code != "" {
		return "holds: ack refused by Flow: " + code
	}
	return "holds: ack refused by Flow"
}

// Ack reports the runner's control status to Flow. A 409 is a *ConflictError.
func (c *Client) Ack(ctx context.Context, status *adjutantv1.RunnerControlStatus) error {
	if status.GetHoldId() == "" {
		return errors.New("holds: ack without hold_id")
	}
	body, err := wire.Marshal(status)
	if err != nil {
		return err
	}
	_, err = c.call(ctx, http.MethodPost, "/v1/holds/"+url.PathEscape(status.GetHoldId())+"/runner-status",
		nil, body, nil, http.StatusOK, http.StatusAccepted, http.StatusNoContent, http.StatusCreated)
	var se *statusError
	if errors.As(err, &se) && se.code == http.StatusConflict {
		ce := &ConflictError{}
		var hc flowv1.HoldConflict
		if wire.Unmarshal(se.body, &hc) == nil {
			ce.Conflict = &hc
		}
		return ce
	}
	return err
}

// statusError is an unexpected status. body is kept for parsing only, never
// logged.
type statusError struct {
	method, path string
	code         int
	body         []byte
}

func (e *statusError) Error() string {
	return fmt.Sprintf("flow: %s %s: %d %s", e.method, e.path, e.code, http.StatusText(e.code))
}

// call sends one request with the runner's own credential and decodes a
// response with one of the wanted statuses into out (if set).
func (c *Client) call(ctx context.Context, method, path string, q url.Values, body []byte, out proto.Message, want ...int) (int, error) {
	// path is already escaped.
	u, err := url.Parse(strings.TrimRight(c.base.String(), "/") + path)
	if err != nil {
		return 0, errors.New("holds: invalid request path")
	}
	u.RawQuery = q.Encode()
	var r io.Reader
	if body != nil {
		r = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), r)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	if a := c.cfg.Attempt.GetAgent(); a != nil {
		req.Header.Set(HeaderRunnerAttempt, a.GetIncarnationId())
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, fmt.Errorf("flow: %s %s: %w", method, redactPath(path), redact(err))
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, MaxResponse+1))
	if err != nil {
		return resp.StatusCode, fmt.Errorf("flow: %s %s: %w", method, redactPath(path), redact(err))
	}
	if len(data) > MaxResponse {
		return resp.StatusCode, fmt.Errorf("flow: %s %s: response larger than %d bytes", method, redactPath(path), MaxResponse)
	}
	ok := false
	for _, w := range want {
		ok = ok || resp.StatusCode == w
	}
	if !ok {
		return resp.StatusCode, &statusError{method: method, path: redactPath(path), code: resp.StatusCode, body: data}
	}
	if out != nil {
		if err := wire.Unmarshal(data, out); err != nil {
			return resp.StatusCode, fmt.Errorf("flow: %s %s: invalid response", method, redactPath(path))
		}
	}
	return resp.StatusCode, nil
}

func (c *Client) logOnce(key, format string, args ...any) {
	if _, seen := c.logged.LoadOrStore(key, true); !seen {
		c.cfg.Logf(format, args...)
	}
}

func waitParam() string { return fmt.Sprintf("%ds", int(Wait/time.Second)) }

// redactPath keeps the route shape only.
func redactPath(p string) string {
	if strings.HasPrefix(p, "/v1/holds/") {
		if strings.HasSuffix(p, "/runner-status") {
			return "/v1/holds/{hold_id}/runner-status"
		}
		return "/v1/holds/{hold_id}"
	}
	return p
}

// redact drops the URL from transport errors, so host names stay out of logs.
func redact(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}
