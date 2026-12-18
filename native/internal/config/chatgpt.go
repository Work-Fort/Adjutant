// SPDX-License-Identifier: Apache-2.0

package config

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// ChatGPTTokenScope is the OAuth scope a ChatGPT access token needs for token
// sharing (https://developers.openai.com/siwc/token-sharing-open-source).
const ChatGPTTokenScope = "chatgpt.tokens.use.direct"

// ErrNotPlanCredential marks a credential that is not a ChatGPT plan access
// token: an OpenAI API key, which would bill the requests separately, or a
// token without the token sharing scope.
var ErrNotPlanCredential = errors.New("the credential is not a ChatGPT plan access token")

// CheckPlanCredential refuses a credential that must not serve a ChatGPT plan:
// an OpenAI API key (sk-…), or a JWT whose scope or scp claim lacks
// ChatGPTTokenScope. Opaque tokens and JWTs without a scope claim pass; the
// keeper checks the scope when it receives and renews the token. The error
// never repeats the credential.
func CheckPlanCredential(key string) error {
	key = strings.TrimSpace(key)
	if strings.HasPrefix(key, "sk-") {
		return fmt.Errorf("%w: it is an OpenAI API key, which is never used for a ChatGPT plan", ErrNotPlanCredential)
	}
	scopes, ok := jwtScopes(key)
	if ok {
		for _, s := range scopes {
			if s == ChatGPTTokenScope {
				return nil
			}
		}
		return fmt.Errorf("%w: its scope does not include %s", ErrNotPlanCredential, ChatGPTTokenScope)
	}
	return nil
}

// jwtScopes returns the scopes in the scope or scp claim of a JWT, and whether
// the token is a JWT with such a claim.
func jwtScopes(token string) ([]string, bool) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil, false
	}
	payload, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return nil, false
	}
	var claims map[string]json.RawMessage
	if err := json.Unmarshal(payload, &claims); err != nil {
		return nil, false
	}
	var scopes []string
	found := false
	for _, name := range []string{"scope", "scp"} {
		raw, ok := claims[name]
		if !ok {
			continue
		}
		found = true
		var s string
		if json.Unmarshal(raw, &s) == nil {
			scopes = append(scopes, strings.Fields(s)...)
			continue
		}
		var list []string
		if json.Unmarshal(raw, &list) == nil {
			for _, v := range list {
				scopes = append(scopes, strings.Fields(v)...)
			}
		}
	}
	return scopes, found
}
