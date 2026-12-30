// SPDX-License-Identifier: Apache-2.0

// Package anthropic implements the anthropic-loop harness: it serves the
// agent loop's Chat-Completions-shaped requests (llm.ChatRequest) over the
// Anthropic Messages API using the official Go SDK.
package anthropic

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	sdk "github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"
	"github.com/anthropics/anthropic-sdk-go/packages/param"

	"github.com/Work-Fort/Adjutant/native/internal/config"
	"github.com/Work-Fort/Adjutant/native/internal/llm"
)

// minThinkingTopP is the lowest top_p the Messages API accepts with thinking on
// (https://platform.claude.com/docs/en/build-with-claude/thinking).
const minThinkingTopP = 0.95

// reservedBodyKeys are never overridden by extra_body.
var reservedBodyKeys = map[string]bool{
	"model": true, "messages": true, "tools": true, "stream": true, "system": true,
	// Server-side compaction is only ever asked for by the runner.
	"context_management": true,
}

// Options configure a Client.
type Options struct {
	BaseURL    string
	APIKey     string
	AuthScheme string // "x-api-key" (default) or "bearer"
	// KeyFile, when set, is read before every request and replaces APIKey,
	// so a key replaced in the file (such as by the auth keeper) is used
	// without a restart. A missing or empty file refuses the request.
	KeyFile     string
	TLS         config.TLSConfig
	MaxTokens   int
	Thinking    string // adaptive (default) | enabled | off
	Effort      string // optional output_config.effort
	PromptCache bool
	// ServerCompaction lets requests with llm.ChatRequest.ServerCompactTrigger
	// ask the API to compact the history (beta compact_20260112).
	ServerCompaction bool
	MaxRetries       int
	Temperature      *float64
	TopP             *float64
	ExtraBody        map[string]json.RawMessage
	// HTTPClient overrides the transport (tests).
	HTTPClient *http.Client
}

// Client is an llm Completer backed by the Anthropic Messages API.
type Client struct {
	api  sdk.Client
	opts Options
	// samplingWarning logs dropped temperature / top_p once per process.
	samplingWarning sync.Once
	// unsupported remembers, per model, the thinking / effort controls the
	// API rejected, so later requests leave them out (see learnUnsupported).
	mu          sync.Mutex
	unsupported map[string]modelLimits
}

// modelLimits are the request controls a model rejected with a 400.
type modelLimits struct {
	noAdaptive bool // "adaptive thinking is not supported on this model" (Claude 4.5 and older)
	noEnabled  bool // "thinking.type.enabled is not supported" (newer models: adaptive only)
	noEffort   bool // "This model does not support the effort parameter."
	// noCompaction: the model (or the endpoint, such as a gateway without
	// the beta) rejected server-side compaction; the loop compacts itself.
	noCompaction bool
}

// compactBeta is the beta that enables the compact_20260112 edit.
const compactBeta = sdk.AnthropicBetaCompact2026_01_12

// ServerCompaction reports whether requests for model may ask the API to
// compact the history. It turns false for a model once the API rejected
// compaction for it.
func (c *Client) ServerCompaction(model string) bool {
	return c.opts.ServerCompaction && !c.limits(model).noCompaction
}

// NewClient builds a Messages API client. SDK environment defaults
// (ANTHROPIC_API_KEY, ANTHROPIC_BASE_URL, profiles) are ignored so only the
// resolved Adjutant config is used. An empty APIKey sends no auth header
// (keyless gateways).
func NewClient(o Options) (*Client, error) {
	httpClient := o.HTTPClient
	if httpClient == nil {
		transport, err := config.ProviderTransport(o.TLS)
		if err != nil {
			return nil, err
		}
		// A redirect to another origin would carry the key along.
		httpClient = &http.Client{Transport: transport, Timeout: llm.RequestTimeout, CheckRedirect: sameOrigin}
	}
	if o.BaseURL == "" {
		o.BaseURL = config.AnthropicBaseURL
	}
	if o.MaxTokens <= 0 {
		o.MaxTokens = 64000
	}
	if o.MaxRetries < 0 {
		o.MaxRetries = 0
	}
	reqOpts := []option.RequestOption{
		option.WithoutEnvironmentDefaults(),
		option.WithBaseURL(strings.TrimRight(o.BaseURL, "/") + "/"),
		option.WithHTTPClient(httpClient),
		option.WithMaxRetries(o.MaxRetries),
	}
	if o.APIKey != "" {
		if strings.EqualFold(o.AuthScheme, "bearer") {
			reqOpts = append(reqOpts, option.WithAuthToken(o.APIKey))
		} else {
			reqOpts = append(reqOpts, option.WithAPIKey(o.APIKey))
		}
	}
	return &Client{api: sdk.NewClient(reqOpts...), opts: o}, nil
}

// maxCapabilityRetries bounds how often one Complete call resends a request
// after learning that the model rejects a thinking or effort control (each
// 400 names one control, so at most two can be learned). A rejected server
// compaction is never resent here: Complete returns
// llm.ErrServerCompactionUnsupported and the runner rebuilds the request.
const maxCapabilityRetries = 2

// Complete runs one streamed Messages API request. When the model rejects the
// configured thinking type or effort with a 400, the request is resent once
// per learned limit without that control and the limit is remembered for the
// model. When it rejects server-side compaction, that is remembered too, but
// the request is not resent: Complete returns an error wrapping
// llm.ErrServerCompactionUnsupported, so that the caller refreshes
// authorization and rebuilds the request without it.
func (c *Client) Complete(ctx context.Context, req llm.ChatRequest) (llm.ChatResponse, error) {
	for attempt := 0; ; attempt++ {
		params, err := c.buildParams(req)
		if err != nil {
			return llm.ChatResponse{}, err
		}
		keyOpts, err := c.keyOptions()
		if err != nil {
			return llm.ChatResponse{}, err
		}
		if before := llm.Attempts(ctx).BeforeSend; before != nil {
			keyOpts = append(keyOpts, option.WithMiddleware(func(req *http.Request, next option.MiddlewareNext) (*http.Response, error) {
				before()
				return next(req)
			}))
		}
		compactTrigger := c.compactTrigger(req)
		if compactTrigger > 0 {
			// No transparent SDK retry: every resend of a request that may
			// compact the history goes back to the runner, which refreshes
			// authorization and rebuilds it first.
			keyOpts = append(keyOpts, option.WithMaxRetries(0))
		}
		var resp llm.ChatResponse
		if compactTrigger > 0 || hasCompaction(req.Messages) {
			resp, err = c.streamCompacting(ctx, params, compactTrigger, keyOpts)
		} else {
			resp, err = c.stream(ctx, params, keyOpts)
		}
		if err == nil {
			return resp, nil
		}
		if compactTrigger > 0 && c.learnCompactionUnsupported(req.Model, err) {
			// Only the sentinel is wrapped, so that no caller (such as the
			// image retry on llm.ErrRequestRejected) resends this request.
			return llm.ChatResponse{}, fmt.Errorf("%w: %v", llm.ErrServerCompactionUnsupported, classifyError(err))
		}
		if attempt < maxCapabilityRetries && c.learnUnsupported(req.Model, params, err) {
			if compactTrigger > 0 {
				// Not resent here: the runner refreshes and rebuilds first.
				return llm.ChatResponse{}, fmt.Errorf("%w: %v", llm.ErrCapabilityDowngrade, classifyError(err))
			}
			continue
		}
		return llm.ChatResponse{}, classifyError(err)
	}
}

// learnUnsupported records a thinking / effort control that model rejected
// in params and reports whether resending without it can help.
func (c *Client) learnUnsupported(model string, params sdk.MessageNewParams, err error) bool {
	var apiErr *sdk.Error
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusBadRequest {
		return false
	}
	lower := strings.ToLower(apiErr.RawJSON())
	c.mu.Lock()
	defer c.mu.Unlock()
	lim := c.unsupported[model]
	before := lim
	switch {
	case params.Thinking.OfAdaptive != nil && strings.Contains(lower, "adaptive thinking is not supported"):
		lim.noAdaptive = true
	case params.Thinking.OfEnabled != nil && strings.Contains(lower, "thinking.type.enabled") && strings.Contains(lower, "not supported"):
		lim.noEnabled = true
	case params.OutputConfig.Effort != "" && strings.Contains(lower, "does not support the effort parameter"):
		lim.noEffort = true
	}
	if lim == before {
		return false
	}
	if c.unsupported == nil {
		c.unsupported = map[string]modelLimits{}
	}
	c.unsupported[model] = lim
	log.Printf("adjutant-native: anthropic model %s rejected a request control; resending without it (adaptive=%t enabled=%t effort=%t)",
		model, !lim.noAdaptive, !lim.noEnabled, !lim.noEffort)
	return true
}

// learnCompactionUnsupported reports whether err is an explicit HTTP 400
// rejecting the server-side compaction feature (the compact_20260112 edit,
// context_management or the compact-2026-01-12 beta) and then remembers that
// model cannot compact. Other errors (validation, overflow, auth, failures
// after the stream started) are not.
func (c *Client) learnCompactionUnsupported(model string, err error) bool {
	var apiErr *sdk.Error
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusBadRequest {
		return false
	}
	if !compactionRejected(apiErr.RawJSON()) {
		return false
	}
	c.mu.Lock()
	lim := c.unsupported[model]
	lim.noCompaction = true
	if c.unsupported == nil {
		c.unsupported = map[string]modelLimits{}
	}
	c.unsupported[model] = lim
	c.mu.Unlock()
	log.Printf("adjutant-native: anthropic model %s rejected server-side compaction; the runner compacts the history itself", model)
	return true
}

// compactionRejected says whether the body of a 400 rejects the compaction
// feature itself: it names the feature and says it is not supported.
func compactionRejected(raw string) bool {
	var env struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	_ = json.Unmarshal([]byte(raw), &env)
	lower := strings.ToLower(env.Error.Message)
	if lower == "" || strings.Contains(lower, "prompt is too long") {
		return false
	}
	// A field-level validation error (a field path such as
	// "context_management.edits.0.trigger", an unknown or extra field) is a
	// malformed request, not a feature the model lacks.
	for _, s := range []string{"context_management.", ".edits", "edits.", "unknown field", "extra inputs", "field required", "invalid type"} {
		if strings.Contains(lower, s) {
			return false
		}
	}
	feature := strings.Contains(lower, "compact") || strings.Contains(lower, "context_management")
	unsupported := false
	for _, s := range []string{"not supported", "unsupported", "does not support", "not available", "not enabled"} {
		if strings.Contains(lower, s) {
			unsupported = true
			break
		}
	}
	return feature && unsupported
}

func (c *Client) limits(model string) modelLimits {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.unsupported[model]
}

// errStreamTruncated is returned when a stream ended cleanly without a full
// message lifecycle (message_start, every content block closed, a
// message_delta with a stop_reason, then message_stop): the reply may be
// incomplete. The SDK accumulator alone does not catch this, it accepts
// unfinished blocks and an empty stop reason.
var errStreamTruncated = errors.New("anthropic stream ended before message_stop")

// streamLifecycle tracks the SSE events of one message so a reply is only
// committed after a complete, well-ordered stream.
type streamLifecycle struct {
	sawStart   bool
	sawDelta   bool
	sawStop    bool
	invalid    bool
	openBlocks map[int64]bool
}

func (l *streamLifecycle) observe(typ string, index int64, stopReason string) {
	if l.openBlocks == nil {
		l.openBlocks = map[int64]bool{}
	}
	if l.sawStop {
		// Nothing may follow message_stop.
		l.invalid = true
		return
	}
	switch typ {
	case "message_start":
		if l.sawStart {
			l.invalid = true
		}
		l.sawStart = true
	case "content_block_start":
		if !l.sawStart || l.sawDelta || l.openBlocks[index] {
			l.invalid = true
		}
		l.openBlocks[index] = true
	case "content_block_delta":
		// A delta belongs to an open block: never to an unopened or
		// already closed index, nor after the final message_delta.
		if !l.openBlocks[index] || l.sawDelta {
			l.invalid = true
		}
	case "content_block_stop":
		if !l.openBlocks[index] {
			l.invalid = true
		}
		delete(l.openBlocks, index)
	case "message_delta":
		if !l.sawStart {
			l.invalid = true
		}
		if stopReason != "" {
			// The final message_delta comes after every block closed.
			if len(l.openBlocks) > 0 {
				l.invalid = true
			}
			l.sawDelta = true
		}
	case "message_stop":
		if !l.sawStart || !l.sawDelta || len(l.openBlocks) > 0 {
			l.invalid = true
		}
		l.sawStop = true
	}
}

// complete reports whether the stream finished a whole message whose
// accumulated stop reason is stopReason.
func (l *streamLifecycle) complete(stopReason string) bool {
	return !l.invalid && l.sawStart && l.sawDelta && l.sawStop && len(l.openBlocks) == 0 && stopReason != ""
}

// stream sends params and accumulates the streamed message. Errors are
// returned unclassified so Complete can inspect the SDK error.
func (c *Client) stream(ctx context.Context, params sdk.MessageNewParams, keyOpts []option.RequestOption) (llm.ChatResponse, error) {
	stream := c.api.Messages.NewStreaming(ctx, params, append(c.extraBodyOptions(), keyOpts...)...)
	var msg sdk.Message
	var life streamLifecycle
	for stream.Next() {
		ev := stream.Current()
		life.observe(ev.Type, ev.Index, string(ev.Delta.StopReason))
		if err := msg.Accumulate(ev); err != nil {
			_ = stream.Close()
			return llm.ChatResponse{}, fmt.Errorf("accumulate messages stream: %w", err)
		}
	}
	if err := stream.Err(); err != nil {
		_ = stream.Close()
		return llm.ChatResponse{}, err
	}
	_ = stream.Close()
	if !life.complete(string(msg.StopReason)) {
		return llm.ChatResponse{}, errStreamTruncated
	}
	return toChatResponse(msg)
}

// compactTrigger is the server-side compaction trigger of req, or 0 when the
// request does not ask for one or the model cannot compact.
func (c *Client) compactTrigger(req llm.ChatRequest) int {
	if req.ServerCompactTrigger < llm.MinServerCompactTrigger || !c.ServerCompaction(req.Model) {
		return 0
	}
	return req.ServerCompactTrigger
}

// compactedBlocks are the native blocks of an assistant message that carries a
// server-side compaction block. Requests whose history holds one go through
// the beta endpoint, also without a trigger (summaries for a handoff or the
// loop's own compaction after an overflow).
type compactedBlocks []sdk.ContentBlockParamUnion

func hasCompaction(msgs []llm.Message) bool {
	for _, m := range msgs {
		if _, ok := m.Native.(compactedBlocks); ok {
			return true
		}
	}
	return false
}

// streamCompacting sends params through the beta Messages endpoint, with the
// compact_20260112 context management edit at trigger input tokens when
// trigger > 0. params
// are sent as built for the stable endpoint (the beta accepts the same body);
// compaction blocks kept in the history are sent back verbatim as raw
// blocks.
func (c *Client) streamCompacting(ctx context.Context, params sdk.MessageNewParams, trigger int, keyOpts []option.RequestOption) (llm.ChatResponse, error) {
	body, err := json.Marshal(params)
	if err != nil {
		return llm.ChatResponse{}, fmt.Errorf("anthropic request: %w", err)
	}
	edit := sdk.BetaContextManagementConfigParam{
		Edits: []sdk.BetaContextManagementConfigEditUnionParam{{
			OfCompact20260112: &sdk.BetaCompact20260112EditParam{
				Trigger: sdk.BetaInputTokensTriggerParam{Value: int64(trigger)},
			},
		}},
	}
	opts := append(c.extraBodyOptions(), option.WithHeaderAdd("anthropic-beta", string(compactBeta)))
	if trigger > 0 {
		opts = append(opts, option.WithJSONSet("context_management", edit))
	}
	betaParams := param.Override[sdk.BetaMessageNewParams](json.RawMessage(body))
	stream := c.api.Beta.Messages.NewStreaming(ctx, betaParams, append(opts, keyOpts...)...)
	var msg sdk.BetaMessage
	var life streamLifecycle
	for stream.Next() {
		ev := stream.Current()
		life.observe(ev.Type, ev.Index, string(ev.Delta.StopReason))
		if err := msg.Accumulate(ev); err != nil {
			_ = stream.Close()
			return llm.ChatResponse{}, fmt.Errorf("accumulate messages stream: %w", err)
		}
	}
	if err := stream.Err(); err != nil {
		_ = stream.Close()
		return llm.ChatResponse{}, err
	}
	_ = stream.Close()
	if !life.complete(string(msg.StopReason)) {
		// Never commit a partial reply: no compaction, no tool calls.
		return llm.ChatResponse{}, errStreamTruncated
	}
	return betaToChatResponse(msg)
}

// betaToChatResponse is toChatResponse for a beta message. Every block is kept
// in Message.Native as the raw block the API returned, so thinking signatures
// and compaction blocks go back unchanged.
func betaToChatResponse(msg sdk.BetaMessage) (llm.ChatResponse, error) {
	switch msg.StopReason {
	case sdk.BetaStopReasonRefusal:
		return llm.ChatResponse{}, fmt.Errorf("anthropic: model refused the request (stop_reason=refusal)")
	case sdk.BetaStopReasonModelContextWindowExceeded:
		return llm.ChatResponse{}, fmt.Errorf("%w: stop_reason=model_context_window_exceeded", llm.ErrContextOverflow)
	}
	out := llm.Message{Role: "assistant"}
	var text, thinking strings.Builder
	native := make([]sdk.ContentBlockParamUnion, 0, len(msg.Content))
	compacted := false
	for _, block := range msg.Content {
		if b, ok := block.AsAny().(sdk.BetaCompactionBlock); ok && (!b.JSON.Content.Valid() || b.Content == "") {
			// A compaction block without a summary is a failed compaction:
			// nothing was compacted, the history stays as it is, and the
			// block is not sent back.
			continue
		}
		raw, err := json.Marshal(block.ToParam())
		if err != nil {
			return llm.ChatResponse{}, fmt.Errorf("anthropic response block %s: %w", block.Type, err)
		}
		native = append(native, param.Override[sdk.ContentBlockParamUnion](json.RawMessage(raw)))
		switch b := block.AsAny().(type) {
		case sdk.BetaTextBlock:
			text.WriteString(b.Text)
		case sdk.BetaThinkingBlock:
			thinking.WriteString(b.Thinking)
		case sdk.BetaCompactionBlock:
			compacted = true
		case sdk.BetaToolUseBlock:
			args := b.JSON.Input.Raw()
			if strings.TrimSpace(args) == "" {
				args = "{}"
			}
			out.ToolCalls = append(out.ToolCalls, llm.ToolCall{
				ID:       b.ID,
				Type:     "function",
				Function: llm.FunctionCall{Name: b.Name, Arguments: args},
			})
		}
	}
	out.Content = text.String()
	out.ReasoningContent = thinking.String()
	out.Native = native
	if compacted {
		out.Native = compactedBlocks(native)
	}

	finish := "stop"
	switch msg.StopReason {
	case sdk.BetaStopReasonToolUse:
		finish = "tool_calls"
	case sdk.BetaStopReasonMaxTokens:
		finish = "length"
		log.Printf("adjutant-native: anthropic response hit max_tokens")
	}
	usage, contextPrompt, contextCompletion := betaUsage(msg)
	if d := msg.Usage.OutputTokensDetails; d.JSON.ThinkingTokens.Valid() {
		thinking := int(d.ThinkingTokens)
		usage.ReasoningTokens = &thinking
	}
	return llm.ChatResponse{ID: msg.ID, Message: out, FinishReason: finish, Usage: usage, Compacted: compacted, ContextPromptTokens: contextPrompt, ContextCompletionTokens: contextCompletion}, nil
}

// betaUsage returns the billed usage of msg and the size of its context.
// The top-level usage excludes server-side compaction steps, which are billed
// as their own iterations: their tokens are added once to the totals (message
// iterations are already in them). The context the reply was generated from
// is the input of the last message iteration (the top-level input without
// iterations), never the billed sum; its output is that of the last message
// iteration (the top-level output without iterations).
func betaUsage(msg sdk.BetaMessage) (llm.Usage, int, int) {
	u := msg.Usage
	prompt := int(u.InputTokens + u.CacheReadInputTokens + u.CacheCreationInputTokens)
	completion := int(u.OutputTokens)
	contextPrompt, contextCompletion := prompt, completion
	cachedRead := int(u.CacheReadInputTokens)
	cachedValid := u.JSON.CacheReadInputTokens.Valid() || u.CacheReadInputTokens > 0
	usage := llm.Usage{Reported: msg.JSON.Usage.Valid()}
	for _, it := range u.Iterations {
		switch it.Type {
		case "compaction":
			prompt += int(it.InputTokens + it.CacheReadInputTokens + it.CacheCreationInputTokens)
			completion += int(it.OutputTokens)
			if it.CacheReadInputTokens > 0 {
				cachedRead += int(it.CacheReadInputTokens)
				cachedValid = true
			}
		case "message":
			contextPrompt = int(it.InputTokens + it.CacheReadInputTokens + it.CacheCreationInputTokens)
			contextCompletion = int(it.OutputTokens)
		}
	}
	usage.PromptTokens, usage.CompletionTokens = prompt, completion
	usage.TotalTokens = prompt + completion
	if cachedValid {
		usage.CachedTokens = &cachedRead
	}
	return usage, contextPrompt, contextCompletion
}

// keyOptions returns the request options that carry the key read from the key
// file now; none without a key file.
func (c *Client) keyOptions() ([]option.RequestOption, error) {
	if c.opts.KeyFile == "" {
		return nil, nil
	}
	key, err := llm.ReadKeyFile(c.opts.KeyFile)
	if err != nil {
		return nil, err
	}
	if strings.EqualFold(c.opts.AuthScheme, "bearer") {
		return []option.RequestOption{option.WithAuthToken(key)}, nil
	}
	return []option.RequestOption{option.WithAPIKey(key)}, nil
}

func (c *Client) extraBodyOptions() []option.RequestOption {
	var out []option.RequestOption
	for k, v := range c.opts.ExtraBody {
		if reservedBodyKeys[k] || !json.Valid(v) {
			continue
		}
		out = append(out, option.WithJSONSet(escapePath(k), json.RawMessage(v)))
	}
	return out
}

// escapePath escapes sjson path metacharacters so a key is set verbatim at
// the top level.
func escapePath(k string) string {
	r := strings.NewReplacer(`\`, `\\`, ".", `\.`, "*", `\*`, "?", `\?`, "|", `\|`, "#", `\#`, "@", `\@`, ":", `\:`)
	return r.Replace(k)
}

func (c *Client) buildParams(req llm.ChatRequest) (sdk.MessageNewParams, error) {
	maxTokens := c.opts.MaxTokens
	if req.MaxOutputTokens > 0 {
		maxTokens = req.MaxOutputTokens
	}
	params := sdk.MessageNewParams{
		Model:     sdk.Model(req.Model),
		MaxTokens: int64(maxTokens),
	}
	cache := sdk.NewCacheControlEphemeralParam()

	system, msgs := ConvertMessages(req.Messages)
	if system != "" {
		block := sdk.TextBlockParam{Text: system}
		if c.opts.PromptCache {
			block.CacheControl = cache
		}
		params.System = []sdk.TextBlockParam{block}
	}
	if c.opts.PromptCache && len(msgs) > 0 {
		markLastBlockCached(&msgs[len(msgs)-1], cache)
	}
	params.Messages = msgs

	for _, t := range req.Tools {
		schema, err := toInputSchema(t.Function.Parameters)
		if err != nil {
			return params, fmt.Errorf("tool %s schema: %w", t.Function.Name, err)
		}
		tp := sdk.ToolParam{Name: t.Function.Name, InputSchema: schema}
		if t.Function.Description != "" {
			tp.Description = sdk.String(t.Function.Description)
		}
		params.Tools = append(params.Tools, sdk.ToolUnionParam{OfTool: &tp})
	}
	if len(params.Tools) > 0 {
		params.ToolChoice = sdk.ToolChoiceUnionParam{OfAuto: &sdk.ToolChoiceAutoParam{}}
	}

	effort, thinkingOff := requestEffort(req.ReasoningEffort, c.opts.Effort)
	lim := c.limits(req.Model)
	thinking := c.opts.Thinking
	switch {
	case thinkingOff:
		thinking = "off"
	case thinking == "enabled" && lim.noEnabled:
		thinking = "adaptive"
	case thinking != "off" && thinking != "enabled" && lim.noAdaptive:
		thinking = "enabled"
	}
	switch thinking {
	case "off":
	case "enabled":
		budget := req.ReasoningBudgetTokens
		if budget >= 1024 && budget < maxTokens {
			params.Thinking = sdk.ThinkingConfigParamOfEnabled(int64(budget))
		}
	default:
		params.Thinking = sdk.ThinkingConfigParamUnion{OfAdaptive: &sdk.ThinkingConfigAdaptiveParam{}}
	}
	if effort != "" && !lim.noEffort {
		params.OutputConfig = sdk.OutputConfigParam{Effort: sdk.OutputConfigEffort(effort)}
	}
	temp, topP := req.Temperature, req.TopP
	if temp == nil {
		temp = c.opts.Temperature
	}
	if topP == nil {
		topP = c.opts.TopP
	}
	if params.Thinking.OfAdaptive != nil || params.Thinking.OfEnabled != nil {
		// With thinking on, temperature must be unset or 1 (the default, so
		// omitting it is equivalent) and top_p at least minThinkingTopP.
		dropTemp := temp != nil && *temp != 1
		dropTopP := topP != nil && *topP < minThinkingTopP
		if dropTemp || dropTopP {
			c.samplingWarning.Do(func() {
				log.Printf("adjutant-native: ignoring temperature/top_p values that Anthropic rejects while thinking is on")
			})
		}
		temp = nil
		if dropTopP {
			topP = nil
		}
	}
	if temp != nil {
		params.Temperature = sdk.Float(*temp)
	}
	if topP != nil {
		params.TopP = sdk.Float(*topP)
	}
	return params, nil
}

// requestEffort picks the output_config.effort of a request: the request's
// reasoning effort (ADJUTANT_REASONING_EFFORT / ADJUTANT_COMPACT_REASONING_EFFORT
// or Hive settings.reasoning_effort / compact_reasoning_effort) when set, else
// ADJUTANT_ANTHROPIC_EFFORT. The OpenAI names map onto Anthropic's: "none"
// turns thinking off for the request and "minimal" becomes "low".
func requestEffort(reqEffort, fallback string) (effort string, thinkingOff bool) {
	switch e := strings.ToLower(strings.TrimSpace(reqEffort)); e {
	case "":
		return fallback, false
	case "none":
		return "", true
	case "minimal":
		return "low", false
	default:
		return e, false
	}
}

func toInputSchema(params any) (sdk.ToolInputSchemaParam, error) {
	var schema sdk.ToolInputSchemaParam
	raw, err := json.Marshal(params)
	if err != nil {
		return schema, err
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return schema, err
	}
	schema.Properties = m["properties"]
	if req, ok := m["required"].([]any); ok {
		for _, r := range req {
			if s, ok := r.(string); ok {
				schema.Required = append(schema.Required, s)
			}
		}
	}
	extra := map[string]any{}
	for k, v := range m {
		if k != "properties" && k != "required" && k != "type" {
			extra[k] = v
		}
	}
	if len(extra) > 0 {
		schema.ExtraFields = extra
	}
	return schema, nil
}

// ConvertMessages maps Chat-Completions-shaped history onto Messages API
// params: system messages become the top-level system prompt (the first one)
// or user text (later ones); tool results are folded into the following user
// turn; consecutive same-role turns are merged; and any tool_use without a
// matching tool_result gets a placeholder result so the request stays valid.
func ConvertMessages(in []llm.Message) (string, []sdk.MessageParam) {
	var system string
	var out []sdk.MessageParam
	appendBlocks := func(role sdk.MessageParamRole, blocks ...sdk.ContentBlockParamUnion) {
		if len(blocks) == 0 {
			return
		}
		if n := len(out); n > 0 && out[n-1].Role == role {
			if role == sdk.MessageParamRoleUser {
				out[n-1].Content = mergeUserBlocks(out[n-1].Content, blocks)
			} else {
				out[n-1].Content = append(out[n-1].Content, blocks...)
			}
			return
		}
		out = append(out, sdk.MessageParam{Role: role, Content: blocks})
	}

	for i, m := range in {
		switch m.Role {
		case "system":
			if i == 0 && system == "" {
				system = m.Content
				continue
			}
			if strings.TrimSpace(m.Content) != "" {
				appendBlocks(sdk.MessageParamRoleUser, sdk.NewTextBlock("[system] "+m.Content))
			}
		case "user":
			if strings.TrimSpace(m.Content) != "" {
				appendBlocks(sdk.MessageParamRoleUser, sdk.NewTextBlock(m.Content))
			}
		case "tool":
			content := m.Content
			if content == "" {
				content = "(no output)"
			}
			block := sdk.NewToolResultBlock(m.ToolCallID, content, false)
			for _, img := range m.Images {
				block.OfToolResult.Content = append(block.OfToolResult.Content, sdk.ToolResultBlockParamContentUnion{
					OfImage: sdk.NewImageBlockBase64(img.MediaType, img.Base64()).OfImage,
				})
			}
			appendBlocks(sdk.MessageParamRoleUser, block)
		case "assistant":
			appendBlocks(sdk.MessageParamRoleAssistant, assistantBlocks(m)...)
		}
	}
	// Anthropic requires the conversation to start with a user turn.
	if len(out) > 0 && out[0].Role != sdk.MessageParamRoleUser {
		out = append([]sdk.MessageParam{{Role: sdk.MessageParamRoleUser, Content: []sdk.ContentBlockParamUnion{sdk.NewTextBlock("(conversation resumed)")}}}, out...)
	}
	return system, fillMissingToolResults(out)
}

// mergeUserBlocks appends blocks to a user turn keeping tool_result blocks
// ahead of text, as the Messages API requires.
func mergeUserBlocks(existing, add []sdk.ContentBlockParamUnion) []sdk.ContentBlockParamUnion {
	all := append(append([]sdk.ContentBlockParamUnion{}, existing...), add...)
	var results, rest []sdk.ContentBlockParamUnion
	for _, b := range all {
		if b.OfToolResult != nil {
			results = append(results, b)
		} else {
			rest = append(rest, b)
		}
	}
	return append(results, rest...)
}

func assistantBlocks(m llm.Message) []sdk.ContentBlockParamUnion {
	if native, ok := m.Native.([]sdk.ContentBlockParamUnion); ok && len(native) > 0 {
		return native
	}
	if native, ok := m.Native.(compactedBlocks); ok && len(native) > 0 {
		return native
	}
	var blocks []sdk.ContentBlockParamUnion
	if strings.TrimSpace(m.Content) != "" {
		blocks = append(blocks, sdk.NewTextBlock(m.Content))
	}
	for _, tc := range m.ToolCalls {
		var input any = map[string]any{}
		if args := strings.TrimSpace(tc.Function.Arguments); args != "" && json.Valid([]byte(args)) {
			input = json.RawMessage(args)
		}
		blocks = append(blocks, sdk.NewToolUseBlock(tc.ID, input, tc.Function.Name))
	}
	if len(blocks) == 0 {
		blocks = append(blocks, sdk.NewTextBlock("(no content)"))
	}
	return blocks
}

func fillMissingToolResults(msgs []sdk.MessageParam) []sdk.MessageParam {
	for i := 0; i < len(msgs); i++ {
		if msgs[i].Role != sdk.MessageParamRoleAssistant {
			continue
		}
		var ids []string
		for _, b := range msgs[i].Content {
			if b.OfToolUse != nil {
				ids = append(ids, b.OfToolUse.ID)
			}
		}
		if len(ids) == 0 {
			continue
		}
		if i+1 >= len(msgs) || msgs[i+1].Role != sdk.MessageParamRoleUser {
			if i+1 >= len(msgs) {
				// Trailing tool_use: the loop never sends this, leave as-is.
				continue
			}
			msgs = append(msgs[:i+1], append([]sdk.MessageParam{{Role: sdk.MessageParamRoleUser}}, msgs[i+1:]...)...)
		}
		have := map[string]bool{}
		for _, b := range msgs[i+1].Content {
			if b.OfToolResult != nil {
				have[b.OfToolResult.ToolUseID] = true
			}
		}
		var missing []sdk.ContentBlockParamUnion
		for _, id := range ids {
			if !have[id] {
				missing = append(missing, sdk.NewToolResultBlock(id, "(tool result unavailable)", false))
			}
		}
		if len(missing) > 0 {
			msgs[i+1].Content = mergeUserBlocks(msgs[i+1].Content, missing)
		}
	}
	return msgs
}

func markLastBlockCached(m *sdk.MessageParam, cache sdk.CacheControlEphemeralParam) {
	if len(m.Content) == 0 {
		return
	}
	// Copy so the caller's cached history blocks are not mutated.
	blocks := append([]sdk.ContentBlockParamUnion{}, m.Content...)
	last := blocks[len(blocks)-1]
	switch {
	case last.OfText != nil:
		b := *last.OfText
		b.CacheControl = cache
		last.OfText = &b
	case last.OfToolResult != nil:
		b := *last.OfToolResult
		b.CacheControl = cache
		last.OfToolResult = &b
	case last.OfToolUse != nil:
		b := *last.OfToolUse
		b.CacheControl = cache
		last.OfToolUse = &b
	default:
		return
	}
	blocks[len(blocks)-1] = last
	m.Content = blocks
}

func toChatResponse(msg sdk.Message) (llm.ChatResponse, error) {
	if msg.StopReason == sdk.StopReasonRefusal {
		return llm.ChatResponse{}, fmt.Errorf("anthropic: model refused the request (stop_reason=refusal)")
	}
	if msg.StopReason == sdk.StopReasonModelContextWindowExceeded {
		return llm.ChatResponse{}, fmt.Errorf("%w: stop_reason=model_context_window_exceeded", llm.ErrContextOverflow)
	}
	out := llm.Message{Role: "assistant"}
	var text, thinking strings.Builder
	native := make([]sdk.ContentBlockParamUnion, 0, len(msg.Content))
	for _, block := range msg.Content {
		native = append(native, block.ToParam())
		switch b := block.AsAny().(type) {
		case sdk.TextBlock:
			text.WriteString(b.Text)
		case sdk.ThinkingBlock:
			thinking.WriteString(b.Thinking)
		case sdk.ToolUseBlock:
			args := string(b.Input)
			if strings.TrimSpace(args) == "" {
				args = "{}"
			}
			out.ToolCalls = append(out.ToolCalls, llm.ToolCall{
				ID:       b.ID,
				Type:     "function",
				Function: llm.FunctionCall{Name: b.Name, Arguments: args},
			})
		}
	}
	out.Content = text.String()
	out.ReasoningContent = thinking.String()
	out.Native = native

	finish := "stop"
	switch msg.StopReason {
	case sdk.StopReasonToolUse:
		finish = "tool_calls"
	case sdk.StopReasonMaxTokens:
		finish = "length"
		log.Printf("adjutant-native: anthropic response hit max_tokens")
	}
	u := msg.Usage
	prompt := int(u.InputTokens + u.CacheReadInputTokens + u.CacheCreationInputTokens)
	completion := int(u.OutputTokens)
	usage := llm.Usage{
		PromptTokens:     prompt,
		CompletionTokens: completion,
		TotalTokens:      prompt + completion,
		Reported:         msg.JSON.Usage.Valid(),
	}
	if u.JSON.CacheReadInputTokens.Valid() || u.CacheReadInputTokens > 0 {
		cached := int(u.CacheReadInputTokens)
		usage.CachedTokens = &cached
	}
	if d := u.OutputTokensDetails; d.JSON.ThinkingTokens.Valid() {
		thinking := int(d.ThinkingTokens)
		usage.ReasoningTokens = &thinking
	}
	return llm.ChatResponse{ID: msg.ID, Message: out, FinishReason: finish, Usage: usage}, nil
}

// classifyError maps SDK errors onto the loop's sentinel errors: prompt too
// long → llm.ErrContextOverflow (reactive compaction); exhausted 429/529/503
// → llm.ErrRateLimited; refused credentials → llm.ErrUnauthorized; no credit →
// llm.ErrNoCredit; another 4xx → llm.ErrRequestRejected, and for an unknown
// model also llm.ErrModelNotFound.
func classifyError(err error) error {
	var apiErr *sdk.Error
	if !errors.As(err, &apiErr) {
		return fmt.Errorf("anthropic messages: %w", err)
	}
	raw := apiErr.RawJSON()
	var env struct {
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	_ = json.Unmarshal([]byte(raw), &env)
	msg := env.Error.Message
	if msg == "" {
		msg = strings.TrimSpace(raw)
	}
	lower := strings.ToLower(msg)
	switch {
	case apiErr.StatusCode == http.StatusRequestEntityTooLarge:
		return fmt.Errorf("%w: %s", llm.ErrContextOverflow, msg)
	case apiErr.StatusCode == http.StatusBadRequest && (strings.Contains(lower, "prompt is too long") ||
		strings.Contains(lower, "context window") || strings.Contains(lower, "context length") ||
		// Older models: "input length and `max_tokens` exceed context limit: N + M > W".
		strings.Contains(lower, "context limit")):
		return fmt.Errorf("%w: %s", llm.ErrContextOverflow, msg)
	case apiErr.StatusCode == http.StatusTooManyRequests || apiErr.StatusCode == http.StatusServiceUnavailable ||
		apiErr.StatusCode == 529 || env.Error.Type == "rate_limit_error" || env.Error.Type == "overloaded_error":
		var after time.Duration
		if apiErr.Response != nil {
			after = llm.ParseRetryAfter(apiErr.Response.Header.Get("Retry-After"), time.Now())
		}
		return llm.WithRetryAfter(fmt.Errorf("%w: anthropic HTTP %d (%s): %s", llm.ErrRateLimited, apiErr.StatusCode, env.Error.Type, msg), after)
	case apiErr.StatusCode == http.StatusUnauthorized || env.Error.Type == "authentication_error" || env.Error.Type == "permission_error":
		return fmt.Errorf("%w: anthropic HTTP %d (%s): %s", llm.ErrUnauthorized, apiErr.StatusCode, env.Error.Type, msg)
	case apiErr.StatusCode == http.StatusPaymentRequired || env.Error.Type == "billing_error" || strings.Contains(lower, "credit balance is too low"):
		return fmt.Errorf("%w: anthropic HTTP %d (%s): %s", llm.ErrNoCredit, apiErr.StatusCode, env.Error.Type, msg)
	}
	err = fmt.Errorf("anthropic messages HTTP %d (%s): %s", apiErr.StatusCode, env.Error.Type, msg)
	if apiErr.StatusCode >= 400 && apiErr.StatusCode < 500 {
		err = fmt.Errorf("%w: %w", llm.ErrRequestRejected, err)
	}
	if env.Error.Type == "not_found_error" && strings.Contains(lower, "model") {
		err = fmt.Errorf("%w: %w", llm.ErrModelNotFound, err)
	}
	return llm.WithHTTPStatus(err, apiErr.StatusCode)
}

// sameOrigin follows a redirect only within the origin that the key was sent to.
func sameOrigin(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 || req.URL.Host != via[0].URL.Host || req.URL.Scheme != via[0].URL.Scheme {
		return http.ErrUseLastResponse
	}
	return nil
}
