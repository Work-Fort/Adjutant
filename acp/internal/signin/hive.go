// SPDX-License-Identifier: Apache-2.0

// Package signin is the keeper's sign-in service: it follows Hive's list of
// accounts that it serves, starts the provider's own login program when the
// user asks for it, passes the link to Hive, takes the user's sealed answer
// back, and keeps the resulting sign-in on the share.
//
// Links, codes, answers, keys and file contents never appear in a log, an
// error or a state reported to Hive.
package signin

import (
	"context"
	"fmt"
)

// States that the keeper reports to Hive.
const (
	StateConnected = "connected"
	StateFailed    = "failed"
)

// Account is one entry of GET /v1/catalog/sign-ins.
type Account struct {
	Account       string `json:"account"`
	Kind          string `json:"kind"`
	CredentialRef string `json:"credential_ref"`
	State         string `json:"state"`
	Connected     bool   `json:"connected"`
	// StartID is set while the user's start waits for the keeper.
	StartID string `json:"start_id,omitempty"`
}

// Request is the body of PUT .../sign-in/request.
type Request struct {
	Version    int    `json:"version"`
	RequestID  string `json:"request_id"`
	AccountID  string `json:"account_id"`
	PublicKey  string `json:"public_key"`
	HostID     string `json:"host_id"`
	ExpiresAt  string `json:"expires_at"`
	StartID    string `json:"start_id"`
	URL        string `json:"url"`
	NeedsInput bool   `json:"needs_input"`
	// UserCode is the one-time code that the user types on the link's page
	// (a device login); empty when the program waits for an answer instead.
	UserCode string `json:"user_code,omitempty"`
}

// Sealed is a waiting delivery (standard base64 of an age file).
type Sealed struct {
	RequestID string `json:"request_id"`
	Sealed    string `json:"sealed"`
}

// State is the body of PUT .../sign-in/state.
type State struct {
	State     string `json:"state"`
	Connected bool   `json:"connected"`
	Reason    string `json:"reason"`
	StartID   string `json:"start_id,omitempty"`
}

// StatusError is an HTTP error answer of Hive. It holds no response body.
type StatusError struct {
	Op     string
	Status int
}

func (e *StatusError) Error() string { return fmt.Sprintf("hive %s: HTTP %d", e.Op, e.Status) }

// API is what the keeper needs of Hive.
type API interface {
	SignIns(ctx context.Context) ([]Account, error)
	PutRequest(ctx context.Context, account string, r Request) error
	GetSealed(ctx context.Context, account string) (Sealed, bool, error)
	PutState(ctx context.Context, account string, s State) error
}
