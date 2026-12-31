// SPDX-License-Identifier: Apache-2.0

package computesubmit

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	commonv1 "github.com/Work-Fort/Proto/gen/go/workfort/common/v1"
	nexusv1 "github.com/Work-Fort/Proto/gen/go/workfort/nexus/v1"
	"github.com/Work-Fort/Proto/wire"
)

const (
	defaultTimeout   = 60 * time.Second
	maxResponseBytes = 4 << 20
)

// Config is how one session reaches its submission service.
type Config struct {
	// URL is the submission endpoint itself for NewHostedSubmitter, and the
	// base URL of Nexus for NewDirectSubmitter.
	URL string
	// TLS has the client certificate and roots for mTLS. Nil: Go's defaults.
	TLS *tls.Config
	// Token returns the session's bearer token for each submission. Nil: no
	// token.
	Token func(context.Context) (string, error)
	// Timeout is how long to wait for the answer. 0: one minute.
	Timeout time.Duration
}

// submitter posts a job to one URL.
type submitter struct {
	url       string
	keyHeader bool // also send the key as Idempotency-Key
	token     func(context.Context) (string, error)
	http      *http.Client
}

// NewHostedSubmitter returns the Submitter of a hosted Fort. It only ever
// posts to c.URL, which authorizes the work and passes it on.
func NewHostedSubmitter(c Config) (Submitter, error) {
	s, err := newSubmitter(c, "")
	if err != nil {
		return nil, err
	}
	s.keyHeader = true
	return s, nil
}

// NewDirectSubmitter returns the Submitter of a self-hosted Fort, which
// submits jobs to its own Nexus (POST /v1/jobs).
func NewDirectSubmitter(c Config) (Submitter, error) {
	s, err := newSubmitter(c, "/v1/jobs")
	if err != nil {
		return nil, err
	}
	return s, nil
}

func newSubmitter(c Config, route string) (*submitter, error) {
	u, err := url.Parse(c.URL)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return nil, errors.New("compute submission: invalid URL")
	}
	target := u.String()
	if route != "" {
		target = strings.TrimRight(target, "/") + route
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	if c.TLS != nil {
		transport.TLSClientConfig = c.TLS.Clone()
	}
	timeout := c.Timeout
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	return &submitter{
		url:   target,
		token: c.Token,
		http: &http.Client{
			Transport: transport,
			Timeout:   timeout,
			// The endpoint is the only URL that a submission may reach.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

func (s *submitter) Submit(ctx context.Context, r Request) (Receipt, error) {
	if err := r.validate(); err != nil {
		return Receipt{}, err
	}
	// The job's ID is the key, so a second submission can't be another job.
	job := &nexusv1.SubmitJobRequest{Id: r.IdempotencyKey}
	if r.Profile != "" {
		job.Build = &nexusv1.JobBuild{Profile: r.Profile, Repo: r.Target.Repo, Ref: r.Target.Ref, Params: r.Inputs}
	} else {
		job.Steps = []*nexusv1.JobStep{{Tool: r.Command[0], Args: r.Command[1:]}}
	}
	body, err := wire.Marshal(job)
	if err != nil {
		return Receipt{}, fmt.Errorf("compute submission: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.url, bytes.NewReader(body))
	if err != nil {
		return Receipt{}, errors.New("compute submission: invalid request")
	}
	// Without GetBody net/http can't send the request again by itself, which
	// it otherwise does when a kept-alive connection breaks and the request
	// has an Idempotency-Key.
	req.GetBody = nil
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if s.keyHeader {
		req.Header.Set("Idempotency-Key", r.IdempotencyKey)
	}
	if s.token != nil {
		token, err := s.token(ctx)
		if err != nil {
			return Receipt{}, fmt.Errorf("compute submission: credentials: %w", err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
	}

	uncertain := func(err error) (Receipt, error) {
		return Receipt{}, &UncertainError{IdempotencyKey: r.IdempotencyKey, Err: err}
	}
	resp, err := s.http.Do(req)
	if err != nil {
		return uncertain(redact(err))
	}
	defer resp.Body.Close()
	data, readErr := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	switch {
	case resp.StatusCode >= 400 && resp.StatusCode < 500:
		return Receipt{}, &RefusedError{IdempotencyKey: r.IdempotencyKey, Status: resp.StatusCode, Reason: reason(data)}
	case resp.StatusCode < 200 || resp.StatusCode >= 300:
		return uncertain(fmt.Errorf("the service answered %d", resp.StatusCode))
	case readErr != nil:
		return uncertain(redact(readErr))
	}
	var accepted nexusv1.Job
	if wire.Unmarshal(data, &accepted) != nil || accepted.GetId() == "" {
		return uncertain(errors.New("the answer names no job"))
	}
	receipt := Receipt{IdempotencyKey: r.IdempotencyKey, SubmissionID: accepted.GetId(), Status: accepted.GetState()}
	if n := accepted.GetAttempt(); n > 0 {
		receipt.AttemptID = strconv.Itoa(int(n))
	}
	return receipt, nil
}

// reason is the readable part of a refusal.
func reason(data []byte) string {
	var p commonv1.Problem
	if wire.Unmarshal(data, &p) != nil {
		return ""
	}
	msg := p.GetDetail()
	if msg == "" {
		msg = p.GetTitle()
	}
	for _, e := range p.GetErrors() {
		msg += "; " + strings.TrimPrefix(e.GetLocation()+": "+e.GetMessage(), ": ")
	}
	return strings.TrimPrefix(msg, "; ")
}

// redact drops the URL from transport errors, so host names stay out of the
// conversation and logs.
func redact(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}
