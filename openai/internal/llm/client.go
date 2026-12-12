// SPDX-License-Identifier: GPL-3.0-or-later

package llm

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/Work-Fort/Adjutant/openai/internal/config"
)

// ErrContextOverflow indicates the inference endpoint rejected the prompt for exceeding context length.
var ErrContextOverflow = errors.New("context window exceeded")

// Message represents an OpenAI Chat Completions message.
type Message struct {
	Role             string     `json:"role"`
	Content          string     `json:"content,omitempty"`
	ReasoningContent string     `json:"reasoning_content,omitempty"`
	ToolCalls        []ToolCall `json:"tool_calls,omitempty"`
	ToolCallID       string     `json:"tool_call_id,omitempty"`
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

// ChatRequest is the request body sent to POST /chat/completions.
type ChatRequest struct {
	Model                 string         `json:"model"`
	Messages              []Message      `json:"messages"`
	Tools                 []Tool         `json:"tools,omitempty"`
	ToolChoice            any            `json:"tool_choice,omitempty"`
	Stream                bool           `json:"stream"`
	StreamOptions         *StreamOptions `json:"stream_options,omitempty"`
	ReasoningBudgetTokens int            `json:"reasoning_budget_tokens,omitempty"`
}

// Usage captures token counts reported by the inference endpoint.
type Usage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
}

// ChatResponse holds the reassembled assistant message, finish reason, and usage.
type ChatResponse struct {
	Message      Message
	FinishReason string
	Usage        Usage
}

// Client talks to an OpenAI-compatible /chat/completions endpoint.
type Client struct {
	baseURL    string
	apiKey     string
	httpClient *http.Client
}

// NewClient constructs a Client for baseURL (e.g., https://host/v1).
func NewClient(baseURL, apiKey string, tlsCfg config.TLSConfig) (*Client, error) {
	transport := &http.Transport{}
	if tlsCfg.Enabled() {
		tc, err := config.BuildTLSConfig(tlsCfg)
		if err != nil {
			return nil, err
		}
		transport.TLSClientConfig = tc
	}
	return &Client{
		baseURL: strings.TrimRight(baseURL, "/"),
		apiKey:  apiKey,
		httpClient: &http.Client{
			Transport: transport,
			Timeout:   10 * time.Minute,
		},
	}, nil
}

// Complete executes a streaming Chat Completions request (falling back to JSON
// if the server responds with application/json).
func (c *Client) Complete(ctx context.Context, req ChatRequest) (ChatResponse, error) {
	req.Stream = true
	req.StreamOptions = &StreamOptions{IncludeUsage: true}

	payload, err := json.Marshal(req)
	if err != nil {
		return ChatResponse{}, fmt.Errorf("marshal chat request: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/chat/completions", bytes.NewReader(payload))
	if err != nil {
		return ChatResponse{}, fmt.Errorf("build chat request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream, application/json")
	if c.apiKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+c.apiKey)
	}

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return ChatResponse{}, fmt.Errorf("post chat completions: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return ChatResponse{}, classifyHTTPError(resp.StatusCode, string(body))
	}

	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	if strings.Contains(ct, "application/json") && !strings.Contains(ct, "text/event-stream") {
		return parseJSONResponse(resp.Body)
	}
	return parseSSEResponse(resp.Body)
}

func parseJSONResponse(r io.Reader) (ChatResponse, error) {
	body, err := io.ReadAll(io.LimitReader(r, 16<<20))
	if err != nil {
		return ChatResponse{}, fmt.Errorf("read json response: %w", err)
	}

	var parsed struct {
		Error   *apiError `json:"error"`
		Usage   Usage     `json:"usage"`
		Choices []struct {
			Message      Message `json:"message"`
			FinishReason string  `json:"finish_reason"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return ChatResponse{}, fmt.Errorf("decode json response: %w", err)
	}
	if parsed.Error != nil {
		return ChatResponse{}, classifyErrorMessage(0, parsed.Error.Code, parsed.Error.Message)
	}
	if len(parsed.Choices) == 0 {
		return ChatResponse{}, errors.New("empty choices in chat completion response")
	}
	msg := parsed.Choices[0].Message
	if msg.Role == "" {
		msg.Role = "assistant"
	}
	return ChatResponse{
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
	toolCalls := make(map[int]*ToolCall)
	var finishReason string
	var usage Usage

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

		var chunk sseChunk
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			return ChatResponse{}, fmt.Errorf("decode sse chunk: %w", err)
		}
		if chunk.Error != nil {
			return ChatResponse{}, classifyErrorMessage(0, chunk.Error.Code, chunk.Error.Message)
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
		for _, dtc := range choice.Delta.ToolCalls {
			tc, ok := toolCalls[dtc.Index]
			if !ok {
				tc = &ToolCall{Index: dtc.Index, Type: "function"}
				toolCalls[dtc.Index] = tc
			}
			if dtc.ID != "" {
				tc.ID = dtc.ID
			}
			if dtc.Type != "" {
				tc.Type = dtc.Type
			}
			if dtc.Function.Name != "" {
				tc.Function.Name += dtc.Function.Name
			}
			if dtc.Function.Arguments != "" {
				tc.Function.Arguments += dtc.Function.Arguments
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return ChatResponse{}, fmt.Errorf("read sse stream: %w", err)
	}

	indices := make([]int, 0, len(toolCalls))
	for idx := range toolCalls {
		indices = append(indices, idx)
	}
	sort.Ints(indices)

	orderedCalls := make([]ToolCall, 0, len(indices))
	for _, idx := range indices {
		orderedCalls = append(orderedCalls, *toolCalls[idx])
	}

	return ChatResponse{
		Message: Message{
			Role:             "assistant",
			Content:          contentBuf.String(),
			ReasoningContent: reasoningBuf.String(),
			ToolCalls:        orderedCalls,
		},
		FinishReason: finishReason,
		Usage:        usage,
	}, nil
}

type apiError struct {
	Code    any    `json:"code"`
	Message string `json:"message"`
}

type sseChunk struct {
	Error   *apiError `json:"error"`
	Usage   *Usage    `json:"usage"`
	Choices []struct {
		FinishReason string `json:"finish_reason"`
		Delta        struct {
			Role             string     `json:"role"`
			Content          string     `json:"content"`
			ReasoningContent string     `json:"reasoning_content"`
			ToolCalls        []ToolCall `json:"tool_calls"`
		} `json:"delta"`
	} `json:"choices"`
}

func classifyHTTPError(status int, body string) error {
	var parsed struct {
		Error *apiError `json:"error"`
	}
	if err := json.Unmarshal([]byte(body), &parsed); err == nil && parsed.Error != nil {
		return classifyErrorMessage(status, parsed.Error.Code, parsed.Error.Message)
	}
	return classifyErrorMessage(status, "", body)
}

func classifyErrorMessage(status int, code any, msg string) error {
	codeStr := fmt.Sprint(code)
	lower := strings.ToLower(codeStr + " " + msg)
	if status == http.StatusRequestEntityTooLarge ||
		strings.Contains(lower, "context_length_exceeded") ||
		strings.Contains(lower, "maximum context length") ||
		strings.Contains(lower, "exceed_context_size") ||
		strings.Contains(lower, "context window") ||
		strings.Contains(lower, "too many tokens") ||
		strings.Contains(lower, "prompt is too long") {
		return fmt.Errorf("%w: HTTP %d: %s", ErrContextOverflow, status, strings.TrimSpace(msg))
	}
	if status > 0 {
		return fmt.Errorf("chat completion HTTP %d: %s", status, strings.TrimSpace(msg))
	}
	return fmt.Errorf("chat completion error (%s): %s", codeStr, strings.TrimSpace(msg))
}
