// SPDX-License-Identifier: Apache-2.0

package auth

import (
	"context"
	"strings"
	"time"
)

const (
	modelsInterval   = 24 * time.Hour
	modelsTimeout    = time.Minute
	minModelsBackoff = time.Minute
	maxModelsBackoff = time.Hour
)

// modelsPush sends an account's model list to Hive after each sign-in and then
// once a day. Each attempt runs beside the keeper's steps, so that it never
// delays a renewal.
type modelsPush struct {
	result  chan modelsResult // has room for the one attempt under way
	running bool
	signIn  string // request ID of the sign-in the fields below are for
	next    time.Time
	backoff time.Duration
	failed  bool // the failure is in the log
}

type modelsResult struct {
	signIn string
	count  int
	err    error
}

// wait waits for the attempt under way.
func (p *modelsPush) wait() {
	if p.running {
		<-p.result
		p.running = false
	}
}

// pushModels notes the end of an attempt and starts one when it is due.
func (a *servedAccount) pushModels(ctx context.Context) {
	p, k := &a.models, a.k
	if (k.api() && a.pushAPI == nil) || (!k.api() && a.push == nil) {
		return
	}
	if p.running {
		select {
		case r := <-p.result:
			p.running = false
			a.modelsDone(ctx, r)
		default:
			return
		}
	}
	s, now := k.signIn, k.now()
	secret := s.secret()
	if !s.usable() || !s.ReportedConnected || k.unsaved || secret == "" || ctx.Err() != nil {
		return
	}
	if !k.api() && !now.Before(s.ExpiresAt) {
		return
	}
	base := k.baseURL()
	if k.api() && k.accountKind() == KindOpenAICompat && base == "" {
		k.logOnce("models", "no model list is read: the account has no base_url")
		return
	}
	// A new sign-in or key, or another endpoint, starts again at once.
	if id := s.RequestID + "\n" + base; id != p.signIn {
		p.signIn, p.next, p.backoff, p.failed = id, time.Time{}, 0, false
	}
	if now.Before(p.next) {
		return
	}
	p.running = true
	kind := k.accountKind()
	go func(signIn, secret string) {
		mctx, cancel := context.WithTimeout(ctx, modelsTimeout)
		defer cancel()
		var n int
		var err error
		if k.api() {
			n, err = a.pushAPI(mctx, k.cfg.Account, kind, base, secret)
		} else {
			n, err = a.push(mctx, k.cfg.Account, secret)
		}
		if err != nil {
			err = &redactedError{err, secret}
		}
		p.result <- modelsResult{signIn, n, err}
	}(p.signIn, secret)
}

func (a *servedAccount) modelsDone(ctx context.Context, r modelsResult) {
	p, k := &a.models, a.k
	if r.signIn != p.signIn || ctx.Err() != nil {
		return
	}
	if r.err == nil {
		p.next, p.backoff, p.failed = k.now().Add(modelsInterval), 0, false
		k.logf("sent %d model(s) to Hive", r.count)
		return
	}
	p.backoff = min(max(2*p.backoff, minModelsBackoff), maxModelsBackoff)
	p.next = k.now().Add(p.backoff)
	if !p.failed {
		p.failed = true
		k.logf("cannot send the model list to Hive (retrying; the sign-in is not affected): %v", r.err)
	}
}

// secret is the credential that agents get: the access token or the API key.
func (s *signIn) secret() string {
	if s == nil {
		return ""
	}
	if s.APIKey != "" {
		return s.APIKey
	}
	return s.AccessToken
}

// redactedError hides the access token or key if a server repeats it in an
// answer.
type redactedError struct {
	err   error
	token string
}

func (e *redactedError) Error() string {
	return strings.ReplaceAll(e.err.Error(), e.token, "[secret]")
}
func (e *redactedError) Unwrap() error { return e.err }
