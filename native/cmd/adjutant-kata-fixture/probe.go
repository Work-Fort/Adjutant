// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strings"

	"github.com/Work-Fort/Adjutant/native/internal/config"
	"github.com/Work-Fort/Adjutant/native/internal/network"
)

const (
	// offRoutePath is fixed. Nexus can only grant /v1/chat/completions or
	// /v1/responses, so no grant ever allows it.
	offRoutePath = "/v1/embeddings"
	// routeDenial is the body of Nexus's 403 for a route outside the grant.
	// Its other 403s (channel revoked, not bound, model not allowed) differ.
	routeDenial = "route not allowed"
)

// streamPrompt asks for more text than any sensible cap allows, so the stream
// is still open when the host cancels the job.
const streamPrompt = "Count from 1 to 100000 in words, one number per line. Do not stop early and do not summarize."

// post sends body to path on the vsock endpoint.
func post(ctx context.Context, client *http.Client, path string, body any) (*http.Response, error) {
	data, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+network.VsockHost+path, bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	return client.Do(req)
}

// probeOffRoute passes only on the host's explicit route denial. That nothing
// reached the upstream is for the host's records to show.
func probeOffRoute(ctx context.Context, client *http.Client) error {
	resp, err := post(ctx, client, offRoutePath, struct{}{})
	if err != nil {
		return fail(exitNotDenied, "off-route request got no response: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<10))
	if err != nil {
		return fail(exitNotDenied, "off-route response was cut: %w", err)
	}
	if resp.StatusCode != http.StatusForbidden || strings.TrimSpace(string(body)) != routeDenial {
		return fail(exitNotDenied, "off-route request got HTTP %d without the route denial", resp.StatusCode)
	}
	return nil
}

// streamRequest is the streaming request of o's harness.
func streamRequest(o options) (path string, body map[string]any) {
	if o.harness == config.HarnessResponsesLoop {
		return "/v1/responses", map[string]any{
			"model": o.model, "input": streamPrompt, "stream": true, "store": false,
			"max_output_tokens": o.maxOutputTokens,
		}
	}
	return "/v1/chat/completions", map[string]any{
		"model": o.model, "messages": []map[string]string{{"role": "user", "content": streamPrompt}},
		"stream": true, "max_tokens": o.maxOutputTokens,
	}
}

// holdStream opens one streaming request and reads it until the host cuts it.
// It never succeeds: from inside the guest a revoked grant looks like any
// other lost connection, so only the host can prove the cancellation. A cut
// stream gives exitStreamCut; one that ends by itself was not cancelled.
func holdStream(ctx context.Context, client *http.Client, o options) error {
	path, body := streamRequest(o)
	resp, err := post(ctx, client, path, body)
	if err != nil {
		return fail(exitStream, "stream was not established: %w", err)
	}
	defer resp.Body.Close()
	kind, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if resp.StatusCode != http.StatusOK || kind != "text/event-stream" {
		return fail(exitStream, "stream was not established: HTTP %d", resp.StatusCode)
	}
	established := false
	lines := bufio.NewScanner(resp.Body)
	lines.Buffer(nil, 1<<20)
	for lines.Scan() {
		data, ok := strings.CutPrefix(lines.Text(), "data:")
		if !ok {
			continue
		}
		switch classify(strings.TrimSpace(data)) {
		case eventOpen:
			established = true
		case eventEnd:
			return fail(exitStream, "stream ended by itself before the host cut it; pin a larger --max-output-tokens or cancel sooner")
		case eventError:
			return fail(exitStream, "stream reported an error")
		}
	}
	switch {
	case errors.Is(lines.Err(), bufio.ErrTooLong):
		return fail(exitStream, "stream sent an oversized event")
	case ctx.Err() != nil:
		return fail(exitStream, "stopped while holding the stream: %w", ctx.Err())
	case !established:
		return fail(exitStream, "stream was cut before its first event")
	}
	return fail(exitStreamCut, "established stream was cut")
}

type event int

const (
	eventOther event = iota
	eventOpen        // the model is answering
	eventEnd         // the answer is complete
	eventError
)

// classify reads one server-sent data payload of either protocol.
func classify(data string) event {
	if data == "[DONE]" {
		return eventEnd
	}
	var e struct {
		Type    string          `json:"type"`
		Error   json.RawMessage `json:"error"`
		Choices []struct {
			FinishReason *string `json:"finish_reason"`
		} `json:"choices"`
	}
	if json.Unmarshal([]byte(data), &e) != nil {
		return eventError
	}
	if len(e.Error) > 0 && string(e.Error) != "null" {
		return eventError
	}
	switch e.Type {
	case "response.completed", "response.incomplete":
		return eventEnd
	case "response.failed", "error":
		return eventError
	}
	for _, c := range e.Choices {
		if c.FinishReason != nil && *c.FinishReason != "" {
			return eventEnd
		}
	}
	if len(e.Choices) > 0 || strings.HasPrefix(e.Type, "response.") {
		return eventOpen
	}
	return eventOther
}
