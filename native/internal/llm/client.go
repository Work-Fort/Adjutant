// SPDX-License-Identifier: Apache-2.0

package llm

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Work-Fort/Adjutant/native/internal/config"
	"github.com/Work-Fort/Adjutant/native/internal/network"
)

// ErrContextOverflow indicates the inference endpoint rejected the prompt for exceeding context length.
var ErrContextOverflow = errors.New("context window exceeded")

// ErrServerCompactionUnsupported means the provider rejected server-side
// compaction for the model (an explicit HTTP 400). The request was not resent:
// the caller rebuilds it without ServerCompactTrigger.
var ErrServerCompactionUnsupported = errors.New("server-side compaction not supported")

// ErrCapabilityDowngrade means the provider rejected a request control (such
// as a thinking type or effort) on a request that may compact the history on
// the server. The client remembered the limit but did not resend the request:
// the caller refreshes authorization and rebuilds it first.
var ErrCapabilityDowngrade = errors.New("provider rejected a request control; rebuild and resend")

// ErrRateLimited indicates the provider kept rejecting the request with a
// rate-limit / quota / overload error (HTTP 429 or 503, RESOURCE_EXHAUSTED,
// UNAVAILABLE) after the bounded retry budget was exhausted.
var ErrRateLimited = errors.New("provider rate limit or quota exhausted")

// ErrUnauthorized indicates the provider refused the credentials.
var ErrUnauthorized = errors.New("provider refused the credentials")

// ErrNoCredit indicates the provider account has no credit left. Unlike
// ErrRateLimited it is not retried.
var ErrNoCredit = errors.New("provider account has no credit")

// ErrModelNotFound indicates the provider does not know the model, or does not
// offer it to the account.
var ErrModelNotFound = errors.New("model not found")

// ErrOutputLimit indicates that a Responses API answer was cut off by its
// output limit. The other clients report that as finish reason "length".
var ErrOutputLimit = errors.New("response incomplete")

// Provider identifiers (aligned with config.Provider* and Sharkfin metadata).
const (
	ProviderOpenAICompatible = config.ProviderOpenAICompatible
	ProviderGoogle           = config.ProviderGoogle
)

// Message represents an OpenAI Chat Completions message.
type Message struct {
	Role             string     `json:"role"`
	Content          string     `json:"content,omitempty"`
	ReasoningContent string     `json:"reasoning_content,omitempty"`
	ToolCalls        []ToolCall `json:"tool_calls,omitempty"`
	ToolCallID       string     `json:"tool_call_id,omitempty"`
	// Images belong to a tool result. Each client sends them in the form its
	// endpoint supports.
	Images []Image `json:"-"`
	// ExtraContent carries provider-specific opaque data (e.g. Gemini
	// extra_content.google.thought_signature) that must be echoed back verbatim.
	ExtraContent json.RawMessage `json:"extra_content,omitempty"`
	// Native holds a provider's original assistant content for verbatim
	// replay (e.g. Anthropic thinking blocks with signatures). Never sent on
	// the Chat Completions wire.
	Native any `json:"-"`
}

// Tool describes a callable function tool in Chat Completions.
type Tool struct {
	Type     string       `json:"type"`
	Function ToolFunction `json:"function"`
}

// ToolFunction defines the name, description, and JSON Schema parameters of a tool.
type ToolFunction struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Parameters  any    `json:"parameters"`
}

// ToolCall represents a single model-initiated tool invocation.
type ToolCall struct {
	Index    int          `json:"index,omitempty"`
	ID       string       `json:"id"`
	Type     string       `json:"type"`
	Function FunctionCall `json:"function"`
	// ExtraContent carries Gemini's extra_content.google.thought_signature;
	// it must be sent back unchanged in history or Gemini returns HTTP 400.
	ExtraContent json.RawMessage `json:"extra_content,omitempty"`
}

// FunctionCall carries the function name and JSON arguments string.
type FunctionCall struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// StreamOptions configures OpenAI streaming usage reporting.
type StreamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

// ChatRequest is the request body sent to POST /chat/completions. Callers set
// both the reasoning budget and the effort as configured; each client sends the
// one its endpoint supports.
type ChatRequest struct {
	Model                 string         `json:"model"`
	Messages              []Message      `json:"messages"`
	Tools                 []Tool         `json:"tools,omitempty"`
	ToolChoice            any            `json:"tool_choice,omitempty"`
	Stream                bool           `json:"stream"`
	StreamOptions         *StreamOptions `json:"stream_options,omitempty"`
	ReasoningBudgetTokens int            `json:"reasoning_budget_tokens,omitempty"`
	ReasoningEffort       string         `json:"reasoning_effort,omitempty"`
	Temperature           *float64       `json:"temperature,omitempty"`
	TopP                  *float64       `json:"top_p,omitempty"`
	// MaxOutputTokens limits generated tokens (0 = provider default). Each
	// client sends it in the field its endpoint supports.
	MaxOutputTokens int `json:"-"`
	// ServerCompactTrigger asks a provider with server-side compaction to
	// summarize the history once the input reaches this many tokens (0 = off).
	// Only clients that report ServerCompaction honour it.
	ServerCompactTrigger int `json:"-"`
	MaxTokens            int `json:"max_tokens,omitempty"`
	MaxCompletionTokens  int `json:"max_completion_tokens,omitempty"`
}

// MinServerCompactTrigger is the smallest ServerCompactTrigger a provider
// accepts (Anthropic compact_20260112: 50000 input tokens). Below it the loop
// compacts the history itself.
const MinServerCompactTrigger = 50000

// ChatResponse holds the reassembled assistant message, finish reason, and
// usage. With an error, only ID and Usage may be set: some failed responses
// report tokens too.
type ChatResponse struct {
	ID           string
	Message      Message
	FinishReason string
	Usage        Usage
	PlanLimit    *PlanLimit
	// Compacted says that the provider compacted the history server-side for
	// this response: Message carries the compaction, and the history before it
	// is no longer needed.
	Compacted bool
	// ContextPromptTokens is the size of the context the reply was generated
	// from, when it differs from Usage.PromptTokens (which, for billing, also
	// counts a server-side compaction step). 0 = Usage.PromptTokens.
	ContextPromptTokens int
	// ContextCompletionTokens is the output of the reply itself, when it
	// differs from Usage.CompletionTokens (which also counts a server-side
	// compaction step). 0 = Usage.CompletionTokens.
	ContextCompletionTokens int
}

// Client talks to an OpenAI-compatible /chat/completions endpoint.
type Client struct {
	baseURL string
	// vsock marks a vsock:// client: no extra_body and no provider-specific
	// opaque data (extra_content) go over the isolated transport.
	vsock      bool
	cred       credential
	provider   string
	httpClient *http.Client
	retry      RetryPolicy
	// echoReasoning keeps assistant reasoning_content in request history.
	// Off by default: some OpenAI-compatible endpoints (e.g. DeepSeek
	// deepseek-reasoner, strict-schema gateways) reject the field with HTTP
	// 400, while Kimi K2 thinking models need it echoed on tool-call turns.
	echoReasoning bool
	// extraBody is merged into every request body (settings.extra_body).
	extraBody   map[string]json.RawMessage
	temperature *float64
	topP        *float64
	// useMaxCompletionTokens selects max_completion_tokens over max_tokens for
	// the output limit; also set once an endpoint rejects max_tokens.
	useMaxCompletionTokens atomic.Bool
	// nativeOpenAI marks OpenAI and Azure OpenAI (config.IsNativeOpenAI).
	nativeOpenAI bool
}

// reservedBodyKeys are never overridden by extra_body: model/messages/tools
// by contract, stream/stream_options because the response parser relies on them.
var reservedBodyKeys = map[string]bool{
	"model": true, "messages": true, "tools": true, "stream": true, "stream_options": true,
}

// SetExtraBody sets provider options merged into every request body
// (settings.extra_body). Keys model, messages, tools, stream and
// stream_options are never overridden.
func (c *Client) SetExtraBody(extra map[string]json.RawMessage) {
	c.extraBody = extra
}

// SetSampling sets default temperature / top_p (nil = provider default).
func (c *Client) SetSampling(temperature, topP *float64) {
	c.temperature = temperature
	c.topP = topP
}

// NewClient constructs a Client for baseURL (e.g., https://host/v1).
func NewClient(baseURL, apiKey string, tlsCfg config.TLSConfig) (*Client, error) {
	httpClient, endpoint, err := newHTTPClient(baseURL, tlsCfg)
	if err != nil {
		return nil, err
	}
	if network.IsVsockURL(baseURL) && apiKey != "" {
		return nil, errVsockKeyed
	}
	c := &Client{
		baseURL:      endpoint,
		vsock:        network.IsVsockURL(baseURL),
		cred:         credential{key: apiKey},
		httpClient:   httpClient,
		provider:     ProviderOpenAICompatible,
		retry:        DefaultRetryPolicy(),
		nativeOpenAI: config.IsNativeOpenAI(baseURL),
	}
	c.useMaxCompletionTokens.Store(c.nativeOpenAI)
	return c, nil
}

// newHTTPClient returns the HTTP client for baseURL and the base URL to send
// requests to. A vsock:// base URL gets the isolated vsock transport
// (network.VsockClient) and network.VsockBaseURL; it never uses TLS or a proxy.
func newHTTPClient(baseURL string, tlsCfg config.TLSConfig) (*http.Client, string, error) {
	if network.IsVsockURL(baseURL) {
		port, err := network.ParseVsockURL(baseURL)
		if err != nil {
			return nil, "", err
		}
		return newVsockClient(port, RequestTimeout), network.VsockBaseURL, nil
	}
	transport, err := config.ProviderTransport(tlsCfg)
	if err != nil {
		return nil, "", err
	}
	return &http.Client{Transport: transport, Timeout: RequestTimeout}, strings.TrimRight(baseURL, "/"), nil
}

// newVsockClient builds the vsock HTTP client; tests replace it.
var newVsockClient = network.VsockClient

// errVsockKeyed refuses a credential with a vsock:// base URL: the host side
// holds the credentials, never the guest.
var errVsockKeyed = errors.New("a vsock:// base URL is keyless: the credentials stay on the host")

// RequestTimeout bounds one HTTP request to the provider, with its response.
const RequestTimeout = 10 * time.Minute

// SetKeyFile makes the client read its key from path before every request
// instead of using the key it was created with (see ResponsesOptions.KeyFile).
func (c *Client) SetKeyFile(path string) {
	c.cred.file = path
}

// SetProvider selects provider-specific request shaping ("google" enables the
// Gemini OpenAI-compatibility adjustments). Empty means openai-compatible.
func (c *Client) SetProvider(provider string) {
	if provider == "" {
		provider = ProviderOpenAICompatible
	}
	c.provider = provider
}

// SetEchoReasoningContent controls whether assistant reasoning_content is
// sent back in request history (ADJUTANT_OPENAI_ECHO_REASONING_CONTENT).
func (c *Client) SetEchoReasoningContent(enabled bool) {
	c.echoReasoning = enabled
}

// SetRetryPolicy overrides the 429/503 retry policy.
func (c *Client) SetRetryPolicy(p RetryPolicy) {
	c.retry = p
}

// Complete executes a streaming Chat Completions request (falling back to JSON
// if the server responds with application/json). Rate-limit / overload errors
// (HTTP 429/503, RESOURCE_EXHAUSTED, UNAVAILABLE) are retried with jittered
// exponential backoff honouring Retry-After, up to the client's RetryPolicy;
// once exhausted the returned error wraps ErrRateLimited.
func (c *Client) Complete(ctx context.Context, req ChatRequest) (ChatResponse, error) {
	req.Stream = true
	req.StreamOptions = &StreamOptions{IncludeUsage: true}
	if c.provider == ProviderGoogle {
		req = adaptGoogleRequest(req)
	}
	if !c.echoReasoning {
		req.Messages = stripReasoningContent(req.Messages)
	}
	req.Messages = moveToolImages(req.Messages)
	if req.Temperature == nil {
		req.Temperature = c.temperature
	}
	if req.TopP == nil {
		req.TopP = c.topP
	}

	c.setReasoning(&req)
	c.setOutputLimit(&req)
	extraBody := c.requestExtraBody()
	if c.vsock {
		extraBody = nil
		req.Messages = stripExtraContent(req.Messages)
	}
	payload, err := MergeExtraBody(req, extraBody)
	if err != nil {
		return ChatResponse{}, fmt.Errorf("marshal chat request: %w", err)
	}

	resp, err := c.retry.run(ctx, func() (ChatResponse, error) {
		resp, err := c.completeOnce(ctx, payload)
		var pe *providerError
		if errors.As(err, &pe) && req.MaxTokens > 0 && pe.wantsMaxCompletionTokens() {
			// Resending with the other field is not a rate-limit retry.
			c.useMaxCompletionTokens.Store(true)
			c.setOutputLimit(&req)
			if payload, err = MergeExtraBody(req, extraBody); err != nil {
				return ChatResponse{}, fmt.Errorf("marshal chat request: %w", err)
			}
			resp, err = c.completeOnce(ctx, payload)
		}
		return resp, err
	})
	if err != nil {
		return resp, err
	}
	fillToolCallIDs(&resp.Message)
	return resp, nil
}

func (c *Client) completeOnce(ctx context.Context, payload []byte) (ChatResponse, error) {
	return withCredential(c.cred, func(key string) (ChatResponse, error) {
		return c.post(ctx, payload, key)
	})
}

func (c *Client) post(ctx context.Context, payload []byte, apiKey string) (ChatResponse, error) {
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/chat/completions", bytes.NewReader(payload))
	if err != nil {
		return ChatResponse{}, fmt.Errorf("build chat request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream, application/json")
	if apiKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+apiKey)
	}

	if before := Attempts(ctx).BeforeSend; before != nil {
		before()
	}
	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return ChatResponse{}, fmt.Errorf("post chat completions: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return ChatResponse{}, classifyHTTPError(resp.StatusCode, string(body), ParseRetryAfter(resp.Header.Get("Retry-After"), time.Now()))
	}

	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	if strings.Contains(ct, "application/json") && !strings.Contains(ct, "text/event-stream") {
		return parseJSONResponse(resp.Body)
	}
	return parseSSEResponse(resp.Body)
}

// MergeExtraBody marshals body and overlays extra's top-level keys, skipping
// reserved keys (model, messages, tools, stream, stream_options).
func MergeExtraBody(body any, extra map[string]json.RawMessage) ([]byte, error) {
	payload, err := json.Marshal(body)
	if err != nil || len(extra) == 0 {
		return payload, err
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(payload, &m); err != nil {
		return nil, err
	}
	for k, v := range extra {
		if reservedBodyKeys[k] || !json.Valid(v) {
			continue
		}
		m[k] = v
	}
	return json.Marshal(m)
}

// stripReasoningContent returns messages without reasoning_content, copying
// the slice only when a message actually carries it (the caller's history is
// never mutated).
func stripReasoningContent(msgs []Message) []Message {
	var out []Message
	for i, m := range msgs {
		if m.ReasoningContent == "" {
			continue
		}
		if out == nil {
			out = make([]Message, len(msgs))
			copy(out, msgs)
		}
		out[i].ReasoningContent = ""
	}
	if out == nil {
		return msgs
	}
	return out
}

// newToolCallID returns a synthesized tool-call ID with a random suffix, so
// IDs stay unique across process restarts and resumed histories.
func newToolCallID() string {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		// crypto/rand does not fail on supported platforms; fall back to time.
		return fmt.Sprintf("call_adj_%x", time.Now().UnixNano())
	}
	return "call_adj_" + hex.EncodeToString(b[:])
}

// fillToolCallIDs synthesizes unique IDs for tool calls returned without one
// (Gemini may omit them); the same ID is used for the assistant tool call in
// history and the matching tool result.
func fillToolCallIDs(msg *Message) {
	for i := range msg.ToolCalls {
		msg.ToolCalls[i].Index = 0
		if msg.ToolCalls[i].Type == "" {
			msg.ToolCalls[i].Type = "function"
		}
		if strings.TrimSpace(msg.ToolCalls[i].ID) == "" {
			msg.ToolCalls[i].ID = newToolCallID()
		}
	}
}

func parseJSONResponse(r io.Reader) (ChatResponse, error) {
	body, err := io.ReadAll(io.LimitReader(r, 16<<20))
	if err != nil {
		return ChatResponse{}, fmt.Errorf("read json response: %w", err)
	}

	if apiErr := extractAPIError(body); apiErr != nil {
		return ChatResponse{}, classifyAPIError(0, apiErr, 0)
	}
	var parsed struct {
		ID      string `json:"id"`
		Usage   Usage  `json:"usage"`
		Choices []struct {
			Message      Message `json:"message"`
			FinishReason string  `json:"finish_reason"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return ChatResponse{}, fmt.Errorf("decode json response: %w", err)
	}
	if len(parsed.Choices) == 0 {
		return ChatResponse{}, errors.New("empty choices in chat completion response")
	}
	msg := parsed.Choices[0].Message
	if msg.Role == "" {
		msg.Role = "assistant"
	}
	return ChatResponse{
		ID:           parsed.ID,
		Message:      msg,
		FinishReason: parsed.Choices[0].FinishReason,
		Usage:        parsed.Usage,
	}, nil
}

func parseSSEResponse(r io.Reader) (ChatResponse, error) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)

	var contentBuf strings.Builder
	var reasoningBuf strings.Builder
	var acc toolCallAccumulator
	var id, finishReason string
	var usage Usage
	var msgExtra json.RawMessage

	for scanner.Scan() {
		line := strings.TrimRight(scanner.Text(), "\r")
		if line == "" || strings.HasPrefix(line, ":") {
			continue
		}
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "[DONE]" {
			break
		}

		if apiErr := extractAPIError([]byte(data)); apiErr != nil {
			return ChatResponse{}, classifyAPIError(0, apiErr, 0)
		}
		var chunk sseChunk
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			return ChatResponse{}, fmt.Errorf("decode sse chunk: %w", err)
		}
		if chunk.ID != "" {
			id = chunk.ID
		}
		if chunk.Usage != nil {
			usage = *chunk.Usage
		}
		if len(chunk.Choices) == 0 {
			continue
		}

		choice := chunk.Choices[0]
		if choice.FinishReason != "" {
			finishReason = choice.FinishReason
		}
		if choice.Delta.Content != "" {
			contentBuf.WriteString(choice.Delta.Content)
		}
		if choice.Delta.ReasoningContent != "" {
			reasoningBuf.WriteString(choice.Delta.ReasoningContent)
		}
		if isNonEmptyRaw(choice.Delta.ExtraContent) {
			msgExtra = choice.Delta.ExtraContent
		}
		acc.addChunk(choice.Delta.ToolCalls)
	}
	if err := scanner.Err(); err != nil {
		return ChatResponse{}, fmt.Errorf("read sse stream: %w", err)
	}

	return ChatResponse{
		ID: id,
		Message: Message{
			Role:             "assistant",
			Content:          contentBuf.String(),
			ReasoningContent: reasoningBuf.String(),
			ToolCalls:        acc.result(),
			ExtraContent:     msgExtra,
		},
		FinishReason: finishReason,
		Usage:        usage,
	}, nil
}

// sseToolCall is a streamed tool-call delta; Index is a pointer so a missing
// index (Gemini sends whole tool calls, sometimes without one) is detectable.
type sseToolCall struct {
	Index        *int            `json:"index"`
	ID           string          `json:"id"`
	Type         string          `json:"type"`
	Function     FunctionCall    `json:"function"`
	ExtraContent json.RawMessage `json:"extra_content"`
}

// toolCallAccumulator reassembles tool calls from both OpenAI-style split
// deltas (same index across chunks, name/arguments fragments) and Gemini-style
// whole deltas (complete calls, possibly sharing or omitting the index).
type toolCallAccumulator struct {
	calls   []*ToolCall
	byIndex map[int]int
}

func (a *toolCallAccumulator) addChunk(deltas []sseToolCall) {
	if a.byIndex == nil {
		a.byIndex = make(map[int]int)
	}
	seenInChunk := make(map[int]bool)
	for _, d := range deltas {
		idx := -1
		if d.Index != nil {
			idx = *d.Index
		}
		pos, ok := a.byIndex[idx]
		if ok {
			cur := a.calls[pos]
			switch {
			case seenInChunk[idx]:
				// Two calls with the same (or missing) index in one chunk are distinct.
				ok = false
			case d.ID != "" && cur.ID != "" && d.ID != cur.ID:
				ok = false
			case d.Index == nil && d.Function.Name != "" && cur.Function.Name != "":
				ok = false
			case d.ID == "" && cur.ID == "" && d.Function.Name != "" && cur.Function.Name != "" && completeJSON(cur.Function.Arguments):
				// A whole call re-using an index (no ids) after the previous
				// call's arguments already form a complete JSON value is a
				// new call, not a name/arguments fragment.
				ok = false
			}
		}
		if !ok {
			a.calls = append(a.calls, &ToolCall{Type: "function"})
			pos = len(a.calls) - 1
			a.byIndex[idx] = pos
		}
		seenInChunk[idx] = true
		tc := a.calls[pos]
		if d.ID != "" {
			tc.ID = d.ID
		}
		if d.Type != "" {
			tc.Type = d.Type
		}
		if d.Function.Name != "" {
			tc.Function.Name += d.Function.Name
		}
		if d.Function.Arguments != "" {
			tc.Function.Arguments += d.Function.Arguments
		}
		if isNonEmptyRaw(d.ExtraContent) {
			tc.ExtraContent = d.ExtraContent
		}
	}
}

func (a *toolCallAccumulator) result() []ToolCall {
	out := make([]ToolCall, 0, len(a.calls))
	for _, tc := range a.calls {
		out = append(out, *tc)
	}
	return out
}

// completeJSON reports whether s is a non-empty, syntactically complete JSON value.
func completeJSON(s string) bool {
	s = strings.TrimSpace(s)
	return s != "" && json.Valid([]byte(s))
}

func isNonEmptyRaw(raw json.RawMessage) bool {
	t := strings.TrimSpace(string(raw))
	return t != "" && t != "null" && t != "{}"
}

type sseChunk struct {
	ID      string `json:"id"`
	Usage   *Usage `json:"usage"`
	Choices []struct {
		FinishReason string `json:"finish_reason"`
		Delta        struct {
			Role             string          `json:"role"`
			Content          string          `json:"content"`
			ReasoningContent string          `json:"reasoning_content"`
			ToolCalls        []sseToolCall   `json:"tool_calls"`
			ExtraContent     json.RawMessage `json:"extra_content"`
		} `json:"delta"`
	} `json:"choices"`
}

// stripExtraContent returns msgs without the provider-specific opaque
// extra_content of messages and tool calls. msgs itself is not changed.
func stripExtraContent(msgs []Message) []Message {
	out := make([]Message, len(msgs))
	for i, m := range msgs {
		m.ExtraContent = nil
		if len(m.ToolCalls) > 0 {
			calls := make([]ToolCall, len(m.ToolCalls))
			for j, tc := range m.ToolCalls {
				tc.ExtraContent = nil
				calls[j] = tc
			}
			m.ToolCalls = calls
		}
		out[i] = m
	}
	return out
}
