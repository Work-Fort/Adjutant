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
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/Work-Fort/Adjutant/acp/internal/config"
)

const maxResponseBytes = 1 << 20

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

// Client is the HTTP implementation of API, with the keeper's own identity.
type Client struct {
	http  *http.Client
	base  string
	token string
}

// NewClient returns a client for the Hive at baseURL.
func NewClient(baseURL, token string, tlsCfg config.TLSConfig) (*Client, error) {
	transport := &http.Transport{}
	if tlsCfg.Enabled() {
		tc, err := config.BuildTLSConfig(tlsCfg)
		if err != nil {
			return nil, err
		}
		transport.TLSClientConfig = tc
	}
	return &Client{
		http:  &http.Client{Transport: transport, Timeout: 10 * time.Second},
		base:  strings.TrimRight(baseURL, "/") + "/v1/catalog",
		token: token,
	}, nil
}

func (c *Client) signInPath(account, tail string) string {
	return "/accounts/" + url.PathEscape(account) + "/sign-in" + tail
}

// SignIns returns the accounts whose keeper is the caller. An answer that is
// not clearly a list is an error, never an empty list.
func (c *Client) SignIns(ctx context.Context) ([]Account, error) {
	_, body, err := c.do(ctx, http.MethodGet, "/sign-ins", nil)
	if err != nil {
		return nil, err
	}
	return parseAccounts(body)
}

func parseAccounts(body []byte) ([]Account, error) {
	malformed := func(why string) ([]Account, error) {
		return nil, fmt.Errorf("hive get sign-ins: malformed answer: %s", why)
	}
	raw := json.RawMessage(bytes.TrimSpace(body))
	if bytes.HasPrefix(raw, []byte("{")) {
		var object map[string]json.RawMessage
		if json.Unmarshal(raw, &object) != nil {
			return malformed("not JSON")
		}
		raw = nil
		for _, key := range []string{"sign_ins", "accounts", "items"} {
			if v, ok := object[key]; ok {
				raw = v
				break
			}
		}
	}
	if !bytes.HasPrefix(raw, []byte("[")) {
		return malformed("no list")
	}
	var list []Account
	if json.Unmarshal(raw, &list) != nil {
		return malformed("not a list of accounts")
	}
	seen := map[string]bool{}
	for _, a := range list {
		if a.Account == "" || a.Kind == "" {
			return malformed("an entry has no account or kind")
		}
		if seen[a.Account] {
			return malformed("an account is listed twice")
		}
		seen[a.Account] = true
	}
	return list, nil
}

// PutRequest opens the request; the same request again is accepted.
func (c *Client) PutRequest(ctx context.Context, account string, r Request) error {
	_, _, err := c.do(ctx, http.MethodPut, c.signInPath(account, "/request"), r)
	return err
}

// GetSealed returns the waiting delivery; found is false for HTTP 204.
func (c *Client) GetSealed(ctx context.Context, account string) (Sealed, bool, error) {
	status, body, err := c.do(ctx, http.MethodGet, c.signInPath(account, "/sealed"), nil)
	if err != nil || status == http.StatusNoContent {
		return Sealed{}, false, err
	}
	var s Sealed
	if err := json.Unmarshal(body, &s); err != nil {
		return Sealed{}, false, fmt.Errorf("hive get sealed: malformed answer")
	}
	if s.RequestID == "" && s.Sealed == "" {
		return Sealed{}, false, nil
	}
	return s, true, nil
}

// PutState reports the state of the sign-in.
func (c *Client) PutState(ctx context.Context, account string, s State) error {
	_, _, err := c.do(ctx, http.MethodPut, c.signInPath(account, "/state"), s)
	return err
}

// do never puts the URL path's account or any body into its errors.
func (c *Client) do(ctx context.Context, method, path string, payload any) (int, []byte, error) {
	op := strings.ToLower(method) + " " + opName(path)
	var reader io.Reader
	if payload != nil {
		data, err := json.Marshal(payload)
		if err != nil {
			return 0, nil, fmt.Errorf("hive %s: encode request", op)
		}
		reader = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, reader)
	if err != nil {
		return 0, nil, fmt.Errorf("hive %s: bad request", op)
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		// url.Error would quote the URL; keep only the cause's class.
		if ctx.Err() != nil {
			return 0, nil, fmt.Errorf("hive %s: %w", op, ctx.Err())
		}
		return 0, nil, fmt.Errorf("hive %s: the request failed", op)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return resp.StatusCode, nil, fmt.Errorf("hive %s: read response failed", op)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return resp.StatusCode, nil, &StatusError{Op: op, Status: resp.StatusCode}
	}
	return resp.StatusCode, body, nil
}

func opName(path string) string {
	switch {
	case strings.HasSuffix(path, "/request"):
		return "sign-in/request"
	case strings.HasSuffix(path, "/sealed"):
		return "sign-in/sealed"
	case strings.HasSuffix(path, "/state"):
		return "sign-in/state"
	}
	return strings.TrimPrefix(path, "/")
}
