// SPDX-License-Identifier: Apache-2.0

package hive

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/Work-Fort/Adjutant/openai/internal/config"
)

// MaxHandoffBytes is the largest note Hive accepts.
const MaxHandoffBytes = 32 << 10

const handoffAttempts = 3

// ErrHandoffUnsupported means this Hive predates the handoff endpoints.
var ErrHandoffUnsupported = errors.New("hive has no handoff endpoints")

// HandoffNote is the note an agent left for its next boot. UpdatedAt identifies
// a version of the note and is kept exactly as Hive sent it.
type HandoffNote struct {
	Content   string `json:"content"`
	UpdatedAt string `json:"updated_at"`
}

// HandoffClient reads and writes /v1/agents/me/handoff. Requests are retried a
// few times on network errors and HTTP 5xx. Errors never contain note content.
type HandoffClient struct {
	http     *http.Client
	endpoint string
	token    string
	interval time.Duration
}

// NewHandoffClient returns a client for the Hive at baseURL.
func NewHandoffClient(baseURL, token string, tlsCfg config.TLSConfig, interval time.Duration) (*HandoffClient, error) {
	httpClient, err := newHTTPClient(tlsCfg)
	if err != nil {
		return nil, err
	}
	return &HandoffClient{
		http:     httpClient,
		endpoint: strings.TrimRight(baseURL, "/") + "/v1/agents/me/handoff",
		token:    token,
		interval: interval,
	}, nil
}

// Get returns the stored note; found is false when there is none.
func (c *HandoffClient) Get(ctx context.Context) (note HandoffNote, found bool, err error) {
	status, body, err := c.do(ctx, http.MethodGet, nil)
	switch {
	case err != nil:
		return note, false, err
	case status == http.StatusNotFound:
		return note, false, nil
	case status != http.StatusOK:
		return note, false, fmt.Errorf("get handoff note: HTTP %d", status)
	}
	if err := json.Unmarshal(body, &note); err != nil {
		return HandoffNote{}, false, errors.New("get handoff note: invalid response")
	}
	return note, true, nil
}

// Put stores content as the note, replacing any other.
func (c *HandoffClient) Put(ctx context.Context, content string) (HandoffNote, error) {
	var note HandoffNote
	payload, err := json.Marshal(map[string]string{"content": content})
	if err != nil {
		return note, err
	}
	status, body, err := c.do(ctx, http.MethodPut, payload)
	if err != nil {
		return note, err
	}
	if status < 200 || status >= 300 {
		return note, fmt.Errorf("put handoff note: HTTP %d", status)
	}
	if err := json.Unmarshal(body, &note); err != nil {
		return HandoffNote{}, errors.New("put handoff note: invalid response")
	}
	return note, nil
}

// Delete removes the note. nil means Hive confirmed that none is left. Hive
// answers 204 even without a note, so a 404 means the endpoint is missing.
func (c *HandoffClient) Delete(ctx context.Context) error {
	status, _, err := c.do(ctx, http.MethodDelete, nil)
	switch {
	case err != nil:
		return err
	case status >= 200 && status < 300:
		return nil
	case status == http.StatusNotFound, status == http.StatusMethodNotAllowed, status == http.StatusNotImplemented:
		return ErrHandoffUnsupported
	}
	return fmt.Errorf("delete handoff note: HTTP %d", status)
}

func (c *HandoffClient) do(ctx context.Context, method string, payload []byte) (int, []byte, error) {
	for attempt := 1; ; attempt++ {
		status, body, err := c.once(ctx, method, payload)
		retryable := err != nil || (status >= 500 && status != http.StatusNotImplemented)
		if !retryable || attempt == handoffAttempts || ctx.Err() != nil {
			return status, body, err
		}
		select {
		case <-ctx.Done():
			return 0, nil, ctx.Err()
		case <-time.After(c.interval):
		}
	}
}

func (c *HandoffClient) once(ctx context.Context, method string, payload []byte) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.endpoint, bytes.NewReader(payload))
	if err != nil {
		return 0, nil, err
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	return resp.StatusCode, body, err
}
