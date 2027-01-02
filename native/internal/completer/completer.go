// SPDX-License-Identifier: Apache-2.0

// Package completer builds the inference client that a configuration asks for.
package completer

import (
	"github.com/Work-Fort/Adjutant/native/internal/anthropic"
	"github.com/Work-Fort/Adjutant/native/internal/config"
	"github.com/Work-Fort/Adjutant/native/internal/llm"
	"github.com/Work-Fort/Adjutant/native/internal/loop"
)

// New builds the inference client for cfg.Harness: the Chat
// Completions client (openai-loop), the Responses API client (responses-loop)
// or the Anthropic Messages API client (anthropic-loop).
// newResponses creates the second one; nil means llm.NewResponsesClient.
func New(cfg config.Config, newResponses func(llm.ResponsesOptions) (*llm.ResponsesClient, error)) (loop.Completer, error) {
	if newResponses == nil {
		newResponses = llm.NewResponsesClient
	}
	if cfg.Harness == config.HarnessAnthropicLoop {
		return anthropic.NewClient(anthropic.Options{
			BaseURL:          cfg.OpenAIBaseURL,
			APIKey:           cfg.OpenAIAPIKey,
			AuthScheme:       cfg.AnthropicAuthScheme,
			KeyFile:          cfg.OpenAIAPIKeyFile,
			TLS:              cfg.OpenAITLS,
			MaxTokens:        cfg.AnthropicMaxTokens,
			Thinking:         cfg.AnthropicThinking,
			Effort:           cfg.AnthropicEffort,
			PromptCache:      cfg.AnthropicPromptCache,
			ServerCompaction: cfg.AnthropicServerCompaction,
			MaxRetries:       cfg.LLMMaxRetries,
			Temperature:      cfg.Temperature,
			TopP:             cfg.TopP,
			ExtraBody:        cfg.ExtraBody,
		})
	}
	retry := llm.DefaultRetryPolicy()
	retry.MaxRetries = cfg.LLMMaxRetries
	if cfg.LLMRetryMaxDelay > 0 {
		retry.MaxDelay = cfg.LLMRetryMaxDelay
	}
	if cfg.Harness == config.HarnessResponsesLoop {
		return newResponses(llm.ResponsesOptions{
			BaseURL:     cfg.OpenAIBaseURL,
			Provider:    cfg.Provider,
			APIKey:      cfg.OpenAIAPIKey,
			KeyFile:     cfg.OpenAIAPIKeyFile,
			TLS:         cfg.OpenAITLS,
			Retry:       retry,
			PlanUsage:   cfg.PlanUsage,
			Temperature: cfg.Temperature,
			TopP:        cfg.TopP,
			ExtraBody:   cfg.ExtraBody,
		})
	}
	c, err := llm.NewClient(cfg.OpenAIBaseURL, cfg.OpenAIAPIKey, cfg.OpenAITLS)
	if err != nil {
		return nil, err
	}
	c.SetKeyFile(cfg.OpenAIAPIKeyFile)
	c.SetProvider(cfg.Provider)
	c.SetEchoReasoningContent(cfg.EchoReasoningContent)
	c.SetExtraBody(cfg.ExtraBody)
	c.SetSampling(cfg.Temperature, cfg.TopP)
	c.SetRetryPolicy(retry)
	return c, nil
}
