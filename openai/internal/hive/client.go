// SPDX-License-Identifier: GPL-3.0-or-later

package hive

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/Work-Fort/Adjutant/openai/internal/config"
)

// ErrRuntimeMismatch indicates Hive assigned a different runtime than expected.
var ErrRuntimeMismatch = errors.New("hive runtime mismatch")

// AgentInfo is the subset of Hive's /v1/agents/me payload used at startup.
type AgentInfo struct {
	Name    string `json:"Name"`
	Runtime string `json:"Runtime"`
	Model   string `json:"Model"`
}

// FetchMe queries Hive /v1/agents/me with bounded retry for cold-start DNS/daemon
// races and verifies that the assigned runtime matches expectedRuntime (when set).
func FetchMe(ctx context.Context, baseURL, token string, tlsCfg config.TLSConfig, attempts int, interval time.Duration, expectedRuntime string) (AgentInfo, error) {
	if attempts < 1 {
		attempts = 1
	}

	transport := &http.Transport{}
	if tlsCfg.Enabled() {
		tc, err := config.BuildTLSConfig(tlsCfg)
		if err != nil {
			return AgentInfo{}, err
		}
		transport.TLSClientConfig = tc
	}
	httpClient := &http.Client{
		Transport: transport,
		Timeout:   10 * time.Second,
	}

	endpoint := baseURL + "/v1/agents/me"
	var lastErr error
	for attempt := 1; attempt <= attempts; attempt++ {
		info, retryable, err := fetchOnce(ctx, httpClient, endpoint, token)
		if err == nil {
			if expectedRuntime != "" && info.Runtime != expectedRuntime {
				return info, fmt.Errorf("%w: got %q, want %q", ErrRuntimeMismatch, info.Runtime, expectedRuntime)
			}
			return info, nil
		}
		lastErr = err
		if !retryable || attempt == attempts {
			break
		}
		select {
		case <-ctx.Done():
			return AgentInfo{}, ctx.Err()
		case <-time.After(interval):
		}
	}
	return AgentInfo{}, fmt.Errorf("fetch %s after %d attempt(s): %w", endpoint, attempts, lastErr)
}

func fetchOnce(ctx context.Context, client *http.Client, endpoint, token string) (AgentInfo, bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return AgentInfo{}, false, err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}

	resp, err := client.Do(req)
	if err != nil {
		return AgentInfo{}, true, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return AgentInfo{}, true, err
	}

	if resp.StatusCode >= 500 {
		return AgentInfo{}, true, fmt.Errorf("HTTP %d: %s", resp.StatusCode, string(body))
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return AgentInfo{}, false, fmt.Errorf("HTTP %d: %s", resp.StatusCode, string(body))
	}

	var info AgentInfo
	if err := json.Unmarshal(body, &info); err != nil {
		return AgentInfo{}, false, fmt.Errorf("decode response: %w", err)
	}
	return info, false, nil
}
