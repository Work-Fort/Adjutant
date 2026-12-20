// SPDX-License-Identifier: Apache-2.0

package auth

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"filippo.io/age"
)

// PlanScope is the permission to use the ChatGPT plan with the access token.
const PlanScope = "chatgpt.tokens.use.direct"

// maxSealedBytes is the largest delivery Hive accepts.
const maxSealedBytes = 64 << 10

// deliveryError is a refused delivery. Its text is safe for Hive and the log:
// it never holds token contents.
type deliveryError struct{ reason string }

func (e *deliveryError) Error() string { return e.reason }

func refuse(format string, args ...any) error {
	return &deliveryError{fmt.Sprintf(format, args...)}
}

// delivery is the decrypted sign-in from the app (format #workfort#810).
type delivery struct {
	Version           *int            `json:"version"`
	Kind              string          `json:"kind"`
	APIKey            string          `json:"api_key"`
	RequestID         string          `json:"request_id"`
	AccountID         string          `json:"account_id"`
	HostID            string          `json:"host_id"`
	ClientID          string          `json:"client_id"`
	AccessToken       string          `json:"access_token"`
	RefreshToken      string          `json:"refresh_token"`
	IDToken           string          `json:"id_token"`
	Scope             string          `json:"scope"`
	ExpiresAt         json.RawMessage `json:"expires_at"`
	EarliestRefreshAt json.RawMessage `json:"earliest_refresh_at"`
}

// decrypt opens sealed (standard base64 of a binary age file) with the
// request's private key and reads the version of its content.
func decrypt(sealed string, req *pendingRequest) (*delivery, error) {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(sealed))
	if err != nil {
		return nil, refuse("the delivery is not standard base64")
	}
	if len(raw) > maxSealedBytes {
		return nil, refuse("the delivery is too large")
	}
	identity, err := age.ParseX25519Identity(req.PrivateKey)
	if err != nil {
		return nil, fmt.Errorf("the request's private key is unusable: %w", err)
	}
	r, err := age.Decrypt(bytes.NewReader(raw), identity)
	if err != nil {
		return nil, refuse("the delivery cannot be decrypted with the request's key")
	}
	plain, err := io.ReadAll(io.LimitReader(r, maxSealedBytes+1))
	if err != nil {
		return nil, refuse("the delivery cannot be decrypted with the request's key")
	}
	if len(plain) > maxSealedBytes {
		return nil, refuse("the delivery is too large")
	}
	var d delivery
	if err := json.Unmarshal(plain, &d); err != nil {
		return nil, refuse("the delivery is not a JSON object")
	}
	switch {
	case d.Version == nil:
		return nil, refuse("the delivery has no version")
	case *d.Version != 1:
		return nil, refuse("the delivery has version %d; only version 1 is supported", *d.Version)
	}
	return &d, nil
}

// APIKeyKind is the kind field of a delivery of an API key.
const APIKeyKind = "api-key"

// maxAPIKeyBytes is the longest API key the keeper takes.
const maxAPIKeyBytes = 8 << 10

// openAPIKeyDelivery decrypts sealed and checks it against the request, the
// account and the host. kind is the account's kind in Hive. It returns the
// key to keep. Its errors never hold the key.
func openAPIKeyDelivery(sealed string, req *pendingRequest, account, hostID, kind string) (*signIn, error) {
	d, err := decrypt(sealed, req)
	if err != nil {
		return nil, err
	}
	switch {
	case d.Kind == "" && d.APIKey == "":
		return nil, refuse("the delivery is a ChatGPT sign-in, but this account takes an API key")
	case d.Kind != APIKeyKind:
		return nil, refuse("the delivery has kind %q; this account takes %q", d.Kind, APIKeyKind)
	case strings.TrimSpace(d.RequestID) == "":
		return nil, refuse("the delivery has no request_id")
	case strings.TrimSpace(d.AccountID) == "":
		return nil, refuse("the delivery has no account_id")
	case strings.TrimSpace(d.HostID) == "":
		return nil, refuse("the delivery has no host_id")
	case d.RequestID != req.RequestID:
		return nil, refuse("the delivery is for another request")
	case d.AccountID != account:
		return nil, refuse("the delivery is for another account")
	case d.HostID != hostID:
		return nil, refuse("the delivery is for another host")
	}
	key := strings.TrimSpace(d.APIKey)
	if err := checkAPIKey(key); err != nil {
		return nil, err
	}
	return &signIn{RequestID: d.RequestID, AccountID: d.AccountID, HostID: d.HostID, Kind: kind, APIKey: key}, nil
}

// checkAPIKey refuses a key that is empty or has spaces, line breaks or
// control characters inside.
func checkAPIKey(key string) error {
	switch {
	case key == "":
		return refuse("the delivery has no api_key")
	case len(key) > maxAPIKeyBytes:
		return refuse("the api_key is too long")
	}
	for _, r := range key {
		if unicode.IsSpace(r) || unicode.IsControl(r) || r == unicode.ReplacementChar {
			return refuse("the api_key has spaces, line breaks or control characters")
		}
	}
	return nil
}

// openDelivery decrypts sealed (standard base64 of a binary age file) with the
// request's private key and checks it against the request, the account and the
// host. It returns the ChatGPT sign-in to keep.
func openDelivery(sealed string, req *pendingRequest, account, hostID string) (*signIn, error) {
	dp, err := decrypt(sealed, req)
	if err != nil {
		return nil, err
	}
	d := *dp
	if d.Kind == APIKeyKind || d.APIKey != "" {
		return nil, refuse("the delivery is an API key, but this account signs in with ChatGPT")
	}
	for _, f := range []struct{ name, value string }{
		{"request_id", d.RequestID}, {"account_id", d.AccountID}, {"host_id", d.HostID},
		{"client_id", d.ClientID}, {"access_token", d.AccessToken}, {"refresh_token", d.RefreshToken},
		{"id_token", d.IDToken}, {"scope", d.Scope},
	} {
		if strings.TrimSpace(f.value) == "" {
			return nil, refuse("the delivery has no %s", f.name)
		}
	}
	expiresAt, err := parseTime(d.ExpiresAt)
	if err != nil || expiresAt.IsZero() {
		return nil, refuse("the delivery has no valid expires_at")
	}
	earliest, err := parseTime(d.EarliestRefreshAt)
	if err != nil {
		return nil, refuse("the delivery has an invalid earliest_refresh_at")
	}
	switch {
	case d.RequestID != req.RequestID:
		return nil, refuse("the delivery is for another request")
	case d.AccountID != account:
		return nil, refuse("the delivery is for another account")
	case d.HostID != hostID:
		return nil, refuse("the delivery is for another host")
	case !slices.Contains(strings.Fields(d.Scope), PlanScope):
		return nil, refuse("the sign-in has no permission to use the ChatGPT plan (%s)", PlanScope)
	}
	sub, err := jwtSubject(d.IDToken)
	if err != nil {
		return nil, refuse("the ID token has no subject")
	}
	return &signIn{
		RequestID:         d.RequestID,
		AccountID:         d.AccountID,
		HostID:            d.HostID,
		ClientID:          strings.TrimSpace(d.ClientID),
		Subject:           sub,
		AccessToken:       strings.TrimSpace(d.AccessToken),
		RefreshToken:      strings.TrimSpace(d.RefreshToken),
		IDToken:           strings.TrimSpace(d.IDToken),
		Scope:             d.Scope,
		ExpiresAt:         expiresAt,
		EarliestRefreshAt: earliest,
	}, nil
}

// jwtClaims returns the claims of a JWT without verifying its signature: the
// app verified the ID token, and the keeper only reads it.
func jwtClaims(token string) (map[string]any, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil, errors.New("not a JWT")
	}
	payload, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return nil, errors.New("not a JWT")
	}
	var claims map[string]any
	if err := json.Unmarshal(payload, &claims); err != nil {
		return nil, errors.New("not a JWT")
	}
	return claims, nil
}

// jwtSubject returns the sub claim of an ID token.
func jwtSubject(token string) (string, error) {
	claims, err := jwtClaims(token)
	if err != nil {
		return "", err
	}
	sub, _ := claims["sub"].(string)
	if strings.TrimSpace(sub) == "" {
		return "", errors.New("no sub claim")
	}
	return sub, nil
}

// jwtExpiry returns the exp claim of a JWT, or zero.
func jwtExpiry(token string) time.Time {
	claims, err := jwtClaims(token)
	if err != nil {
		return time.Time{}
	}
	if exp, ok := claims["exp"].(float64); ok && exp > 0 {
		return time.Unix(int64(exp), 0).UTC()
	}
	return time.Time{}
}

// parseTime reads a time given as RFC 3339 text or as Unix seconds. Missing
// and null give zero.
func parseTime(raw json.RawMessage) (time.Time, error) {
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "null" {
		return time.Time{}, nil
	}
	if strings.HasPrefix(s, `"`) {
		var text string
		if err := json.Unmarshal(raw, &text); err != nil {
			return time.Time{}, err
		}
		text = strings.TrimSpace(text)
		if text == "" {
			return time.Time{}, nil
		}
		if t, err := time.Parse(time.RFC3339Nano, text); err == nil {
			return t.UTC(), nil
		}
		s = text
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || f <= 0 {
		return time.Time{}, fmt.Errorf("invalid time %q", s)
	}
	return time.Unix(int64(f), 0).UTC(), nil
}
