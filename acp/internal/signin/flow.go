// SPDX-License-Identifier: Apache-2.0

package signin

import (
	"context"
	"errors"
	"time"

	"filippo.io/age"

	"github.com/Work-Fort/Adjutant/acp/internal/login"
)

// Fixed texts of the reports to Hive.
const (
	textRestarted = "the sign-in service restarted; please start again"
	textTooMany   = "too many sign-ins at the same time; please try again shortly"
	textStart     = "the login program could not be started"
	textNoLink    = "the login program showed no link"
	textEarly     = "the login program ended before the sign-in was complete"
	textAnswer    = "the answer was not accepted"
	textRefused   = "the login did not accept the answer; the code may be wrong or expired"
	textNoSignIn  = "the login left no usable sign-in"
	textTimeout   = "the sign-in timed out"
	textSave      = "the sign-in could not be saved"
	textFailed    = "the sign-in failed"
	textLinkOdd   = "the login program showed an unexpected link"
	textRenew     = "the sign-in could not be renewed; please sign in again"
)

func failText(err error) string {
	switch {
	case errors.Is(err, login.ErrProgramMissing):
		return textStart
	case errors.Is(err, login.ErrNoLink):
		return textNoLink
	case errors.Is(err, login.ErrLinkRefused):
		return textLinkOdd
	case errors.Is(err, login.ErrEndedEarly):
		return textEarly
	case errors.Is(err, login.ErrAnswerRefused):
		return textAnswer
	case errors.Is(err, login.ErrProgramFailed):
		return textRefused
	case errors.Is(err, login.ErrNoSignIn):
		return textNoSignIn
	case errors.Is(err, login.ErrTimedOut):
		return textTimeout
	}
	return textFailed
}

// handleStart deals with a pending start of the user's. A second start of an
// account stops the running login first.
func (k *Keeper) handleStart(ctx context.Context, l Account) {
	k.mu.Lock()
	a := k.accts[l.Account]
	if a == nil || k.handled[l.Account] == l.StartID {
		k.mu.Unlock()
		return
	}
	if r := k.logins[l.Account]; r != nil {
		if r.startID == l.StartID {
			k.mu.Unlock()
			return
		}
		r.cancel()
		k.mu.Unlock()
		<-r.done
		k.mu.Lock()
		if k.handled[l.Account] == l.StartID {
			k.mu.Unlock()
			return
		}
	}
	k.handled[l.Account] = l.StartID // never run the same start twice
	delete(k.pending, l.Account)     // a newer start replaces an older report
	if len(k.logins) >= k.cfg.MaxLogins {
		k.mu.Unlock()
		connected := k.connectedNow(a)
		k.mu.Lock()
		k.queueReportLocked(l.Account, State{State: StateFailed, Connected: connected, Reason: textTooMany, StartID: l.StartID})
		k.mu.Unlock()
		k.flushReports(ctx)
		return
	}
	rctx, cancel := context.WithCancel(k.root)
	r := &loginRun{startID: l.StartID, cancel: cancel, done: make(chan struct{})}
	k.logins[l.Account] = r
	k.wg.Add(1)
	k.mu.Unlock()
	go func() {
		defer k.wg.Done()
		defer close(r.done)
		defer cancel()
		defer func() {
			k.mu.Lock()
			if k.logins[l.Account] == r {
				delete(k.logins, l.Account)
			}
			k.mu.Unlock()
		}()
		k.runLogin(rctx, a, r)
	}()
}

// program looks the login program up now, for each sign-in.
func (k *Keeper) program(a *acct) (string, error) {
	switch a.kind {
	case KindClaude:
		return k.claudeProgram()
	case KindCopilot:
		return k.copilotProgram()
	case KindGrok:
		return k.grokProgram()
	}
	return k.agyProgram()
}

// runLogin is one sign-in from the start to the result.
func (k *Keeper) runLogin(ctx context.Context, a *acct, r *loginRun) {
	startID := r.startID
	k.writeMarker(a.name, startID, false)
	// report keeps the last report of the sign-in until Hive has taken it.
	report := func(s State) {
		k.mu.Lock()
		k.queueReportLocked(a.name, s)
		k.mu.Unlock()
		k.flushReports(k.root)
	}
	// fail reports the failure, unless the login was stopped.
	fail := func(text string) {
		if ctx.Err() != nil {
			return
		}
		k.logf("account %s: sign-in failed: %s", a.name, text)
		report(State{State: StateFailed, Connected: k.connectedNow(a), Reason: text, StartID: startID})
	}

	prog, err := k.program(a)
	if err != nil {
		fail(failText(err))
		return
	}
	sess, err := login.Start(ctx, login.Options{
		Kind: login.Kind(a.kind), Program: prog, TempParent: k.tempDir(),
		LinkTimeout: k.cfg.LinkTimeout, Timeout: dflt(k.cfg.LoginTimeout, k.cfg.RequestTTL+k.cfg.ResultTimeout),
	})
	if err != nil {
		fail(failText(err))
		return
	}
	defer sess.Close()

	link, err := sess.Link(ctx)
	if err != nil {
		fail(failText(err))
		return
	}
	id, err := age.GenerateX25519Identity()
	reqID, err2 := newUUID()
	if err != nil || err2 != nil {
		fail(textFailed)
		return
	}
	expires := k.cfg.Now().Add(k.cfg.RequestTTL).UTC().Truncate(time.Second)
	req := Request{
		Version: 1, RequestID: reqID, AccountID: a.name, PublicKey: id.Recipient().String(),
		HostID: k.hostID, ExpiresAt: expires.Format(time.RFC3339), StartID: startID, URL: link, NeedsInput: sess.NeedsAnswer(), UserCode: sess.UserCode(),
	}
	switch k.putRequest(ctx, a, req, expires) {
	case putStopped:
		return
	case putFailed:
		fail(textFailed)
		return
	}

	resultTimeout := k.cfg.ResultTimeout
	if sess.NeedsAnswer() {
		answer, ok := k.waitAnswer(ctx, a, req, id.String(), expires, fail)
		if !ok {
			return
		}
		if err := sess.Answer(answer); err != nil {
			fail(failText(err))
			return
		}
	} else {
		// The user types the code on the provider's page and nothing comes
		// back to us: the program ends by itself once it is done, at the
		// latest when the request expires.
		resultTimeout = max(0, expires.Sub(k.cfg.Now())) + k.cfg.ResultTimeout
	}
	rctx, cancel := context.WithTimeout(ctx, resultTimeout)
	content, err := sess.Result(rctx)
	timedOut := rctx.Err() != nil
	cancel()
	if err != nil {
		if !sess.NeedsAnswer() && (errors.Is(err, login.ErrTimedOut) || (timedOut && ctx.Err() == nil)) {
			fail(textTimeout)
		} else if errors.Is(err, login.ErrTimedOut) || (timedOut && ctx.Err() == nil) {
			// After an answer a time-out most likely means a wrong code that
			// the program asks for again.
			fail(textRefused)
		} else {
			fail(failText(err))
		}
		return
	}
	if err := k.store(a, content); err != nil {
		fail(textSave)
		return
	}
	k.writeMarker(a.name, startID, true) // a restart now reports "connected"
	k.logf("account %s: signed in", a.name)
	if ctx.Err() != nil {
		return
	}
	// A 409 (the user started again, or the start expired) is answered with
	// the account's real state, without the start: flushReports does that.
	report(State{State: StateConnected, Connected: true, StartID: startID})
}

type putResult int

const (
	putOK putResult = iota
	putStopped
	putFailed
)

// putRequest sends the request, again and unchanged after a network error.
func (k *Keeper) putRequest(ctx context.Context, a *acct, req Request, expires time.Time) putResult {
	for {
		pctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		err := k.cfg.API.PutRequest(pctx, a.name, req)
		cancel()
		var se *StatusError
		switch {
		case err == nil:
			return putOK
		case ctx.Err() != nil:
			return putStopped
		case errors.As(err, &se) && se.Status == 409:
			// The user started again, or the start expired: read the list again.
			return putStopped
		case errors.As(err, &se) && se.Status >= 400 && se.Status < 500:
			k.logf("account %s: Hive refused the request (HTTP %d)", a.name, se.Status)
			return putFailed
		}
		k.logOnce("put:"+a.name, "account %s: cannot send the request: %v", a.name, err)
		if !k.cfg.Now().Before(expires) {
			return putFailed
		}
		if !sleep(ctx, k.cfg.RetryDelay) {
			return putStopped
		}
	}
}

// waitAnswer polls for the sealed answer of the request until it expires.
func (k *Keeper) waitAnswer(ctx context.Context, a *acct, req Request, privateKey string, expires time.Time, fail func(string)) (string, bool) {
	for {
		gctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		s, found, err := k.cfg.API.GetSealed(gctx, a.name)
		cancel()
		if ctx.Err() != nil {
			return "", false
		}
		var se *StatusError
		switch {
		case errors.As(err, &se) && (se.Status == 404 || se.Status == 409):
			// The request is gone (the user started again): stop quietly.
			return "", false
		case err != nil:
			k.logOnce("sealed:"+a.name, "account %s: cannot read the answer: %v", a.name, err)
		case found && s.RequestID == req.RequestID:
			ans, err := openAnswer(s.Sealed, privateKey, req.RequestID, a.name, k.hostID)
			if err != nil {
				var ae *answerError
				if errors.As(err, &ae) {
					k.logf("account %s: %s", a.name, ae.reason)
				}
				fail(textAnswer)
				return "", false
			}
			return ans, true
		}
		if !k.cfg.Now().Before(expires) {
			fail(textTimeout)
			return "", false
		}
		if !sleep(ctx, k.cfg.PollInterval) {
			return "", false
		}
	}
}

func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
