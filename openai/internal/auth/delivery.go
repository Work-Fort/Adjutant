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

// openDelivery decrypts sealed (standard base64 of a binary age file) with the
// request's private key and checks it against the request, the account and the
// host. It returns the sign-in to keep.
func openDelivery(sealed string, req *pendingRequest, account, hostID string) (*signIn, error) {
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
