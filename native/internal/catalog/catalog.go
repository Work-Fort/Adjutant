// SPDX-License-Identifier: Apache-2.0

// Package catalog discovers the models an inference account offers and bounds
// the list (capped count, validated IDs) that hive.PushModels then sends to
// Hive's model catalog.
package catalog

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// DefaultMaxModels caps the number of models pushed per account.
const DefaultMaxModels = 200

// HardMaxModels is the absolute cap regardless of --max.
const HardMaxModels = 1000

const maxListBytes = 8 << 20

// Model is one discovered model.
type Model struct {
	ID          string `json:"id"`
	DisplayName string `json:"display_name,omitempty"`
	// ContextWindow is the provider-reported default window in tokens; 0 when
	// the provider reports none (or an unusable value). It is never guessed.
	ContextWindow int `json:"context_window,omitempty"`
	// A reported ceiling or compaction hint never changes the default.
	MaxContextWindow              int   `json:"max_context_window,omitempty"`
	AutoCompactTokenLimit         int   `json:"auto_compact_token_limit,omitempty"`
	EffectiveContextWindowPercent int32 `json:"effective_context_window_percent,omitempty"`
	// DefaultSettings are the provider-recommended settings; nil when the
	// provider reports none. The context window is never repeated here.
	DefaultSettings *DefaultSettings `json:"default_settings,omitempty"`
	// Features are normalized capability names (informational in Hive).
	Features []string `json:"features,omitempty"`
}

// Lister lists the models of an account at a provider with its own API client.
// whole is false when the list was cut before its end.
type Lister interface {
	ListModels(ctx context.Context) (models []Model, whole bool, err error)
}

// maxTokens is a sanity bound on context and output limits: larger reported values are treated as
// malformed and omitted. It is not a cost cap.
const maxTokens = 100_000_000

// ParseTokens returns the token count in a raw JSON value, or 0 when it
// is not a plausible one: only positive JSON integers up to maxTokens
// count, so null, strings, fractions and out-of-range numbers are ignored.
func ParseTokens(raw string) int {
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || n <= 0 || n > maxTokens {
		return 0
	}
	return int(n)
}

// contextLimits holds the non-standard context-limit fields that
// OpenAI-compatible servers add to GET /models entries. OpenAI itself and
// Ollama report none. Values stay raw so an odd one cannot fail the list.
//
//   - context_length: OpenRouter https://openrouter.ai/docs/guides/overview/models
//     and Moonshot https://platform.kimi.ai/docs/api/list-models
//   - context_window: Groq https://console.groq.com/docs/api-reference#models-list
//   - max_model_len: vLLM ModelCard https://github.com/vllm-project/vllm/blob/v0.11.0/vllm/entrypoints/openai/protocol.py
//   - context_size: Novita https://novita.ai/docs/api-reference/model-apis-llm-list-models
//   - max_context_length: Mistral https://docs.mistral.ai/api (ModelCard schemas)
//
// llama.cpp's meta.n_ctx_train is deliberately not used: it is the model's
// training context, not the window the server was started with.
type contextLimits struct {
	ContextLength    json.RawMessage `json:"context_length"`
	ContextWindow    json.RawMessage `json:"context_window"`
	MaxModelLen      json.RawMessage `json:"max_model_len"`
	ContextSize      json.RawMessage `json:"context_size"`
	MaxContextLength json.RawMessage `json:"max_context_length"`
}

// tokens returns the first usable limit, or 0.
func (c contextLimits) tokens() int {
	for _, raw := range []json.RawMessage{c.ContextLength, c.ContextWindow, c.MaxModelLen, c.ContextSize, c.MaxContextLength} {
		if w := ParseTokens(string(raw)); w > 0 {
			return w
		}
	}
	return 0
}

var modelIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/@+-]{0,199}$`)

// ValidModelID reports whether id is an acceptable catalog model ID.
func ValidModelID(id string) bool {
	return modelIDPattern.MatchString(id) && !strings.Contains(id, "..")
}

// Normalize trims, validates, de-duplicates and sorts models and caps the
// list at max (DefaultMaxModels when <= 0, never above HardMaxModels). It
// returns the kept models and how many were dropped.
func Normalize(in []Model, max int) ([]Model, int) {
	out, dropped, cut := NormalizeCut(in, max)
	return out, dropped + cut
}

// NormalizeCut is Normalize, but counts separately how many valid models the
// cap cut off (cut) and how many invalid or duplicate ones were dropped. A
// list with cut > 0 is not the whole list of the account.
func NormalizeCut(in []Model, max int) (out []Model, dropped, cut int) {
	if max <= 0 {
		max = DefaultMaxModels
	}
	if max > HardMaxModels {
		max = HardMaxModels
	}
	seen := map[string]bool{}
	out = make([]Model, 0, len(in))
	for _, m := range in {
		m.ID = strings.TrimSpace(m.ID)
		m.DisplayName = strings.TrimSpace(m.DisplayName)
		if len(m.DisplayName) > 200 {
			m.DisplayName = m.DisplayName[:200]
		}
		if !ValidModelID(m.ID) || seen[m.ID] {
			dropped++
			continue
		}
		seen[m.ID] = true
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	if len(out) > max {
		cut = len(out) - max
		out = out[:max]
	}
	return out, dropped, cut
}

// ListOpenAI lists models from an OpenAI-compatible GET {baseURL}/models.
// No Authorization header is sent when apiKey is empty (keyless endpoints).
// Gemini's "models/" ID prefix is stripped. A {"models":[...]} list (Ollama,
// or a ChatGPT plan's slug/display_name/visibility entries) is read as well. ContextWindow is set when the
// server reports a limit in one of the contextLimits fields, DefaultSettings
// and Features when it reports any of the modelDefaults fields.
func ListOpenAI(ctx context.Context, httpClient *http.Client, baseURL, apiKey string) ([]Model, error) {
	models, _, err := ListOpenAIWhole(ctx, httpClient, baseURL, apiKey)
	return models, err
}

// OpenAIModelsRequest builds the request shared by discovery and the keeper's access check.
func OpenAIModelsRequest(ctx context.Context, baseURL, apiKey string) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(baseURL, "/")+"/models", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	return req, nil
}

// ListOpenAIWhole is ListOpenAI. It also reports whether the list is whole:
// false if the server points to a further page (has_more, next_page_token,
// nextPageToken or next) that is not followed.
func ListOpenAIWhole(ctx context.Context, httpClient *http.Client, baseURL, apiKey string) ([]Model, bool, error) {
	req, err := OpenAIModelsRequest(ctx, baseURL, apiKey)
	if err != nil {
		return nil, false, err
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, false, fmt.Errorf("list models: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxListBytes))
	if err != nil {
		return nil, false, fmt.Errorf("read models response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		text := strings.TrimSpace(string(body))
		if apiKey != "" { // a provider can repeat it
			text = strings.ReplaceAll(text, apiKey, "[secret]")
		}
		return nil, false, fmt.Errorf("list models: HTTP %d: %s", resp.StatusCode, truncate(text, 300))
	}
	var parsed struct {
		Data []struct {
			ID          string `json:"id"`
			DisplayName string `json:"display_name"`
			Name        string `json:"name"`
			contextLimits
			modelDefaults
		} `json:"data"`
		HasMore       bool            `json:"has_more"`
		NextPageToken json.RawMessage `json:"next_page_token"`
		NextPageCamel json.RawMessage `json:"nextPageToken"`
		Next          json.RawMessage `json:"next"`
		Models        []struct {
			Slug                          string          `json:"slug"`
			Name                          string          `json:"name"`
			Model                         string          `json:"model"`
			DisplayName                   string          `json:"displayName"`
			DisplayNameSnake              string          `json:"display_name"`
			Visibility                    string          `json:"visibility"`
			MaxContextWindow              json.RawMessage `json:"max_context_window"`
			AutoCompactTokenLimit         json.RawMessage `json:"auto_compact_token_limit"`
			EffectiveContextWindowPercent json.RawMessage `json:"effective_context_window_percent"`
			contextLimits
			modelDefaults
		} `json:"models"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, false, fmt.Errorf("decode models response: %w", err)
	}
	var out []Model
	for _, d := range parsed.Data {
		name := d.DisplayName
		if name == "" && d.Name != d.ID {
			name = d.Name
		}
		out = append(out, capGrok5Window(Model{
			ID:              strings.TrimPrefix(d.ID, "models/"),
			DisplayName:     name,
			ContextWindow:   d.tokens(),
			DefaultSettings: d.settings(),
			Features:        d.features(),
		}))
	}
	// Ollama-style {"models":[{"name"|"model":...}]}, and the ChatGPT plan's
	// {"models":[{"slug","display_name","visibility"}]}: a model with a
	// visibility other than "list" (such as "hide") is not offered.
	for _, m := range parsed.Models {
		if v := strings.TrimSpace(m.Visibility); v != "" && v != "list" {
			continue
		}
		percent := ParseTokens(string(m.EffectiveContextWindowPercent))
		if percent > 100 {
			percent = 0
		}
		id := firstSet(m.Slug, m.Model, m.Name)
		out = append(out, capGrok5Window(Model{
			ID:                            strings.TrimPrefix(id, "models/"),
			DisplayName:                   firstSet(m.DisplayName, m.DisplayNameSnake),
			ContextWindow:                 m.tokens(),
			MaxContextWindow:              ParseTokens(string(m.MaxContextWindow)),
			AutoCompactTokenLimit:         ParseTokens(string(m.AutoCompactTokenLimit)),
			EffectiveContextWindowPercent: int32(percent),
			DefaultSettings:               m.settings(),
			Features:                      m.features(),
		}))
	}
	whole := !parsed.HasMore
	for _, raw := range []json.RawMessage{parsed.NextPageToken, parsed.NextPageCamel, parsed.Next} {
		if t := strings.TrimSpace(string(raw)); t != "" && t != "null" && t != `""` && t != "false" {
			whole = false
		}
	}
	return out, whole, nil
}

func firstSet(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
