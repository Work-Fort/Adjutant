// SPDX-License-Identifier: Apache-2.0

package auth

import (
	"context"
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

// keyRefusedError: the provider refused the API key (HTTP 401 or 403).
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

// httpKeyCheck reads the provider's model list with the key. 401 and 403
// refuse the key. Nothing of the answer or the key is in its errors.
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
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		switch {
		case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
			return &keyRefusedError{resp.StatusCode}
		case resp.StatusCode < 200 || resp.StatusCode >= 300:
			return fmt.Errorf("model list request: HTTP %d", resp.StatusCode)
		}
		return nil
	}
}
