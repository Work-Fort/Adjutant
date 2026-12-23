// SPDX-License-Identifier: Apache-2.0

package hive

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	hivev1 "github.com/Work-Fort/Proto/gen/go/workfort/hive/v1"

	"github.com/Work-Fort/Adjutant/native/internal/config"
	"github.com/Work-Fort/Adjutant/native/internal/protoread"
)

// Sign-in states the keeper reports to Hive.
const (
	SignInRequired  = "sign_in_required"
	SignInConnected = "connected"
	SignInFailed    = "failed"
)

// SignInRequest is the keeper's open request for a ChatGPT sign-in: the app
// signs the user in for HostID and encrypts the result to PublicKey (age,
// X25519). None of it is secret.
type SignInRequest struct {
	Version   int    `json:"version"`
	RequestID string `json:"request_id"`
	AccountID string `json:"account_id"`
	PublicKey string `json:"public_key"`
	HostID    string `json:"host_id"`
	ExpiresAt string `json:"expires_at"`
	// ClientID and Subject (the sub of the earlier ID token) are set when
	// the keeper already has a sign-in, so that the user signs in again
	// with the same registration and the same ChatGPT account.
	ClientID string `json:"client_id,omitempty"`
	Subject  string `json:"subject,omitempty"`
}

// SealedSignIn is a delivered sign-in: Sealed is standard base64 of a binary
// age file for the request's public key.
type SealedSignIn struct {
	RequestID string `json:"request_id"`
	Sealed    string `json:"sealed"`
}

// SignInState is the keeper's report. With a RequestID, Hive closes that
// request and deletes its encrypted copy. Reason never holds token contents.
type SignInState struct {
	State     string `json:"state"`
	Connected bool   `json:"connected"`
	Reason    string `json:"reason"`
	RequestID string `json:"request_id,omitempty"`
}

// StatusError is an HTTP error answer of Hive. It holds no response body.
type StatusError struct {
	Op     string
	Status int
}

func (e *StatusError) Error() string { return fmt.Sprintf("hive %s: HTTP %d", e.Op, e.Status) }

// SignInClient calls /v1/catalog/accounts/{account}/sign-in with the keeper's
// own Hive identity.
type SignInClient struct {
	http     *http.Client
	endpoint string
	token    string
}

// NewSignInClient returns a client for account at the Hive at baseURL.
func NewSignInClient(baseURL, token string, tlsCfg config.TLSConfig, account string) (*SignInClient, error) {
	httpClient, err := newHTTPClient(tlsCfg)
	if err != nil {
		return nil, err
	}
	return &SignInClient{
		http:     httpClient,
		endpoint: strings.TrimRight(baseURL, "/") + "/v1/catalog/accounts/" + url.PathEscape(account) + "/sign-in",
		token:    token,
	}, nil
}

// PutRequest opens or replaces the open request. Replacing drops a delivery
// that was not collected: call GetSealed first.
func (c *SignInClient) PutRequest(ctx context.Context, r SignInRequest) error {
	_, _, err := c.do(ctx, http.MethodPut, "/request", r)
	return err
}

// GetSealed returns the waiting delivery; found is false when there is none
// (HTTP 204). Reading does not delete it.
func (c *SignInClient) GetSealed(ctx context.Context) (sealed SealedSignIn, found bool, err error) {
	status, body, err := c.do(ctx, http.MethodGet, "/sealed", nil)
	if err != nil || status == http.StatusNoContent {
		return SealedSignIn{}, false, err
	}
	var in hivev1.SealedSignIn
	if _, err := protoread.Decode(body, &in); err != nil {
		return SealedSignIn{}, false, fmt.Errorf("hive get sealed: decode response: %w", err)
	}
	sealed = SealedSignIn{RequestID: in.GetRequestId(), Sealed: in.GetSealed()}
	if sealed.RequestID == "" && sealed.Sealed == "" {
		return SealedSignIn{}, false, nil
	}
	return sealed, true, nil
}

// PutState reports the state of the sign-in.
func (c *SignInClient) PutState(ctx context.Context, s SignInState) error {
	_, _, err := c.do(ctx, http.MethodPut, "/state", s)
	return err
}

// SignInAccount is one account that the calling keeper serves.
type SignInAccount struct {
	Account       string `json:"account"`
	Kind          string `json:"kind"`
	CredentialRef string `json:"credential_ref"`
	// BaseURL is the account's endpoint, if it has one; "" = the default
	// address of the provider.
	BaseURL   string `json:"base_url,omitempty"`
	State     string `json:"state"`
	Connected bool   `json:"connected"`
}

// SignInLister calls GET /v1/catalog/sign-ins with the keeper's own identity.
type SignInLister struct{ c *SignInClient }

// NewSignInLister returns a lister for the Hive at baseURL.
func NewSignInLister(baseURL, token string, tlsCfg config.TLSConfig) (*SignInLister, error) {
	httpClient, err := newHTTPClient(tlsCfg)
	if err != nil {
		return nil, err
	}
	return &SignInLister{&SignInClient{http: httpClient, endpoint: strings.TrimRight(baseURL, "/") + "/v1/catalog", token: token}}, nil
}

// SignIns returns the accounts whose keeper is the caller. An answer that is
// not clearly such a list is an error, never an empty list: the keeper stops
// serving the accounts that are missing from it.
func (l *SignInLister) SignIns(ctx context.Context) ([]SignInAccount, error) {
	_, body, err := l.c.do(ctx, http.MethodGet, "/sign-ins", nil)
	if err != nil {
		return nil, err
	}
	return parseSignIns(body)
}

// parseSignIns reads the list, bare or as the field sign_ins (Hive's
// ListSignInsResponse), accounts or items of an object. Each entry is a
// workfort.hive.v1.KeptSignIn; a field of an entry that does not decode is
// left out. Its errors never quote the answer.
func parseSignIns(body []byte) ([]SignInAccount, error) {
	malformed := func(why string) ([]SignInAccount, error) {
		return nil, fmt.Errorf("hive get sign-ins: malformed answer: %s", why)
	}
	items, ok := protoread.List(body, "sign_ins", "accounts", "items")
	if !ok {
		return malformed("no list")
	}
	accounts := make([]SignInAccount, 0, len(items))
	seen := map[string]bool{}
	for _, item := range items {
		var in hivev1.KeptSignIn
		if _, err := protoread.Decode(item, &in); err != nil {
			return malformed("not a list of accounts")
		}
		a := SignInAccount{
			Account:       in.GetAccount(),
			Kind:          in.GetKind(),
			CredentialRef: in.GetCredentialRef(),
			BaseURL:       in.GetBaseUrl(),
			State:         in.GetState(),
			Connected:     in.GetConnected(),
		}
		if a.Account == "" || a.Kind == "" {
			return malformed("an entry has no account or kind")
		}
		if seen[a.Account] {
			return malformed("an account is listed twice")
		}
		seen[a.Account] = true
		accounts = append(accounts, a)
	}
	return accounts, nil
}

func (c *SignInClient) do(ctx context.Context, method, path string, payload any) (int, []byte, error) {
	op := strings.ToLower(method) + " " + strings.TrimPrefix(path, "/")
	var reader io.Reader
	if payload != nil {
		data, err := json.Marshal(payload)
		if err != nil {
			return 0, nil, err
		}
		reader = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.endpoint+path, reader)
	if err != nil {
		return 0, nil, err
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
		return 0, nil, fmt.Errorf("hive %s: %w", op, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return resp.StatusCode, nil, fmt.Errorf("hive %s: read response: %w", op, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return resp.StatusCode, nil, &StatusError{Op: op, Status: resp.StatusCode}
	}
	return resp.StatusCode, body, nil
}
