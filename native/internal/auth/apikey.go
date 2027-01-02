// SPDX-License-Identifier: Apache-2.0

package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/Work-Fort/Adjutant/native/internal/config"
)

// neverExpires is the end of life that an API key gets in the share: it has
// none.
var neverExpires = time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC)

// keyRefusedError: the provider refused the API key (HTTP 401 or 403, or 400
// from Google or xAI).
type keyRefusedError struct{ status int }

func (e *keyRefusedError) Error() string {
	return fmt.Sprintf("the provider refused the key (HTTP %d)", e.status)
}

// checkAPIKey asks the provider whether it accepts key before it is stored.
// reason is not empty when the key is refused: it is safe to show the user.
// retry is true when the check was cut short by the end of the keeper. Every
// other failure (network, server error, a server without a model list) lets
// the key be stored.
func (k *Keeper) checkAPIKey(ctx context.Context, key string) (reason string, retry bool) {
	kind, base := k.accountKind(), k.baseURL()
	if kind == KindOpenAICompat && base == "" {
		k.logOnce("check", "the key is stored without a check: the account has no base_url")
		return "", false
	}
	cctx, cancel := context.WithTimeout(ctx, k.cfg.RefreshTimeout)
	err := k.cfg.CheckKey(cctx, kind, base, key)
	cancel()
	if err == nil {
		k.clearLog("check")
		return "", false
	}
	var refused *keyRefusedError
	switch {
	case errors.As(err, &refused):
		return fmt.Sprintf("The provider refused the API key (HTTP %d). Check the key and enter it again.", refused.status), false
	case ctx.Err() != nil:
		return "", true
	}
	k.logOnce("check", "could not check the key with the provider; storing it anyway: %v", redact(err, key))
	return "", false
}

// redact hides key in the text of err.
func redact(err error, key string) error {
	if err == nil || key == "" {
		return err
	}
	return &redactedError{err, key}
}

// defaultAPIBase is the provider's address for an account without a base_url.
func defaultAPIBase(kind string) string {
	switch kind {
	case KindAnthropicAPI:
		return config.AnthropicBaseURL
	case KindGoogleAPI:
		return config.GoogleOpenAIBaseURL
	case KindXAIAPI:
		return config.XAIBaseURL
	}
	return ""
}

// modelsURL is the address of the provider's model list.
func modelsURL(kind, baseURL string) (string, error) {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" {
		base = defaultAPIBase(kind)
	}
	if base == "" {
		return "", errors.New("no base URL")
	}
	if err := config.ValidateBaseURL(base); err != nil {
		return "", err
	}
	// As in the runner (provider xai), the key never goes to another host.
	if kind == KindXAIAPI && base != config.XAIBaseURL {
		return "", fmt.Errorf("accounts of kind %s only use %s", kind, config.XAIBaseURL)
	}
	if kind == KindAnthropicAPI {
		return base + "/v1/models?limit=1", nil
	}
	return base + "/models", nil
}

// sameOrigin lets a client follow a redirect only within the origin that the
// key was sent to.
func sameOrigin(req *http.Request, via []*http.Request) error {
	if len(via) >= 3 || req.URL.Host != via[0].URL.Host || req.URL.Scheme != via[0].URL.Scheme {
		return http.ErrUseLastResponse
	}
	return nil
}

// googleInvalidArgument reports whether body is Google's INVALID_ARGUMENT
// error. Google answers a wrong key with it and HTTP 400, not 401; the model
// list request has no other argument. Other 400s, such as FAILED_PRECONDITION
// for an unsupported location, say nothing about the key.
func googleInvalidArgument(body []byte) bool {
	type answer struct {
		Error struct {
			Status string `json:"status"`
		} `json:"error"`
	}
	var one answer
	if json.Unmarshal(body, &one) == nil {
		return one.Error.Status == "INVALID_ARGUMENT"
	}
	var list []answer // some Google endpoints wrap the error in a list
	return json.Unmarshal(body, &list) == nil && len(list) > 0 && list[0].Error.Status == "INVALID_ARGUMENT"
}

// xaiWrongKey reports whether body is xAI's answer to a wrong key, which has
// HTTP 400, not 401 (seen live on 2027-01-02). Its code, invalid-argument, is
// not specific to the key, so the text decides.
func xaiWrongKey(body []byte) bool {
	var answer struct {
		Error string `json:"error"`
	}
	return json.Unmarshal(body, &answer) == nil &&
		strings.Contains(strings.ToLower(answer.Error), "incorrect api key")
}

// httpKeyCheck reads the provider's model list with the key. 401 and 403, and
// the 400 of Google and xAI for a wrong key, refuse the key. Nothing of the answer or the key is in its errors.
func httpKeyCheck(client *http.Client) func(ctx context.Context, kind, baseURL, key string) error {
	c := *client
	c.CheckRedirect = sameOrigin
	return func(ctx context.Context, kind, baseURL, key string) error {
		u, err := modelsURL(kind, baseURL)
		if err != nil {
			return err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return err
		}
		req.Header.Set("Accept", "application/json")
		if kind == KindAnthropicAPI {
			req.Header.Set("x-api-key", key)
			req.Header.Set("anthropic-version", "2023-06-01")
		} else {
			req.Header.Set("Authorization", "Bearer "+key)
		}
		resp, err := c.Do(req)
		if err != nil {
			var ue *url.Error
			if errors.As(err, &ue) {
				err = ue.Err // without the URL
			}
			return fmt.Errorf("model list request: %w", err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		switch {
		case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden,
			kind == KindGoogleAPI && resp.StatusCode == http.StatusBadRequest && googleInvalidArgument(body),
			kind == KindXAIAPI && resp.StatusCode == http.StatusBadRequest && xaiWrongKey(body):
			return &keyRefusedError{resp.StatusCode}
		case resp.StatusCode < 200 || resp.StatusCode >= 300:
			return fmt.Errorf("model list request: HTTP %d", resp.StatusCode)
		}
		return nil
	}
}
