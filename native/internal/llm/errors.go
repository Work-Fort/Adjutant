// SPDX-License-Identifier: Apache-2.0

package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// apiError is the OpenAI-style error object; Gemini adds Status
// (e.g. RESOURCE_EXHAUSTED) and google.rpc details such as RetryInfo.
type apiError struct {
	Code    any    `json:"code"`
	Type    any    `json:"type"`
	Message string `json:"message"`
	Status  string `json:"status"`
	Details []struct {
		Type       string `json:"@type"`
		RetryDelay string `json:"retryDelay"`
	} `json:"details"`
	// Reset hints of a used-up plan, kept raw until validated.
	ResetsAt        json.RawMessage `json:"resets_at"`
	ResetsInSeconds json.RawMessage `json:"resets_in_seconds"`
}

// UnmarshalJSON also takes a bare string, xAI's form: {"code":"…","error":"…"}.
func (e *apiError) UnmarshalJSON(data []byte) error {
	if len(data) > 0 && data[0] == '"' {
		*e = apiError{}
		return json.Unmarshal(data, &e.Message)
	}
	type plain apiError
	return json.Unmarshal(data, (*plain)(e))
}

// providerError is a classified non-overflow error from the endpoint.
type providerError struct {
	api        string // API named in the message ("" = chat completion)
	status     int
	code       string
	errType    string
	apiStatus  string
	message    string
	retryAfter time.Duration
	// Unvalidated reset hints from the error object (see planResets).
	resetsAt, resetsIn json.RawMessage
}

func (e *providerError) Error() string {
	var b strings.Builder
	api := e.api
	if api == "" {
		api = "chat completion"
	}
	if e.status > 0 {
		fmt.Fprintf(&b, "%s HTTP %d", api, e.status)
	} else {
		b.WriteString(api + " error")
	}
	tags := make([]string, 0, 2)
	if e.apiStatus != "" {
		tags = append(tags, e.apiStatus)
	}
	if e.code != "" && e.code != "<nil>" && e.code != strconv.Itoa(e.status) {
		tags = append(tags, e.code)
	}
	if len(tags) > 0 {
		b.WriteString(" (" + strings.Join(tags, ", ") + ")")
	}
	b.WriteString(": " + e.message)
	return b.String()
}

// retryAfterError adds how long the provider asked to wait.
type retryAfterError struct {
	error
	after time.Duration
}

func (e *retryAfterError) Unwrap() error { return e.error }

// WithRetryAfter returns err with the provider's wait, if it is known (> 0).
func WithRetryAfter(err error, after time.Duration) error {
	if after <= 0 {
		return err
	}
	return &retryAfterError{err, after}
}

// RetryAfter returns how long the provider asked to wait before another
// request, or 0 if it did not say.
func RetryAfter(err error) time.Duration {
	var hint *retryAfterError
	if errors.As(err, &hint) {
		return hint.after
	}
	var pe *providerError
	if errors.As(err, &pe) {
		return pe.retryAfter
	}
	return 0
}

// retryable reports whether the error is a rate-limit, quota, or overload error.
func (e *providerError) retryable() bool {
	if e.status == http.StatusTooManyRequests || e.status == http.StatusServiceUnavailable {
		return true
	}
	switch strings.ToUpper(e.apiStatus) {
	case "RESOURCE_EXHAUSTED", "UNAVAILABLE":
		return true
	}
	switch strings.ToLower(e.code) {
	case "429", "503", "rate_limit_exceeded", "resource_exhausted", "unavailable",
		"slow_down", "server_is_overloaded",
		codePlanUsageLimit, "subscription_sharing_usage_unavailable", "subscription_sharing_user_unavailable":
		return true
	}
	return false
}

// codePlanUsageLimit is the error code of a used-up ChatGPT plan, or of the
// plan's limit for this app.
// https://developers.openai.com/siwc/token-sharing-open-source/errors-and-recovery
const codePlanUsageLimit = "subscription_sharing_usage_limit_exceeded"

// Is makes errors.Is find ErrUnauthorized, ErrNoCredit, ErrModelNotFound and
// ErrRequestRejected.
func (e *providerError) Is(target error) bool {
	switch target {
	case ErrUnauthorized:
		return e.unauthorized()
	case ErrNoCredit:
		return e.status == http.StatusPaymentRequired || e.code == "402"
	case ErrModelNotFound:
		return e.modelNotFound()
	case ErrRequestRejected:
		return e.rejected()
	}
	return false
}

// modelNotFoundText finds an unknown model in the message of an endpoint that
// has no error code for it: "model 'x' not found" (Ollama), "The model `x` does
// not exist." (vLLM), "Model Not Exist" (DeepSeek), "x is not a valid model ID"
// and "No endpoints found for x" (OpenRouter).
var modelNotFoundText = regexp.MustCompile(`(?i)\bmodels?\b.{0,160}?\b(?:not found|not exist|doesn't exist)\b|\b(?:invalid|unknown|no such) model\b|\bnot a valid model\b|^no endpoints found for\b`)

// modelNotFound reports whether the endpoint does not know the model. A 404
// alone does not say so: the path of the base URL can also be wrong.
func (e *providerError) modelNotFound() bool {
	for _, code := range []string{e.code, e.errType} {
		switch strings.ToLower(code) {
		case "model_not_found", "invalid_model", "deploymentnotfound":
			return true
		}
	}
	switch e.status {
	case 0, http.StatusBadRequest, http.StatusNotFound, http.StatusUnprocessableEntity:
		return modelNotFoundText.MatchString(e.message)
	}
	return false
}

// statusError adds the HTTP status of an answer to an error.
type statusError struct {
	error
	status int
}

func (e *statusError) Unwrap() error { return e.error }

// WithHTTPStatus returns err with the HTTP status of the provider's answer.
func WithHTTPStatus(err error, status int) error { return &statusError{err, status} }

// HTTPStatus returns the HTTP status of the error answer in err, or 0 if there
// is none.
func HTTPStatus(err error) int {
	var se *statusError
	if errors.As(err, &se) {
		return se.status
	}
	var pe *providerError
	if errors.As(err, &pe) {
		return pe.status
	}
	return 0
}

// unauthorized reports whether the credentials were refused. A 403 alone does
// not say so: some gateways also use it for moderated prompts.
func (e *providerError) unauthorized() bool {
	if e.status == http.StatusUnauthorized {
		return true
	}
	switch strings.ToUpper(e.apiStatus) {
	case "UNAUTHENTICATED", "PERMISSION_DENIED":
		return true
	}
	switch strings.ToLower(e.code) {
	case "401", "invalid_api_key", "subscription_sharing_invalid_user":
		return true
	}
	// Gemini and xAI answer a wrong key with 400.
	lower := strings.ToLower(e.message)
	return strings.Contains(lower, "api key not valid") || strings.Contains(lower, "api key expired") ||
		strings.Contains(lower, "incorrect api key provided")
}

// extractAPIError finds an error object in body, accepting both the OpenAI
// shape {"error":{...}} and Gemini's list-wrapped [{"error":{...}}].
func extractAPIError(body []byte) *apiError {
	trimmed := strings.TrimSpace(string(body))
	if trimmed == "" {
		return nil
	}
	type wrapper struct {
		Code  any       `json:"code"` // xAI, beside a string error
		Error *apiError `json:"error"`
	}
	if strings.HasPrefix(trimmed, "[") {
		var list []wrapper
		if err := json.Unmarshal([]byte(trimmed), &list); err == nil {
			for _, w := range list {
				if w.Error != nil {
					return w.Error
				}
			}
		}
		return nil
	}
	if !strings.HasPrefix(trimmed, "{") || !strings.Contains(trimmed, `"error"`) {
		return nil
	}
	var w wrapper
	if err := json.Unmarshal([]byte(trimmed), &w); err == nil && w.Error != nil {
		if w.Error.Code == nil {
			w.Error.Code = w.Code
		}
		return w.Error
	}
	return nil
}

func classifyHTTPError(status int, body string, retryAfter time.Duration) error {
	if apiErr := extractAPIError([]byte(body)); apiErr != nil {
		return classifyAPIError(status, apiErr, retryAfter)
	}
	return classifyErrorMessage(status, "", "", "", strings.TrimSpace(body), retryAfter)
}

func classifyAPIError(status int, apiErr *apiError, retryAfter time.Duration) error {
	if retryAfter <= 0 {
		for _, d := range apiErr.Details {
			if strings.HasSuffix(d.Type, "google.rpc.RetryInfo") && d.RetryDelay != "" {
				if dur, err := time.ParseDuration(d.RetryDelay); err == nil && dur > 0 {
					retryAfter = dur
				}
			}
		}
	}
	code := ""
	if apiErr.Code != nil {
		code = fmt.Sprint(apiErr.Code)
	}
	errType, _ := apiErr.Type.(string)
	err := classifyErrorMessage(status, code, errType, apiErr.Status, strings.TrimSpace(apiErr.Message), retryAfter)
	if pe, ok := err.(*providerError); ok {
		pe.resetsAt, pe.resetsIn = apiErr.ResetsAt, apiErr.ResetsInSeconds
	}
	return err
}

func classifyErrorMessage(status int, code, errType, apiStatus, msg string, retryAfter time.Duration) error {
	lower := strings.ToLower(code + " " + msg)
	if status == http.StatusRequestEntityTooLarge ||
		strings.Contains(lower, "context_length_exceeded") ||
		strings.Contains(lower, "maximum context length") ||
		strings.Contains(lower, "exceed_context_size") ||
		// llama.cpp: "request (N tokens) exceeds the available context size (M tokens)"
		strings.Contains(lower, "available context size") ||
		strings.Contains(lower, "context window") ||
		strings.Contains(lower, "too many tokens") ||
		strings.Contains(lower, "prompt is too long") ||
		// xAI: "This model's maximum prompt length is N but the request contains M tokens."
		strings.Contains(lower, "maximum prompt length") ||
		// Gemini: "The input token count (N) exceeds the maximum number of tokens allowed (M)."
		strings.Contains(lower, "exceeds the maximum number of tokens") {
		return fmt.Errorf("%w: HTTP %d: %s", ErrContextOverflow, status, msg)
	}
	return &providerError{status: status, code: code, errType: errType, apiStatus: apiStatus, message: msg, retryAfter: retryAfter}
}

// ParseRetryAfter parses a Retry-After header (delta-seconds or HTTP-date).
func ParseRetryAfter(v string, now time.Time) time.Duration {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0
	}
	if secs, err := strconv.ParseFloat(v, 64); err == nil {
		if secs <= 0 {
			return 0
		}
		return time.Duration(secs * float64(time.Second))
	}
	if t, err := http.ParseTime(v); err == nil {
		if d := t.Sub(now); d > 0 {
			return d
		}
	}
	return 0
}

// RetryPolicy bounds retries of rate-limit / overload errors.
type RetryPolicy struct {
	// MaxRetries is the number of retries after the first attempt (0 disables).
	MaxRetries int
	// BaseDelay is the first backoff step; it doubles per attempt.
	BaseDelay time.Duration
	// MaxDelay caps each individual wait. A server Retry-After above MaxDelay
	// aborts retrying immediately (the quota will not recover in time).
	MaxDelay time.Duration
	// Sleep waits for d or until ctx is done (nil uses a timer).
	Sleep func(ctx context.Context, d time.Duration) error
	// Jitter returns a random duration in [0, n) (nil uses math/rand/v2).
	Jitter func(n time.Duration) time.Duration
}

// DefaultRetryPolicy is 4 retries with 2s→4s→8s→16s full-jitter backoff
// (each capped at 60s), honouring Retry-After up to 60s.
func DefaultRetryPolicy() RetryPolicy {
	return RetryPolicy{MaxRetries: 4, BaseDelay: 2 * time.Second, MaxDelay: 60 * time.Second}
}

// run calls once until it succeeds, retrying rate-limit and overload errors.
// Once the retries are used up, the error wraps ErrRateLimited.
func (p RetryPolicy) run(ctx context.Context, once func() (ChatResponse, error)) (ChatResponse, error) {
	for attempt := 0; ; attempt++ {
		resp, err := once()
		var pe *providerError
		if !errors.As(err, &pe) || !pe.retryable() {
			return resp, err
		}
		if pe.code == codePlanUsageLimit {
			// Does not recover within the waits below.
			return resp, WithRetryAfter(fmt.Errorf("%w: %v", ErrRateLimited, err), pe.retryAfter)
		}
		if attempt >= p.MaxRetries {
			return resp, WithRetryAfter(fmt.Errorf("%w after %d attempts: %v", ErrRateLimited, attempt+1, err), pe.retryAfter)
		}
		delay := p.delay(attempt, pe.retryAfter)
		if delay < 0 {
			return resp, WithRetryAfter(fmt.Errorf("%w (server asked to retry after %s, above the %s cap): %v", ErrRateLimited, pe.retryAfter, p.MaxDelay, err), pe.retryAfter)
		}
		// This response will not reach the runner, even if sleep is canceled.
		if report := Attempts(ctx).DiscardedUsage; report != nil && resp.Usage.Reported {
			report(resp.Usage)
		}
		if err := p.sleep(ctx, delay); err != nil {
			return ChatResponse{}, err
		}
	}
}

// delay returns how long to wait before retry number attempt+1, or a negative
// duration when the server's Retry-After exceeds MaxDelay.
func (p RetryPolicy) delay(attempt int, retryAfter time.Duration) time.Duration {
	maxDelay := p.MaxDelay
	if maxDelay <= 0 {
		maxDelay = 60 * time.Second
	}
	if retryAfter > 0 {
		if retryAfter > maxDelay {
			return -1
		}
		// Honour the server hint plus a little jitter to de-synchronise clients.
		return retryAfter + p.jitter(retryAfter/10+time.Millisecond)
	}
	base := p.BaseDelay
	if base <= 0 {
		base = 2 * time.Second
	}
	backoff := base << min(attempt, 20)
	if backoff <= 0 || backoff > maxDelay {
		backoff = maxDelay
	}
	// Equal jitter: half fixed, half random, so waits never collapse to ~0.
	half := backoff / 2
	return half + p.jitter(half+time.Millisecond)
}

func (p RetryPolicy) jitter(n time.Duration) time.Duration {
	if n <= 0 {
		return 0
	}
	if p.Jitter != nil {
		return p.Jitter(n)
	}
	return rand.N(n)
}

func (p RetryPolicy) sleep(ctx context.Context, d time.Duration) error {
	if p.Sleep != nil {
		return p.Sleep(ctx, d)
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
