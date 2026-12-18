// SPDX-License-Identifier: Apache-2.0

package catalog

import (
	"encoding/json"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// DefaultSettings are provider-reported model defaults in Hive's settings
// schema. Only values the provider returned are set.
type DefaultSettings struct {
	MaxOutputTokens int                        `json:"max_output_tokens,omitempty"`
	Temperature     *float64                   `json:"temperature,omitempty"`
	TopP            *float64                   `json:"top_p,omitempty"`
	ExtraBody       map[string]json.RawMessage `json:"extra_body,omitempty"`
}

// orNil returns nil when nothing is set, so the push omits default_settings.
func (s DefaultSettings) orNil() *DefaultSettings {
	if s.MaxOutputTokens == 0 && s.Temperature == nil && s.TopP == nil && len(s.ExtraBody) == 0 {
		return nil
	}
	return &s
}

// modelDefaults holds the non-standard default and capability fields that
// OpenAI-compatible servers add to GET /models entries. Values stay raw so an
// odd one drops only that field.
//
//   - max_output_tokens, features: Novita
//     https://novita.ai/docs/api-reference/model-apis-llm-list-models
//   - top_provider.max_completion_tokens, default_parameters,
//     supported_parameters: OpenRouter https://openrouter.ai/docs/guides/overview/models
type modelDefaults struct {
	MaxOutputTokens     json.RawMessage `json:"max_output_tokens"`
	TopProvider         json.RawMessage `json:"top_provider"`
	DefaultParameters   json.RawMessage `json:"default_parameters"`
	RawFeatures         json.RawMessage `json:"features"`
	SupportedParameters json.RawMessage `json:"supported_parameters"`
}

// extraBodyDefaults is the allowlist of default_parameters copied to
// extra_body, with a validator per key. Anything else is ignored, so a
// provider can never inject model, messages, tools or other request fields.
var extraBodyDefaults = map[string]func(raw string) bool{
	"top_k": func(raw string) bool {
		n, err := strconv.ParseInt(raw, 10, 32)
		return err == nil && n >= 0
	},
	"min_p":              inRange(0, 1),
	"top_a":              inRange(0, 1),
	"repetition_penalty": inRange(0, 2),
	"frequency_penalty":  inRange(-2, 2),
	"presence_penalty":   inRange(-2, 2),
}

func inRange(lo, hi float64) func(string) bool {
	return func(raw string) bool { return parseNumber(raw, lo, hi) != nil }
}

// parseNumber returns the JSON number in raw when it lies in [lo, hi], else nil
// (including for null, strings and objects).
func parseNumber(raw string, lo, hi float64) *float64 {
	f, err := strconv.ParseFloat(raw, 64)
	if err != nil || !(f >= lo && f <= hi) {
		return nil
	}
	return &f
}

// rawObject decodes a JSON object, or returns nil when raw is anything else.
func rawObject(raw json.RawMessage) map[string]json.RawMessage {
	var m map[string]json.RawMessage
	if json.Unmarshal(raw, &m) != nil {
		return nil
	}
	return m
}

func (d modelDefaults) settings() *DefaultSettings {
	var s DefaultSettings
	s.MaxOutputTokens = parseTokens(string(d.MaxOutputTokens))
	if s.MaxOutputTokens == 0 {
		s.MaxOutputTokens = parseTokens(string(rawObject(d.TopProvider)["max_completion_tokens"]))
	}
	params := rawObject(d.DefaultParameters)
	s.Temperature = parseNumber(string(params["temperature"]), 0, 2)
	if p := parseNumber(string(params["top_p"]), 0, 1); p != nil && *p > 0 {
		s.TopP = p
	}
	for key, valid := range extraBodyDefaults {
		raw, ok := params[key]
		if !ok || !valid(string(raw)) {
			continue
		}
		if s.ExtraBody == nil {
			s.ExtraBody = map[string]json.RawMessage{}
		}
		s.ExtraBody[key] = raw
	}
	return s.orNil()
}

const maxFeatures = 64

var featurePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_.]{0,63}$`)

// features returns the sorted union of features and supported_parameters,
// normalized; entries that are not plausible names are skipped.
func (d modelDefaults) features() []string {
	var out []string
	for _, list := range []json.RawMessage{d.RawFeatures, d.SupportedParameters} {
		var items []json.RawMessage
		if json.Unmarshal(list, &items) != nil {
			continue
		}
		for _, item := range items {
			var name string
			if json.Unmarshal(item, &name) != nil {
				continue
			}
			if name = normalizeFeature(name); featurePattern.MatchString(name) {
				out = append(out, name)
			}
		}
	}
	slices.Sort(out)
	out = slices.Compact(out)
	return out[:min(len(out), maxFeatures)]
}

// normalizeFeature lowercases name, uses "_" as the only separator (Novita
// says structured-outputs, OpenRouter structured_outputs) and maps the names
// for function calling to "tools".
func normalizeFeature(name string) string {
	name = strings.NewReplacer("-", "_", " ", "_").Replace(strings.ToLower(strings.TrimSpace(name)))
	switch name {
	case "function_calling", "function_call", "functions", "tool_calling":
		return "tools"
	}
	return name
}
