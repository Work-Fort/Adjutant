// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Work-Fort/Adjutant/acp/internal/acpclient"
)

// networkBlip is the answer of claude-agent-acp in a short DNS outage
// (#adjutant#2602).
const networkBlip = "Internal error: Network error. Please check your internet connection · model not changed"

func modelError(code int, kind, message string) error {
	return fmt.Errorf("set model %q: %w", "opus-x",
		&acpclient.CallError{Method: "session/set_config_option", Code: code, Kind: kind, Message: message})
}

func TestTransientNetworkError(t *testing.T) {
	for _, message := range []string{
		networkBlip,
		"dial tcp: lookup api.example.com on 192.0.2.1:53: connection refused",
		"read tcp: connection reset by peer",
		"dial tcp 192.0.2.1:443: i/o timeout",
		"connect ECONNREFUSED 192.0.2.1:443",
		"read ECONNRESET",
		"connect ETIMEDOUT 192.0.2.1:443",
		"getaddrinfo ENOTFOUND api.example.com",
		"getaddrinfo EAI_AGAIN api.example.com",
		"Temporary failure in name resolution",
		"TypeError: fetch failed",
		"socket hang up",
		"net/http: TLS handshake timeout",
		"API Error: 502 Bad Gateway",
		"API Error: 503 Service Unavailable",
		"HTTP 504",
	} {
		if !transientNetworkError(modelError(-32603, "", message)) {
			t.Errorf("not transient: %q", message)
		}
	}
	for name, err := range map[string]error{
		"nil":               nil,
		"model not found":   modelError(-32602, "", networkBlip),
		"kind model":        modelError(-32603, "model_not_found", networkBlip),
		"kind auth":         modelError(-32603, "auth", networkBlip),
		"kind rate_limit":   modelError(-32603, "rate_limit", "503"),
		"invalid request":   modelError(-32600, "", networkBlip),
		"method not found":  modelError(-32601, "", networkBlip),
		"generic internal":  modelError(-32603, "", "Internal error"),
		"invalid key":       modelError(-32603, "", "Internal error: invalid API key"),
		"permission denied": modelError(-32603, "", "Internal error: permission denied"),
		"longer number":     modelError(-32603, "", "Internal error: 150300 tokens"),
		"agent exited":      errors.New("the agent exited: connection reset"),
		"no model setting":  errors.New("the agent offers no model setting"),
	} {
		if transientNetworkError(err) {
			t.Errorf("%s: transient: %v", name, err)
		}
	}
}

func TestSetModelWithRetry(t *testing.T) {
	blip := modelError(-32603, "", networkBlip)
	fatal := modelError(-32602, "", "Invalid params")
	for name, tc := range map[string]struct {
		answers []error // one per expected attempt
		want    error
	}{
		"first attempt":             {[]error{nil}, nil},
		"second attempt":            {[]error{blip, nil}, nil},
		"third attempt":             {[]error{blip, blip, nil}, nil},
		"last attempt":              {[]error{blip, blip, blip, nil}, nil},
		"gives up":                  {[]error{blip, blip, blip, modelError(-32603, "", "last: fetch failed")}, errLast},
		"fails fast":                {[]error{fatal}, fatal},
		"fatal after a network one": {[]error{blip, fatal}, fatal},
	} {
		t.Run(name, func(t *testing.T) {
			want := tc.want
			if want == errLast {
				want = tc.answers[len(tc.answers)-1]
			}
			var waits []time.Duration
			attempts := 0
			selected, err := setModelWithRetry(context.Background(), modelRetryBackoff,
				func(_ context.Context, d time.Duration) error { waits = append(waits, d); return nil },
				func(context.Context) (string, error) {
					attempts++
					if attempts > len(tc.answers) {
						t.Fatalf("attempt %d, want at most %d", attempts, len(tc.answers))
					}
					if err := tc.answers[attempts-1]; err != nil {
						return "", err
					}
					return "opus-x", nil
				})
			if err != want {
				t.Fatalf("error %v, want %v", err, want)
			}
			if want == nil && selected != "opus-x" {
				t.Fatalf("selected %q", selected)
			}
			if attempts != len(tc.answers) {
				t.Fatalf("%d attempts, want %d", attempts, len(tc.answers))
			}
			schedule := []time.Duration{time.Second, 2 * time.Second, 4 * time.Second}
			if !slices.Equal(waits, schedule[:attempts-1]) {
				t.Fatalf("waits %v", waits)
			}
		})
	}
}

// errLast stands for the error of the last attempt.
var errLast = errors.New("last")

// A context that ends in the wait ends the retries at once, with the real
// sleep; one that ended during the call is not retried at all.
func TestSetModelWithRetryCancelled(t *testing.T) {
	blip := modelError(-32603, "", networkBlip)
	for _, during := range []string{"wait", "call"} {
		t.Run(during, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			attempts := 0
			started := time.Now()
			_, err := setModelWithRetry(ctx, []time.Duration{time.Minute},
				func(ctx context.Context, d time.Duration) error {
					if during == "call" {
						t.Error("waited although the context had ended")
					}
					time.AfterFunc(10*time.Millisecond, cancel)
					return sleepContext(ctx, d)
				},
				func(context.Context) (string, error) {
					attempts++
					if during == "call" {
						cancel()
					}
					return "", blip
				})
			if attempts != 1 || !errors.Is(err, blip) {
				t.Fatalf("%d attempts, error %v", attempts, err)
			}
			if during == "wait" && !errors.Is(err, context.Canceled) {
				t.Fatalf("error %v does not wrap context.Canceled", err)
			}
			if d := time.Since(started); d > 10*time.Second {
				t.Fatalf("returned after %s", d)
			}
		})
	}
}

// A worker whose first model setting meets a network failure boots and hands in
// (#adjutant#2602).
func TestWorkerModeRetriesModelSettingAfterNetworkError(t *testing.T) {
	h, _ := dispatchWorker(t, "ok", dispatchB, map[string]string{"FAKE_ACP_MODEL_NETWORK_FAILS": "1"})
	code, prompts, logs := runWorkerE2E(t, h)
	if code != 0 || len(prompts) != 1 || !strings.Contains(lastLine(logs), handedInLog) {
		t.Fatalf("exit code %d with %d prompts, want 0 with 1; log:\n%s", code, len(prompts), logs)
	}
	if n := strings.Count(readLog(t, h.promptLog+".models"), "x"); n != 2 {
		t.Errorf("%d model settings, want 2", n)
	}
	if n := strings.Count(readLog(t, h.promptLog+".sessions"), "x"); n != 1 {
		t.Errorf("%d sessions, want 1", n)
	}
	if !strings.Contains(logs, "retry 1 of 3 in 1s") {
		t.Errorf("the log does not name the retry:\n%s", logs)
	}
}
