// SPDX-License-Identifier: Apache-2.0

package llm

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Work-Fort/Adjutant/native/internal/config"
	"github.com/Work-Fort/Adjutant/native/internal/network"
)

// maxResponseEventBytes bounds one event: the last one repeats the whole
// output, with its encrypted reasoning.
const maxResponseEventBytes = 64 << 20

// responsesReservedKeys are never overridden by extra_body: the runner sends
// the whole history itself, and the response parser relies on streaming.
var responsesReservedKeys = []string{
	"model", "messages", "input", "tools", "stream", "stream_options", "store",
	"previous_response_id", "conversation", "background",
}

// planUnsupportedKeys are rejected for requests that use a ChatGPT plan.
// https://developers.openai.com/siwc/token-sharing-open-source/preview-limitations
var planUnsupportedKeys = []string{
	"background", "conversation", "max_output_tokens", "max_tool_calls", "metadata", "moderation",
	"multi_agent", "previous_response_id", "prompt", "prompt_cache_retention", "safety_identifier",
	"temperature", "top_logprobs", "top_p", "truncation", "user",
}

// ResponsesOptions configure a ResponsesClient.
type ResponsesOptions struct {
	BaseURL string // without /responses
	// Provider is a config.Provider* name. For config.ProviderXAI, and for
	// xAI's own hosts, requests ask for encrypted reasoning by default.
	Provider string
	APIKey   string // bearer credential, "" = none
	// KeyFile, if set, holds the bearer credential instead of APIKey. It is
	// read again before every request, so a key that is replaced on disk (such
	// as the access token the ChatGPT keeper renews every hour) takes effect
	// without a restart. A request refused with HTTP 401 while the file got a
	// new key is sent once more with that key.
	KeyFile string
	TLS     config.TLSConfig
	Retry   RetryPolicy
	// PlanUsage restricts requests to what OpenAI accepts for a credential
	// that uses a ChatGPT plan, and refuses a credential that is not a plan's
	// access token (config.CheckPlanCredential).
	PlanUsage   bool
	Temperature *float64
	TopP        *float64
	ExtraBody   map[string]json.RawMessage
}

// ResponsesClient serves the agent loop's requests over the OpenAI Responses
// API. Nothing is stored at the provider: every request carries the whole
// history, and the model's output items go back unchanged.
type ResponsesClient struct {
	opts       ResponsesOptions
	httpClient *http.Client
	// includeReasoning asks for encrypted reasoning unless extra_body has an
	// include of its own.
	includeReasoning bool
	// vsock marks a vsock:// client: no extra_body and no raw output-item
	// replay go over the isolated transport.
	vsock bool
	// metadataKeys logs the shape of the first response.metadata event of a
	// plan's stream, once per client.
	metadataKeys sync.Once
}

// NewResponsesClient constructs a ResponsesClient.
func NewResponsesClient(o ResponsesOptions) (*ResponsesClient, error) {
	httpClient, endpoint, err := newHTTPClient(o.BaseURL, o.TLS)
	if err != nil {
		return nil, err
	}
	if network.IsVsockURL(o.BaseURL) && (o.APIKey != "" || o.KeyFile != "" || o.PlanUsage) {
		return nil, errVsockKeyed
	}
	vsock := network.IsVsockURL(o.BaseURL)
	if vsock {
		o.ExtraBody = nil
	}
	o.BaseURL = endpoint
	return &ResponsesClient{opts: o, httpClient: httpClient, vsock: vsock,
		includeReasoning: !vsock && (o.Provider == config.ProviderXAI || config.IsXAI(endpoint))}, nil
}

// responseItems are the output items of one response, in order (Message.Native).
type responseItems []json.RawMessage

type responsesMessage struct {
	Type    string `json:"type"`
	Role    string `json:"role"`
	Content string `json:"content"`
}

type responsesFunctionCall struct {
	Type      string `json:"type"`
	CallID    string `json:"call_id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type responsesFunctionOutput struct {
	Type   string `json:"type"`
	CallID string `json:"call_id"`
	Output any    `json:"output"` // string or []responsesContent
}

type responsesContent struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	ImageURL string `json:"image_url,omitempty"`
	Detail   string `json:"detail,omitempty"`
}

// responsesOutput is the output of a tool call. Images stay in it: a user
// message after it would start a new turn, for which OpenAI drops the reasoning
// of the current one.
func responsesOutput(m Message) any {
	if len(m.Images) == 0 {
		return m.Content
	}
	parts := []responsesContent{{Type: "input_text", Text: m.Content}}
	for _, img := range m.Images {
		parts = append(parts, responsesContent{Type: "input_image", ImageURL: img.dataURL(), Detail: "auto"})
	}
	return parts
}

type responsesTool struct {
	Type        string `json:"type"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Parameters  any    `json:"parameters"`
	// Strict is always sent. Without it, the API rewrites the schema.
	Strict bool `json:"strict"`
}

type responsesAdditionalTools struct {
	Type  string          `json:"type"`
	Role  string          `json:"role"`
	Tools []responsesTool `json:"tools"`
}

// Complete runs one streamed Responses request. It succeeds only after
// response.completed. Errors are classified and retried as by Client.
func (c *ResponsesClient) Complete(ctx context.Context, req ChatRequest) (ChatResponse, error) {
	body, err := c.requestBody(req)
	if err != nil {
		return ChatResponse{}, fmt.Errorf("build responses request: %w", err)
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return ChatResponse{}, fmt.Errorf("marshal responses request: %w", err)
	}
	_, limited := body["max_output_tokens"]
	return c.opts.Retry.run(ctx, func() (ChatResponse, error) {
		return c.completeOnce(ctx, payload, limited)
	})
}

func (c *ResponsesClient) requestBody(req ChatRequest) (map[string]any, error) {
	// A vsock:// run never replays a provider's raw output items: it sends
	// only structured message, function_call and function_call_output items.
	input := responsesInput(req.Messages, !c.vsock)
	body := map[string]any{
		"model":  req.Model,
		"stream": true,
		"store":  false,
	}
	if len(req.Tools) > 0 {
		tools := make([]responsesTool, len(req.Tools))
		for i, t := range req.Tools {
			f := t.Function
			tools[i] = responsesTool{Type: "function", Name: f.Name, Description: f.Description, Parameters: f.Parameters}
		}
		if c.opts.PlanUsage {
			// Plan usage takes plain functions only as an input item.
			input = append([]any{responsesAdditionalTools{Type: "additional_tools", Role: "developer", Tools: tools}}, input...)
		} else {
			body["tools"] = tools
		}
		if req.ToolChoice != nil {
			body["tool_choice"] = req.ToolChoice
		}
	}
	body["input"] = input
	if req.MaxOutputTokens > 0 {
		body["max_output_tokens"] = req.MaxOutputTokens
	}
	if c.opts.Temperature != nil {
		body["temperature"] = *c.opts.Temperature
	}
	if c.opts.TopP != nil {
		body["top_p"] = *c.opts.TopP
	}
	if c.includeReasoning {
		// Nothing is stored, so the reasoning is lost unless it comes back here.
		body["include"] = []string{"reasoning.encrypted_content"}
	}
	if err := c.addExtraBody(body, req.ReasoningEffort); err != nil {
		return nil, err
	}
	if c.opts.PlanUsage {
		for _, k := range planUnsupportedKeys {
			delete(body, k)
		}
	}
	return body, nil
}

// addExtraBody merges extra_body and the reasoning effort into body. The Chat
// Completions names for the effort and the output limit are translated, so that
// an extra_body written for openai-loop keeps working.
func (c *ResponsesClient) addExtraBody(body map[string]any, effort string) error {
	extra := maps.Clone(c.opts.ExtraBody)
	maps.DeleteFunc(extra, func(k string, v json.RawMessage) bool {
		return slices.Contains(responsesReservedKeys, k) || !json.Valid(v)
	})
	reasoning := map[string]any{}
	if effort != "" {
		reasoning["effort"] = effort
	}
	if v, ok := extra[reasoningEffortKey]; ok {
		reasoning["effort"] = v
	}
	if v, ok := extra["reasoning"]; ok {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(v, &fields); err != nil {
			return fmt.Errorf("extra_body reasoning must be an object: %w", err)
		}
		for k, f := range fields {
			reasoning[k] = f
		}
	}
	for _, k := range []string{"max_tokens", "max_completion_tokens"} {
		if v, ok := extra[k]; ok {
			body["max_output_tokens"] = v
		}
		delete(extra, k)
	}
	delete(extra, reasoningEffortKey)
	delete(extra, reasoningBudgetKey) // no Responses field takes a token budget
	for k, v := range extra {
		body[k] = v
	}
	delete(body, "reasoning")
	if len(reasoning) > 0 {
		body["reasoning"] = reasoning
	}
	return nil
}

// responsesInput maps the history onto input items. The system prompt is a
// developer message, not `instructions`: newer models append those after the
// input, where they are never cached, and plan usage rejects system messages.
func responsesInput(msgs []Message, replayNative bool) []any {
	input := make([]any, 0, len(msgs))
	for _, m := range msgs {
		switch m.Role {
		case "system":
			input = append(input, responsesMessage{"message", "developer", m.Content})
		case "tool":
			input = append(input, responsesFunctionOutput{"function_call_output", m.ToolCallID, responsesOutput(m)})
		case "assistant":
			if items, ok := m.Native.(responseItems); ok && replayNative {
				for _, item := range items {
					input = append(input, item)
				}
				continue
			}
			if m.Content != "" {
				input = append(input, responsesMessage{"message", "assistant", m.Content})
			}
			for _, tc := range m.ToolCalls {
				input = append(input, responsesFunctionCall{"function_call", tc.ID, tc.Function.Name, tc.Function.Arguments})
			}
		default:
			input = append(input, responsesMessage{"message", m.Role, m.Content})
		}
	}
	return input
}

func (c *ResponsesClient) completeOnce(ctx context.Context, payload []byte, limited bool) (ChatResponse, error) {
	cred := credential{key: c.opts.APIKey, file: c.opts.KeyFile}
	if c.opts.PlanUsage {
		// Never bill a plan's work as API usage: a key file swapped for an
		// API key is refused.
		cred.check = config.CheckPlanCredential
	}
	return withCredential(cred, func(key string) (ChatResponse, error) {
		return c.post(ctx, payload, limited, key)
	})
}

func (c *ResponsesClient) post(ctx context.Context, payload []byte, limited bool, apiKey string) (ChatResponse, error) {
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.opts.BaseURL+"/responses", bytes.NewReader(payload))
	if err != nil {
		return ChatResponse{}, fmt.Errorf("build responses request: %w", err)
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
		return ChatResponse{}, fmt.Errorf("post responses: %w", err)
	}
	defer resp.Body.Close()
	answered := time.Now()

	var onMetadata func([]byte)
	if c.opts.PlanUsage {
		onMetadata = c.logMetadataKeys
	}
	out, err := readResponse(resp, limited, onMetadata)
	if err != nil {
		var pe *providerError
		if errors.As(err, &pe) {
			pe.api = "responses"
			if c.opts.PlanUsage && pe.code == codePlanUsageLimit {
				out.PlanLimit = &PlanLimit{ErrorCode: codePlanUsageLimit, RetryAfter: planRetryAfter(resp.Header)}
				out.PlanLimit.ResetsInSeconds, out.PlanLimit.ResetsAt = planResets(pe.resetsIn, pe.resetsAt, answered)
			}
		}
		if id := resp.Header.Get("X-Request-Id"); id != "" {
			err = fmt.Errorf("%w (request id %s)", err, id)
		}
	}
	return out, err
}

// PlanLimit reports the plan or app limit and the provider's reset hints, if
// it sent valid ones. Never include provider messages, arbitrary codes or
// unvalidated header or body values.
type PlanLimit struct {
	ErrorCode  string `json:"error_code"`
	RetryAfter string `json:"retry_after,omitempty"`
	// ResetsInSeconds is the error object's resets_in_seconds as received.
	ResetsInSeconds *int64 `json:"resets_in_seconds,omitempty"`
	// ResetsAt is RFC 3339 UTC: the error object's resets_at (unix seconds),
	// else the response time plus ResetsInSeconds.
	ResetsAt string `json:"resets_at,omitempty"`
}

// maxPlanReset is the longest reset hint that is believed.
const maxPlanReset = 31 * 24 * time.Hour

// planResets validates the reset hints of an error object: integers only, not
// negative, and at most maxPlanReset after the answer.
func planResets(rawIn, rawAt json.RawMessage, answered time.Time) (*int64, string) {
	var in *int64
	if n, ok := planInt(rawIn); ok && n <= int64(maxPlanReset/time.Second) {
		in = &n
	}
	if at, ok := planInt(rawAt); ok && at <= answered.Add(maxPlanReset).Unix() {
		return in, time.Unix(at, 0).UTC().Format(time.RFC3339)
	}
	if in != nil {
		return in, answered.Add(time.Duration(*in) * time.Second).UTC().Format(time.RFC3339)
	}
	return nil, ""
}

// planInt parses a non-negative JSON integer; strings, fractions and null are
// refused.
func planInt(raw json.RawMessage) (int64, bool) {
	n, err := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64)
	return n, err == nil && n >= 0
}

// Preserve explicit zero and dates, unlike the duration used for scheduling retries.
func planRetryAfter(h http.Header) string {
	values := h.Values("Retry-After")
	if len(values) != 1 {
		return ""
	}
	v := strings.TrimSpace(values[0])
	if _, err := strconv.ParseUint(v, 10, 64); err == nil {
		return v
	}
	if t, err := http.ParseTime(v); err == nil {
		return t.UTC().Format(http.TimeFormat)
	}
	return ""
}

// readResponse maps a response. onMetadata, when set, gets the raw data of
// every response.metadata event of a stream.
func readResponse(resp *http.Response, limited bool, onMetadata func([]byte)) (ChatResponse, error) {
	if resp.StatusCode >= 400 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return ChatResponse{}, classifyHTTPError(resp.StatusCode, string(body), ParseRetryAfter(resp.Header.Get("Retry-After"), time.Now()))
	}
	if strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "application/json") {
		var obj responseObject
		if err := json.NewDecoder(io.LimitReader(resp.Body, maxResponseEventBytes)).Decode(&obj); err != nil {
			return ChatResponse{}, fmt.Errorf("decode response: %w", err)
		}
		return obj.result(limited)
	}
	return readResponseStream(resp.Body, limited, onMetadata)
}

// responseObject is a response as the API returns it.
type responseObject struct {
	ID                string        `json:"id"`
	Status            string        `json:"status"`
	Error             *apiError     `json:"error"`
	Output            responseItems `json:"output"`
	IncompleteDetails *struct {
		Reason string `json:"reason"`
	} `json:"incomplete_details"`
	Usage *struct {
		Input        int `json:"input_tokens"`
		Output       int `json:"output_tokens"`
		Total        int `json:"total_tokens"`
		InputDetails *struct {
			Cached *int `json:"cached_tokens"`
		} `json:"input_tokens_details"`
		OutputDetails *struct {
			Reasoning *int `json:"reasoning_tokens"`
		} `json:"output_tokens_details"`
	} `json:"usage"`
}

func (o responseObject) usage() Usage {
	if o.Usage == nil {
		return Usage{}
	}
	u := Usage{PromptTokens: o.Usage.Input, CompletionTokens: o.Usage.Output, TotalTokens: o.Usage.Total, Reported: true}
	if o.Usage.InputDetails != nil {
		u.CachedTokens = o.Usage.InputDetails.Cached
	}
	if o.Usage.OutputDetails != nil {
		u.ReasoningTokens = o.Usage.OutputDetails.Reasoning
	}
	return u
}

// result maps a finished response. limited says that the request had an output
// limit.
func (o responseObject) result(limited bool) (ChatResponse, error) {
	resp := ChatResponse{ID: o.ID, Usage: o.usage()}
	switch o.Status {
	case "completed":
		msg, err := messageFromItems(o.Output)
		if err != nil {
			return resp, err
		}
		resp.Message = msg
		resp.FinishReason = "stop"
		if len(msg.ToolCalls) > 0 {
			resp.FinishReason = "tool_calls"
		}
		return resp, nil
	case "failed":
		if o.Error == nil {
			return resp, errors.New("response failed without an error")
		}
		return resp, classifyAPIError(0, o.Error, 0)
	case "incomplete":
		reason := ""
		if o.IncompleteDetails != nil {
			reason = o.IncompleteDetails.Reason
		}
		if reason == "max_output_tokens" && !limited {
			// Also the reason when the context window is full, the only limit
			// of a request without its own.
			return resp, fmt.Errorf("%w: %w (%s)", ErrContextOverflow, ErrOutputLimit, reason)
		}
		if reason == "max_output_tokens" {
			return resp, fmt.Errorf("%w (%s)", ErrOutputLimit, reason)
		}
		return resp, fmt.Errorf("response incomplete (%s)", reason)
	}
	return resp, fmt.Errorf("response ended with status %q", o.Status)
}

// responseEvent holds the fields of all stream events the runner reads.
type responseEvent struct {
	Type        string          `json:"type"`
	OutputIndex int             `json:"output_index"`
	Item        json.RawMessage `json:"item"`
	Delta       json.RawMessage `json:"delta"`
	Arguments   string          `json:"arguments"`
	Response    responseObject  `json:"response"`
	// Type "error"; some endpoints nest these in an error object instead.
	Code            any             `json:"code"`
	Message         string          `json:"message"`
	ResetsAt        json.RawMessage `json:"resets_at"`
	ResetsInSeconds json.RawMessage `json:"resets_in_seconds"`
	Error           *apiError       `json:"error"`
}

// streamedItem is an output item while it is streamed.
type streamedItem struct {
	item      json.RawMessage
	done      bool
	arguments strings.Builder
}

func readResponseStream(r io.Reader, limited bool, onMetadata func([]byte)) (ChatResponse, error) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64*1024), maxResponseEventBytes)
	items := map[int]*streamedItem{}
	at := func(i int) *streamedItem {
		if items[i] == nil {
			items[i] = &streamedItem{}
		}
		return items[i]
	}
	for scanner.Scan() {
		data, ok := strings.CutPrefix(scanner.Text(), "data:")
		data = strings.TrimSpace(data)
		if !ok || data == "" || data == "[DONE]" {
			continue
		}
		var ev responseEvent
		if err := json.Unmarshal([]byte(data), &ev); err != nil {
			return ChatResponse{}, fmt.Errorf("decode responses event: %w", err)
		}
		switch ev.Type {
		case "response.metadata":
			if onMetadata != nil {
				onMetadata([]byte(data))
			}
		case "response.output_item.added":
			at(ev.OutputIndex).item = ev.Item
		case "response.output_item.done":
			it := at(ev.OutputIndex)
			it.item, it.done = ev.Item, true
		case "response.function_call_arguments.delta":
			var delta string
			if err := json.Unmarshal(ev.Delta, &delta); err != nil {
				return ChatResponse{}, fmt.Errorf("decode function arguments delta: %w", err)
			}
			at(ev.OutputIndex).arguments.WriteString(delta)
		case "response.function_call_arguments.done":
			if ev.Arguments != "" {
				args := &at(ev.OutputIndex).arguments
				args.Reset()
				args.WriteString(ev.Arguments)
			}
		case "response.completed", "response.failed", "response.incomplete":
			obj := ev.Response
			obj.Status = strings.TrimPrefix(ev.Type, "response.")
			if obj.Status == "completed" && len(obj.Output) == 0 {
				output, err := assembleItems(items)
				if err != nil {
					return ChatResponse{ID: obj.ID, Usage: obj.usage()}, err
				}
				obj.Output = output
			}
			return obj.result(limited)
		case "error":
			apiErr := ev.Error
			if apiErr == nil {
				apiErr = &apiError{Code: ev.Code, Message: ev.Message, ResetsAt: ev.ResetsAt, ResetsInSeconds: ev.ResetsInSeconds}
			} else if apiErr.Code == nil {
				apiErr.Code = ev.Code
			}
			return ChatResponse{}, classifyAPIError(0, apiErr, 0)
		}
	}
	if err := scanner.Err(); err != nil {
		return ChatResponse{}, fmt.Errorf("read responses stream: %w", err)
	}
	return ChatResponse{}, errors.New("responses stream ended before response.completed")
}

// assembleItems returns the streamed items in order, for endpoints whose last
// event does not repeat them.
func assembleItems(items map[int]*streamedItem) (responseItems, error) {
	var out responseItems
	for _, i := range slices.Sorted(maps.Keys(items)) {
		it := items[i]
		item := it.item
		var call responsesFunctionCall
		if len(item) > 0 {
			if err := json.Unmarshal(item, &call); err != nil && it.done {
				return nil, fmt.Errorf("decode output item: %w", err)
			}
		}
		isCall := call.Type == "function_call"
		if !it.done && !isCall {
			return nil, fmt.Errorf("output item %d was not finished", i)
		}
		if isCall && call.Arguments == "" && it.arguments.Len() > 0 {
			var err error
			if item, err = setItemField(item, "arguments", it.arguments.String()); err != nil {
				return nil, err
			}
		}
		out = append(out, item)
	}
	return out, nil
}

func setItemField(item json.RawMessage, key, value string) (json.RawMessage, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(item, &fields); err != nil {
		return nil, fmt.Errorf("decode output item: %w", err)
	}
	v, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	fields[key] = v
	return json.Marshal(fields)
}

// messageFromItems maps output items onto an assistant message, which keeps
// them in Native.
func messageFromItems(items responseItems) (Message, error) {
	msg := Message{Role: "assistant"}
	native := make(responseItems, 0, len(items))
	var all, final, reasoning strings.Builder
	for _, raw := range items {
		var item struct {
			Type    string `json:"type"`
			Phase   string `json:"phase"`
			Content []struct {
				Type    string `json:"type"`
				Text    string `json:"text"`
				Refusal string `json:"refusal"`
			} `json:"content"`
			CallID    string `json:"call_id"`
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		}
		if err := json.Unmarshal(raw, &item); err != nil {
			return Message{}, fmt.Errorf("decode output item: %w", err)
		}
		switch item.Type {
		case "message":
			for _, part := range item.Content {
				text := part.Text + part.Refusal
				all.WriteString(text)
				if item.Phase == "final_answer" {
					final.WriteString(text)
				}
			}
		case "reasoning":
			for _, part := range item.Content {
				reasoning.WriteString(part.Text)
			}
		case "function_call":
			if strings.TrimSpace(item.CallID) == "" {
				item.CallID = newToolCallID()
				var err error
				if raw, err = setItemField(raw, "call_id", item.CallID); err != nil {
					return Message{}, err
				}
			}
			msg.ToolCalls = append(msg.ToolCalls, ToolCall{
				ID:       item.CallID,
				Type:     "function",
				Function: FunctionCall{Name: item.Name, Arguments: item.Arguments},
			})
		default:
			log.Printf("adjutant-native: keeping output item of unknown type %q", item.Type)
		}
		native = append(native, raw)
	}
	msg.Content = all.String()
	if final.Len() > 0 {
		msg.Content = final.String() // without the commentary before it
	}
	msg.ReasoningContent = reasoning.String()
	msg.Native = native
	return msg, nil
}

// Bounds of the response.metadata shape log.
const (
	maxMetadataKeys   = 64
	maxMetadataKeyLen = 64
)

// logMetadataKeys logs the key names of a plan's first response.metadata
// event, so that a quota signal in it can be found: the top-level keys, and
// the keys one level down in objects that look like quota fields or that hold
// the metadata itself. Values are never logged. An event that is no JSON
// object is ignored and does not use up the log.
func (c *ResponsesClient) logMetadataKeys(data []byte) {
	keys, ok := metadataKeyNames(data)
	if !ok {
		return
	}
	c.metadataKeys.Do(func() {
		log.Printf("adjutant-native: response.metadata keys: %s", strings.Join(keys, ","))
	})
}

// metadataKeyNames gives the sorted, sanitized key names of a JSON object,
// with "parent.child" names for the objects metadataKeyExpands names, at most
// maxMetadataKeys of them. ok is false for anything but a non-empty object.
func metadataKeyNames(data []byte) (names []string, ok bool) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(data, &top); err != nil || len(top) == 0 {
		return nil, false
	}
	for _, k := range slices.Sorted(maps.Keys(top)) {
		parent := sanitizeMetadataKey(k)
		names = append(names, parent)
		if !metadataKeyExpands(k) {
			continue
		}
		var sub map[string]json.RawMessage
		if json.Unmarshal(top[k], &sub) != nil {
			continue
		}
		for _, child := range slices.Sorted(maps.Keys(sub)) {
			names = append(names, parent+"."+sanitizeMetadataKey(child))
		}
	}
	slices.Sort(names)
	names = slices.Compact(names)
	if len(names) > maxMetadataKeys {
		names = append(names[:maxMetadataKeys], "...")
	}
	return names, true
}

// metadataKeyExpands says whether the keys inside a top-level field are
// logged too.
func metadataKeyExpands(key string) bool {
	k := strings.ToLower(key)
	if k == "metadata" {
		return true
	}
	for _, s := range []string{"quota", "limit", "usage", "rate", "window"} {
		if strings.Contains(k, s) {
			return true
		}
	}
	return false
}

// sanitizeMetadataKey keeps a key name to maxMetadataKeyLen printable ASCII
// characters; others become '?', and separators of the log line '_'.
func sanitizeMetadataKey(k string) string {
	var b strings.Builder
	for _, r := range k {
		if b.Len() >= maxMetadataKeyLen {
			break
		}
		switch {
		case r == ',' || r == '.' || r == ' ':
			b.WriteByte('_')
		case r > 0x20 && r < 0x7f:
			b.WriteRune(r)
		default:
			b.WriteByte('?')
		}
	}
	return b.String()
}
