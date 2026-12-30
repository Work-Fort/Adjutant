// SPDX-License-Identifier: Apache-2.0

package hive

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Work-Fort/Adjutant/native/internal/config"
)

// ErrAppliedProfileUnsupported means this Hive predates
// PUT /v1/agents/me/applied-profile.
var ErrAppliedProfileUnsupported = errors.New("hive has no applied-profile endpoint")

// AppliedProfileTimeout bounds one report, so that Hive never delays a boot
// or a turn for long.
const AppliedProfileTimeout = 5 * time.Second

// AppliedProfile is what the runner tells Hive it runs on.
type AppliedProfile struct {
	AppliedProfileRevision int64  `json:"applied_profile_revision"`
	Runtime                string `json:"runtime,omitempty"`
	Harness                string `json:"harness,omitempty"`
	Model                  string `json:"model,omitempty"`
	// Runtimes are the runtimes the runner can serve without a new image,
	// in Hive's names (adjutant-acp, adjutant-native). Hive decides from them
	// whether the agent may switch runtime.
	Runtimes []string `json:"runtimes,omitempty"`
}

// Equal reports whether a and b are the same report.
func (a AppliedProfile) Equal(b AppliedProfile) bool {
	return a.AppliedProfileRevision == b.AppliedProfileRevision && a.Runtime == b.Runtime &&
		a.Harness == b.Harness && a.Model == b.Model && slices.Equal(a.Runtimes, b.Runtimes)
}

// AppliedProfileStatus is Hive's answer to an applied-profile report.
type AppliedProfileStatus struct {
	AgentID                string `json:"agent_id"`
	AppliedProfileRevision int64  `json:"applied_profile_revision"`
	AppliedRuntime         string `json:"applied_runtime"`
	AppliedHarness         string `json:"applied_harness"`
	AppliedModel           string `json:"applied_model"`
	AppliedAt              string `json:"applied_at"`
	ProfileRevision        int64  `json:"profile_revision"`
	InSync                 bool   `json:"in_sync"`
}

// AppliedProfileClient reports the applied profile to Hive with
// PUT /v1/agents/me/applied-profile. The request is idempotent and sent once:
// a later report replaces it.
type AppliedProfileClient struct {
	http     *http.Client
	endpoint string
	token    string
}

// NewAppliedProfileClient returns a client for the Hive at baseURL, with the
// same token and TLS settings as FetchProvisioning.
func NewAppliedProfileClient(baseURL, token string, tlsCfg config.TLSConfig) (*AppliedProfileClient, error) {
	httpClient, err := newHTTPClient(tlsCfg)
	if err != nil {
		return nil, err
	}
	httpClient.Timeout = AppliedProfileTimeout
	return &AppliedProfileClient{
		http:     httpClient,
		endpoint: strings.TrimRight(baseURL, "/") + "/v1/agents/me/applied-profile",
		token:    token,
	}, nil
}

// Put reports applied. A Hive without the endpoint (HTTP 404, 405, 501)
// returns ErrAppliedProfileUnsupported.
func (c *AppliedProfileClient) Put(ctx context.Context, applied AppliedProfile) (AppliedProfileStatus, error) {
	var status AppliedProfileStatus
	if applied.AppliedProfileRevision < 0 {
		return status, fmt.Errorf("applied_profile_revision %d is negative", applied.AppliedProfileRevision)
	}
	payload, err := json.Marshal(applied)
	if err != nil {
		return status, err
	}
	h := &HandoffClient{http: c.http, endpoint: c.endpoint, token: c.token}
	code, body, err := h.once(ctx, http.MethodPut, payload, "")
	switch {
	case err != nil:
		return status, fmt.Errorf("put applied profile: %w", err)
	case code == http.StatusNotFound, code == http.StatusMethodNotAllowed, code == http.StatusNotImplemented:
		return status, ErrAppliedProfileUnsupported
	case code < 200 || code >= 300:
		return status, fmt.Errorf("put applied profile: HTTP %d", code)
	}
	if status, err = decodeAppliedStatus(body); err != nil {
		return status, errors.New("put applied profile: invalid response")
	}
	return status, nil
}

// AppliedReporter sends applied-profile reports in the background, one at a
// time and in order. It never blocks its caller and only logs failures. A nil
// AppliedReporter does nothing.
type AppliedReporter struct {
	// Put sends one report; Timeout bounds it (AppliedProfileTimeout if 0).
	Put     func(ctx context.Context, applied AppliedProfile) (AppliedProfileStatus, error)
	Timeout time.Duration
	Logf    func(format string, args ...any)

	mu          sync.Mutex // serializes reports
	wg          sync.WaitGroup
	sent        *AppliedProfile
	unsupported bool
}

// NewAppliedReporter returns a reporter for the Hive at baseURL, or nil when
// baseURL is empty or the client cannot be built (logged).
func NewAppliedReporter(baseURL, token string, tlsCfg config.TLSConfig, logf func(string, ...any)) *AppliedReporter {
	if baseURL == "" {
		return nil
	}
	c, err := NewAppliedProfileClient(baseURL, token, tlsCfg)
	if err != nil {
		logf("reporting the applied profile to Hive is unavailable: %v", err)
		return nil
	}
	return &AppliedReporter{Put: c.Put, Logf: logf}
}

// Report sends applied unless it is the last report sent, or older. Revision 0
// (no Hive profile) is never reported.
func (r *AppliedReporter) Report(ctx context.Context, applied AppliedProfile) {
	if r == nil || applied.AppliedProfileRevision <= 0 {
		return
	}
	r.wg.Go(func() { r.send(context.WithoutCancel(ctx), applied, false) })
}

// Resend sends applied even when it is the last report sent, but never one
// older than that. A runner that skips a profile_revision it cannot apply in
// place uses it to tell Hive, after the switch, which revision it still runs
// on. Revision 0 is never reported.
func (r *AppliedReporter) Resend(ctx context.Context, applied AppliedProfile) {
	if r == nil || applied.AppliedProfileRevision <= 0 {
		return
	}
	r.wg.Go(func() { r.send(context.WithoutCancel(ctx), applied, true) })
}

// Wait waits for the reports in flight.
func (r *AppliedReporter) Wait() {
	if r != nil {
		r.wg.Wait()
	}
}

func (r *AppliedReporter) send(ctx context.Context, applied AppliedProfile, force bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.unsupported || r.sent != nil && (!force && r.sent.Equal(applied) || r.sent.AppliedProfileRevision > applied.AppliedProfileRevision) {
		return
	}
	timeout := r.Timeout
	if timeout <= 0 {
		timeout = AppliedProfileTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	status, err := r.Put(ctx, applied)
	switch {
	case errors.Is(err, ErrAppliedProfileUnsupported):
		r.unsupported = true
		r.Logf("Hive does not take applied-profile reports yet (it predates PUT /v1/agents/me/applied-profile); not reporting them")
	case err != nil:
		r.Logf("reporting applied profile_revision %d to Hive failed (ignored): %v", applied.AppliedProfileRevision, err)
	default:
		r.sent = &applied
		if !status.InSync && status.ProfileRevision > applied.AppliedProfileRevision {
			r.Logf("reported applied profile_revision %d to Hive, which has profile_revision %d", applied.AppliedProfileRevision, status.ProfileRevision)
		}
	}
}
