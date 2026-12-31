// SPDX-License-Identifier: Apache-2.0

// Package computesubmit is the port through which a session submits work to
// run elsewhere, and its adapters. Which adapter a session gets is decided
// when it is set up: NewHostedSubmitter sends to the one submission endpoint
// of a hosted Fort, NewDirectSubmitter to the Nexus of a self-hosted one.
// Neither knows of the other, so there is no way around a refusal.
//
// A submission is sent once. Whether to send it again is up to the caller,
// with the same idempotency key.
package computesubmit

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
)

// Submitter submits work. An error is a *RefusedError if the work was
// certainly not accepted, an *UncertainError if it may have been, and any
// other error if nothing was sent.
type Submitter interface {
	Submit(ctx context.Context, req Request) (Receipt, error)
}

// Request is work to run: either Profile or Command.
type Request struct {
	// IdempotencyKey identifies the submission: letters, digits, ".", "_" and
	// "-", at most 48. See NewIdempotencyKey.
	IdempotencyKey string
	// Profile names a prepared job, run on Target with Inputs.
	Profile string
	Target  Target
	Inputs  map[string]string
	// Command is a tool that the service allows, and its arguments.
	Command []string
}

// Target is the source that a profile runs on.
type Target struct {
	Repo string
	// Ref is a full commit ID or a ref that the profile allows.
	Ref string
}

// Receipt is what the service said about work it accepted.
type Receipt struct {
	IdempotencyKey string
	SubmissionID   string
	AttemptID      string // empty if the service gave none
	Status         string // open, such as "pending"
}

// RefusedError is a definite refusal: the work does not run.
type RefusedError struct {
	IdempotencyKey string
	Status         int    // HTTP status
	Reason         string // as the service said it, may be empty
}

func (e *RefusedError) Error() string {
	msg := fmt.Sprintf("the submission was refused (%d)", e.Status)
	if e.Reason != "" {
		msg += ": " + e.Reason
	}
	return msg
}

// UncertainError means that there is no usable answer: the work may or may not
// have been accepted. IdempotencyKey finds out which.
type UncertainError struct {
	IdempotencyKey string
	Err            error
}

func (e *UncertainError) Error() string {
	return fmt.Sprintf("it is unknown if submission %s was accepted: %v", e.IdempotencyKey, e.Err)
}

func (e *UncertainError) Unwrap() error { return e.Err }

// NewIdempotencyKey returns a new random key.
func NewIdempotencyKey() string {
	var b [16]byte
	_, _ = rand.Read(b[:]) // never fails
	return "run-" + hex.EncodeToString(b[:])
}

var validKey = regexp.MustCompile(`^[A-Za-z0-9._-]{1,48}$`)

func (r Request) validate() error {
	switch {
	case !validKey.MatchString(r.IdempotencyKey):
		return errors.New(`idempotency_key must be 1 to 48 letters, digits, ".", "_" or "-"`)
	case (r.Profile == "") == (len(r.Command) == 0):
		return errors.New("give either profile or command")
	case r.Profile != "" && r.Target.Repo == "":
		return errors.New("a profile needs the repo of its target")
	case len(r.Command) > 0 && r.Command[0] == "":
		return errors.New("command must start with the name of a tool")
	case len(r.Command) > 0 && (r.Target != Target{} || len(r.Inputs) > 0):
		return errors.New("target and inputs go with a profile, not with a command")
	}
	return nil
}
