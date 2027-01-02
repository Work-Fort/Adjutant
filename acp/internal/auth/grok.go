// SPDX-License-Identifier: Apache-2.0

package auth

import (
	"errors"
	"fmt"
	"path/filepath"
	"time"
)

// GrokRefreshLead is the least time before the expiry at which a Grok sign-in
// is renewed. The CLI stops using an access token 5 minutes before it expires,
// so the workers need the next one earlier than that.
const GrokRefreshLead = 10 * time.Minute

// GrokFormat is the auth.json of the Grok Build CLI: one sign-in per scope
// (issuer and client), with key, refresh_token and expires_at.
var GrokFormat = &Format{
	name: "Grok",
	loginHint: func(dir string) string {
		return fmt.Sprintf("GROK_HOME=%s grok login --device-auth", filepath.Clean(dir))
	},
	parse: parseGrokCredentials,
}

// parseGrokCredentials accepts only a file with exactly one sign-in of a
// subscription. An API key in it, or a second sign-in, is refused: nothing but
// that one account's sign-in may be shared.
func parseGrokCredentials(raw []byte) (credentials, error) {
	root, err := decodeJSONMap(raw)
	if err != nil {
		return credentials{}, errors.New("not a JSON object") // the cause can quote the file
	}
	if len(root) != 1 {
		return credentials{}, fmt.Errorf("expected one sign-in, found %d", len(root))
	}
	worker := cloneMap(root)
	for scope := range worker {
		entry, ok := nestedMap(worker, scope)
		if !ok || stringField(entry, "auth_mode") != "oidc" {
			return credentials{}, errors.New("not the sign-in of a subscription")
		}
		c := credentials{
			access:  stringField(entry, "key") != "",
			refresh: stringField(entry, "refresh_token") != "",
			worker:  worker,
		}
		if t, err := time.Parse(time.RFC3339, stringField(entry, "expires_at")); err == nil {
			c.expiresAt = t.UTC()
		}
		delete(entry, "refresh_token")
		return c, nil
	}
	return credentials{}, errors.New("no sign-in")
}

// StripGrokCredentials returns the copy of a Grok sign-in for workers: without
// the refresh token, which changes with every use.
func StripGrokCredentials(raw []byte) ([]byte, error) {
	c, err := parseGrokCredentials(raw)
	if err != nil {
		return nil, err
	}
	return encodeJSONMap(c.worker)
}

// GrokExpiry returns the access token's expiry of a Grok sign-in. ok is false
// when the file has no usable expiry.
func GrokExpiry(raw []byte) (time.Time, bool) {
	c, err := parseGrokCredentials(raw)
	return c.expiresAt, err == nil && !c.expiresAt.IsZero()
}

// ValidGrokSignIn reports whether raw is a complete sign-in of a subscription:
// with a valid access token and a refresh token to renew it.
func ValidGrokSignIn(raw []byte, now time.Time) bool {
	c, err := parseGrokCredentials(raw)
	return err == nil && c.access && c.refresh && c.expiresAt.After(now)
}
