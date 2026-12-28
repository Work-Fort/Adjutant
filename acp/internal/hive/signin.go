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

	"github.com/Work-Fort/Adjutant/acp/internal/config"
	"github.com/Work-Fort/Adjutant/acp/internal/protoread"
	"github.com/Work-Fort/Adjutant/acp/internal/signin"
)

// maxSignInBytes bounds an answer of Hive's sign-in calls.
const maxSignInBytes = 1 << 20

// SignInClient is the HTTP implementation of signin.API, with the keeper's own identity.
type SignInClient struct {
	http  *http.Client
	base  string
	token string
}

// NewSignInClient returns a client for the Hive at baseURL.
func NewSignInClient(baseURL, token string, tlsCfg config.TLSConfig) (*SignInClient, error) {
	httpClient, err := newHTTPClient(tlsCfg)
	if err != nil {
		return nil, err
	}
	return &SignInClient{http: httpClient, base: strings.TrimRight(baseURL, "/") + "/v1/catalog", token: token}, nil
}

func (c *SignInClient) signInPath(account, tail string) string {
	return "/accounts/" + url.PathEscape(account) + "/sign-in" + tail
}

// SignIns returns the accounts whose keeper is the caller. An answer that is
// not clearly a list is an error, never an empty list.
func (c *SignInClient) SignIns(ctx context.Context) ([]signin.Account, error) {
	_, body, err := c.do(ctx, http.MethodGet, "/sign-ins", nil)
	if err != nil {
		return nil, err
	}
	return parseSignIns(body)
}

// parseSignIns reads the list, bare or as the field sign_ins (Hive's
// ListSignInsResponse), accounts or items of an object. Each entry is a
// workfort.hive.v1.KeptSignIn; a field of an entry that does not decode is
// left out. Its errors never quote the answer.
func parseSignIns(body []byte) ([]signin.Account, error) {
	malformed := func(why string) ([]signin.Account, error) {
		return nil, fmt.Errorf("hive get sign-ins: malformed answer: %s", why)
	}
	items, ok := protoread.List(body, "sign_ins", "accounts", "items")
	if !ok {
		return malformed("no list")
	}
	list := make([]signin.Account, 0, len(items))
	seen := map[string]bool{}
	for _, item := range items {
		var in hivev1.KeptSignIn
		if _, err := protoread.Decode(item, &in); err != nil {
			return malformed("not a list of accounts")
		}
		a := signin.Account{
			Account:       in.GetAccount(),
			Kind:          in.GetKind(),
			CredentialRef: in.GetCredentialRef(),
			State:         in.GetState(),
			Connected:     in.GetConnected(),
			StartID:       in.GetStartId(),
		}
		if a.Account == "" || a.Kind == "" {
			return malformed("an entry has no account or kind")
		}
		if seen[a.Account] {
			return malformed("an account is listed twice")
		}
		seen[a.Account] = true
		list = append(list, a)
	}
	return list, nil
}

// PutRequest opens the request; the same request again is accepted.
func (c *SignInClient) PutRequest(ctx context.Context, account string, r signin.Request) error {
	_, _, err := c.do(ctx, http.MethodPut, c.signInPath(account, "/request"), r)
	return err
}

// GetSealed returns the waiting delivery; found is false for HTTP 204.
func (c *SignInClient) GetSealed(ctx context.Context, account string) (signin.Sealed, bool, error) {
	status, body, err := c.do(ctx, http.MethodGet, c.signInPath(account, "/sealed"), nil)
	if err != nil || status == http.StatusNoContent {
		return signin.Sealed{}, false, err
	}
	var in hivev1.SealedSignIn
	if _, err := protoread.Decode(body, &in); err != nil {
		return signin.Sealed{}, false, fmt.Errorf("hive get sealed: malformed answer")
	}
	s := signin.Sealed{RequestID: in.GetRequestId(), Sealed: in.GetSealed()}
	if s.RequestID == "" && s.Sealed == "" {
		return signin.Sealed{}, false, nil
	}
	return s, true, nil
}

// PutState reports the state of the sign-in.
func (c *SignInClient) PutState(ctx context.Context, account string, s signin.State) error {
	_, _, err := c.do(ctx, http.MethodPut, c.signInPath(account, "/state"), s)
	return err
}

// do never puts the URL path's account or any body into its errors.
func (c *SignInClient) do(ctx context.Context, method, path string, payload any) (int, []byte, error) {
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
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxSignInBytes))
	if err != nil {
		return resp.StatusCode, nil, fmt.Errorf("hive %s: read response failed", op)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return resp.StatusCode, nil, &signin.StatusError{Op: op, Status: resp.StatusCode}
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
