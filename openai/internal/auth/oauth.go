// SPDX-License-Identifier: Apache-2.0

package auth

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Defaults of the OpenAI sign-in
// (https://developers.openai.com/siwc/token-sharing-open-source/self-hosted-vms).
const (
	DefaultTokenURL = "https://auth.openai.com/api/accounts/oauth/token"
	DefaultResource = "https://api.openai.com/v1"
)

// terminalCodes mean that the refresh token can never be used again: the user
// has to sign in again.
var terminalCodes = []string{"invalid_grant", "refresh_token_expired", "refresh_token_invalidated", "refresh_token_reused"}

// refreshError is a refused or failed renewal. Its text never holds tokens or
// a provider body, only the HTTP status and a short error code.
type refreshError struct {
	status   int
	code     string
	terminal bool
	err      error
}

func (e *refreshError) Error() string {
	switch {
	case e.err != nil:
		return "token request failed: " + e.err.Error()
	case e.code != "":
		return fmt.Sprintf("token endpoint answered HTTP %d %s", e.status, e.code)
	default:
		return fmt.Sprintf("token endpoint answered HTTP %d", e.status)
	}
}

// tokenAnswer is a renewal from the token endpoint.
type tokenAnswer struct {
	accessToken       string
	refreshToken      string // "" = keep the old one
	idToken           string
	scope             string
	expiresAt         time.Time
	earliestRefreshAt time.Time
}

// refreshTokens renews s with its refresh token. One renewal at a time: the
// keeper calls it from its only loop.
func refreshTokens(ctx context.Context, client *http.Client, tokenURL, resource string, s *signIn, now time.Time) (tokenAnswer, error) {
	form := url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {s.RefreshToken},
		"client_id":     {s.ClientID},
		"resource":      {resource},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return tokenAnswer{}, &refreshError{err: err}
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return tokenAnswer{}, &refreshError{err: redactURLError(err)}
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return tokenAnswer{}, &refreshError{status: resp.StatusCode, err: fmt.Errorf("read answer: HTTP %d", resp.StatusCode)}
	}

	var answer struct {
		AccessToken       string          `json:"access_token"`
		RefreshToken      string          `json:"refresh_token"`
		IDToken           string          `json:"id_token"`
		Scope             string          `json:"scope"`
		ExpiresIn         json.Number     `json:"expires_in"`
		EarliestRefreshAt json.RawMessage `json:"earliest_refresh_at"`
	}
	decodeErr := json.Unmarshal(body, &answer)
	if resp.StatusCode != http.StatusOK {
		code := errorCode(body)
		return tokenAnswer{}, &refreshError{
			status:   resp.StatusCode,
			code:     code,
			terminal: resp.StatusCode >= 400 && resp.StatusCode < 500 && slices.Contains(terminalCodes, code),
		}
	}
	if decodeErr != nil || strings.TrimSpace(answer.AccessToken) == "" {
		return tokenAnswer{}, &refreshError{status: resp.StatusCode, code: "no_access_token"}
	}
	out := tokenAnswer{
		accessToken:  strings.TrimSpace(answer.AccessToken),
		refreshToken: strings.TrimSpace(answer.RefreshToken),
		idToken:      strings.TrimSpace(answer.IDToken),
		scope:        strings.TrimSpace(answer.Scope),
	}
	if secs, err := answer.ExpiresIn.Float64(); err == nil && secs > 0 {
		out.expiresAt = now.Add(time.Duration(secs * float64(time.Second)))
	} else if exp := jwtExpiry(out.accessToken); !exp.IsZero() {
		out.expiresAt = exp
	} else {
		out.expiresAt = now.Add(time.Hour)
	}
	out.earliestRefreshAt, _ = parseTime(answer.EarliestRefreshAt)
	return out, nil
}

var safeCode = regexp.MustCompile(`^[A-Za-z0-9_.\-]{1,80}$`)

// errorCode returns the OAuth error code of an error answer, such as
// invalid_grant or refresh_token_reused, or "". It reads "error" as text or as
// an object with "code" or "type", and a top-level "code".
func errorCode(body []byte) string {
	var answer struct {
		Error json.RawMessage `json:"error"`
		Code  string          `json:"code"`
	}
	if json.Unmarshal(body, &answer) != nil {
		return ""
	}
	var candidates []string
	var text string
	if json.Unmarshal(answer.Error, &text) == nil {
		candidates = append(candidates, text)
	} else {
		var obj struct {
			Code string `json:"code"`
			Type string `json:"type"`
		}
		if json.Unmarshal(answer.Error, &obj) == nil {
			candidates = append(candidates, obj.Code, obj.Type)
		}
	}
	candidates = append(candidates, answer.Code)
	// A specific code is better than the generic invalid_grant.
	for _, c := range candidates {
		if slices.Contains(terminalCodes[1:], c) {
			return c
		}
	}
	for _, c := range candidates {
		if safeCode.MatchString(c) {
			return c
		}
	}
	return ""
}

// redactURLError drops the URL from a transport error; the error stays
// recognisable.
func redactURLError(err error) error {
	if ue, ok := err.(*url.Error); ok {
		return fmt.Errorf("%s: %w", ue.Op, ue.Err)
	}
	return err
}
