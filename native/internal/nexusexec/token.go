// SPDX-License-Identifier: Apache-2.0

package nexusexec

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"time"

	flowv1 "github.com/Work-Fort/Proto/gen/go/workfort/flow/v1"

	"github.com/Work-Fort/Adjutant/native/internal/flowclient"
)

// RefreshMargin is how long before its expiry an idle token is replaced.
const RefreshMargin = 2 * time.Minute

// ErrTokenInUse is returned when a new token is needed but a stream still uses
// the old one: getting a new one would close that stream. Nothing ran; try again
// when the stream has ended.
var ErrTokenInUse = errors.New("nexus exec: the exec token has ended, and another command still uses it")

// Minter is the part of flowclient.Client that gets exec tokens.
type Minter interface {
	CreateWorkerToolVm(ctx context.Context, itemID, spawnAttemptID string) (*flowv1.CreateWorkerToolVmResponse, error)
}

// TokenManager keeps the exec token of one worker attempt's tool VM, in memory
// only. Flow revokes the old token when it hands out a new one, and Nexus then
// closes the streams that use it, so the manager gets a new one only while no
// stream is open.
type TokenManager struct {
	minter          Minter
	itemID, attempt string
	margin          time.Duration
	now             func() time.Time

	// lock holds one value while taken, also during a request to Flow. That
	// happens only with active == 0, so no release ever waits for one.
	lock   chan struct{}
	cur    Endpoint
	valid  bool // cur can be used until it expires
	active int  // open streams
}

// NewTokenManager returns a manager for the tool VM of attempt spawnAttemptID of
// item itemID. It asks Flow for the VM at the first use.
func NewTokenManager(m Minter, itemID, spawnAttemptID string) *TokenManager {
	return &TokenManager{
		minter: m, itemID: itemID, attempt: spawnAttemptID,
		margin: RefreshMargin, now: time.Now, lock: make(chan struct{}, 1),
	}
}

func (m *TokenManager) take(ctx context.Context) error {
	select {
	case m.lock <- struct{}{}:
		return nil
	case <-ctx.Done():
		return context.Cause(ctx)
	}
}

func (m *TokenManager) give() { <-m.lock }

// EnsureFresh gets a token if there is none, or if it is about to expire and no
// stream is open. With an open stream it leaves a valid token alone, and returns
// ErrTokenInUse for one that has ended.
func (m *TokenManager) EnsureFresh(ctx context.Context) error {
	if err := m.take(ctx); err != nil {
		return err
	}
	defer m.give()
	return m.ensureLocked(ctx)
}

func (m *TokenManager) ensureLocked(ctx context.Context) error {
	left := m.cur.ExpiresAt.Sub(m.now())
	usable := m.valid && left > 0
	switch {
	case usable && (left > m.margin || m.active > 0):
		return nil
	case m.active > 0:
		return ErrTokenInUse
	}
	resp, err := m.minter.CreateWorkerToolVm(ctx, m.itemID, m.attempt)
	if err != nil {
		var se *flowclient.StatusError
		if !errors.As(err, &se) || (se.Code != http.StatusForbidden && se.Code != http.StatusNotFound) {
			// Flow may have revoked the token before it failed.
			m.valid = false
		}
		return err
	}
	m.cur = NewEndpoint(resp.GetVmId(), resp.GetNode(), resp.GetExecToken(), resp.GetExecTokenExpiresAt().AsTime())
	m.valid = true
	return nil
}

// Acquire returns the VM with a token that stays as it is until release is
// called, which has to happen once the stream is closed.
func (m *TokenManager) Acquire(ctx context.Context) (ep Endpoint, release func(), err error) {
	if err := m.take(ctx); err != nil {
		return Endpoint{}, nil, err
	}
	defer m.give()
	if err := m.ensureLocked(ctx); err != nil {
		return Endpoint{}, nil, err
	}
	m.active++
	return m.cur, sync.OnceFunc(func() {
		m.lock <- struct{}{}
		defer m.give()
		m.active--
	}), nil
}

// refused notes that Nexus no longer takes ep's token, for example because the
// VM was restarted, so that the next idle use gets a new one.
func (m *TokenManager) refused(ep Endpoint) {
	m.lock <- struct{}{}
	defer m.give()
	if m.cur.token == ep.token {
		m.valid = false
	}
}

// Session runs commands in the tool VM of one worker attempt.
type Session struct {
	client *Client
	tokens *TokenManager
}

// NewSession returns a Session.
func NewSession(c *Client, tokens *TokenManager) *Session {
	return &Session{client: c, tokens: tokens}
}

// Run is Client.Run in the tool VM, with a token from the TokenManager. It also
// returns the errors of TokenManager.Acquire; nothing ran then.
func (s *Session) Run(ctx context.Context, cmd Command) (*Result, error) {
	start, err := startMessage(cmd)
	if err != nil {
		return &Result{}, err
	}
	// Before the token: a held runner asks for none.
	ctx, end, err := s.client.admit(ctx)
	if err != nil {
		return &Result{}, err
	}
	defer end()
	ep, release, err := s.tokens.Acquire(ctx)
	if err != nil {
		if ctx.Err() != nil {
			err = errors.Join(ErrCancelled, context.Cause(ctx))
		}
		return &Result{}, err
	}
	defer release()
	res, err := s.client.run(ctx, ep, cmd, start)
	var se *StatusError
	if errors.As(err, &se) && se.Code == http.StatusUnauthorized {
		s.tokens.refused(ep)
	}
	return res, err
}
