// SPDX-License-Identifier: Apache-2.0

package llm

import (
	"encoding/json"
	"strings"

	"github.com/Work-Fort/Adjutant/openai/internal/config"
)

// GoogleOpenAIBaseURL is Gemini's OpenAI-compatible Chat Completions endpoint.
const GoogleOpenAIBaseURL = config.GoogleOpenAIBaseURL

// adaptGoogleRequest applies Gemini OpenAI-compatibility shaping:
//   - the non-standard reasoning_budget_tokens field is never sent; a positive
//     budget is mapped to the standard reasoning_effort (low/medium/high),
//     which Gemini 2.5 maps to a thinking budget and Gemini 3 to a thinking level;
//   - tool parameter schemas are sanitized to the JSON-Schema subset Gemini accepts.
func adaptGoogleRequest(req ChatRequest) ChatRequest {
	if req.ReasoningEffort == "" {
		req.ReasoningEffort = ReasoningEffortForBudget(req.ReasoningBudgetTokens)
	}
	req.ReasoningBudgetTokens = 0
	if len(req.Tools) > 0 {
		tools := make([]Tool, len(req.Tools))
		for i, t := range req.Tools {
			t.Function.Parameters = SanitizeGoogleSchema(t.Function.Parameters)
			tools[i] = t
		}
		req.Tools = tools
	}
	return req
}

// ReasoningEffortForBudget maps ADJUTANT_REASONING_BUDGET_TOKENS to an OpenAI
// reasoning_effort: <=0 → "" (omit, provider default), <=1024 → "low",
// <=8192 → "medium", otherwise "high".
func ReasoningEffortForBudget(budget int) string {
	switch {
	case budget <= 0:
		return ""
	case budget <= 1024:
		return "low"
	case budget <= 8192:
		return "medium"
	default:
		return "high"
	}
}

// googleDroppedKeywords are JSON-Schema keywords Gemini's function-declaration
// schema (OpenAPI 3.0 subset) rejects or ignores unsafely.
var googleDroppedKeywords = map[string]struct{}{
	"$schema":               {},
	"$id":                   {},
	"$ref":                  {},
	"$defs":                 {},
	"$comment":              {},
	"definitions":           {},
	"additionalProperties":  {},
	"patternProperties":     {},
	"unevaluatedProperties": {},
	"dependentRequired":     {},
	"dependentSchemas":      {},
	"propertyNames":         {},
	"if":                    {},
	"then":                  {},
	"else":                  {},
	"not":                   {},
	"examples":              {},
	"default":               {},
	"readOnly":              {},
	"writeOnly":             {},
	"deprecated":            {},
	"contentMediaType":      {},
	"contentEncoding":       {},
	"exclusiveMinimum":      {},
	"exclusiveMaximum":      {},
	"multipleOf":            {},
	"uniqueItems":           {},
	"minContains":           {},
	"maxContains":           {},
	"contains":              {},
}

// googleStringFormats are the only string formats Gemini accepts.
var googleStringFormats = map[string]struct{}{"enum": {}, "date-time": {}}

// schemaList returns v as a list of subschemas (nil when it is not a list).
func schemaList(v any) []any {
	list, _ := v.([]any)
	return list
}

// mergeAllOfMember flattens one (already sanitized) allOf member into out:
// properties are merged (the parent's definition wins on conflict), required
// lists are unioned, anyOf alternatives are appended, and any other keyword
// is copied only when the parent does not already set it. This keeps the
// common "base object + extension" allOf pattern intact for Gemini, which
// does not support allOf.
func mergeAllOfMember(out, sub map[string]any, anyOf *[]any) {
	for k, v := range sub {
		switch k {
		case "properties":
			props, ok := v.(map[string]any)
			if !ok {
				continue
			}
			dst, _ := out["properties"].(map[string]any)
			if dst == nil {
				dst = make(map[string]any, len(props))
			}
			for name, p := range props {
				if _, exists := dst[name]; !exists {
					dst[name] = p
				}
			}
			out["properties"] = dst
		case "required":
			add, ok := v.([]any)
			if !ok {
				continue
			}
			cur, _ := out["required"].([]any)
			seen := make(map[any]bool, len(cur)+len(add))
			for _, r := range cur {
				seen[r] = true
			}
			for _, r := range add {
				if !seen[r] {
					seen[r] = true
					cur = append(cur, r)
				}
			}
			out["required"] = cur
		case "anyOf":
			*anyOf = append(*anyOf, schemaList(v)...)
		default:
			if _, exists := out[k]; !exists {
				out[k] = v
			}
		}
	}
}

// SanitizeGoogleSchema returns a copy of a JSON-Schema tool parameter object
// reduced to what Gemini accepts: unsupported keywords are dropped,
// "const" becomes a one-value "enum", "oneOf" is folded into "anyOf"
// (combined with any existing "anyOf"), "allOf" members are merged into the
// parent schema (Gemini has no allOf), type arrays
// such as ["string","null"] become type+nullable, and unsupported string
// formats are removed. Property names are never treated as keywords.
func SanitizeGoogleSchema(schema any) any {
	if schema == nil {
		return nil
	}
	raw, err := json.Marshal(schema)
	if err != nil {
		return schema
	}
	var generic any
	if err := json.Unmarshal(raw, &generic); err != nil {
		return schema
	}
	return sanitizeSchemaNode(generic)
}

func sanitizeSchemaNode(node any) any {
	m, ok := node.(map[string]any)
	if !ok {
		return node
	}
	out := make(map[string]any, len(m))
	variants := map[string][]any{}
	var allOf []map[string]any
	for k, v := range m {
		if _, drop := googleDroppedKeywords[k]; drop {
			continue
		}
		switch k {
		case "properties":
			if props, ok := v.(map[string]any); ok {
				clean := make(map[string]any, len(props))
				for name, p := range props {
					clean[name] = sanitizeSchemaNode(p)
				}
				out[k] = clean
			}
		case "items":
			if list, ok := v.([]any); ok { // tuple form → first schema
				if len(list) > 0 {
					out[k] = sanitizeSchemaNode(list[0])
				}
			} else {
				out[k] = sanitizeSchemaNode(v)
			}
		case "anyOf", "oneOf":
			// Gemini has no oneOf; fold it into anyOf, combined with (never
			// replacing) an anyOf on the same node. anyOf members go first,
			// then oneOf, so the output order is deterministic.
			for _, item := range schemaList(v) {
				variants[k] = append(variants[k], sanitizeSchemaNode(item))
			}
		case "allOf":
			// Gemini has no allOf; its members are merged into this node below.
			for _, item := range schemaList(v) {
				if sub, ok := sanitizeSchemaNode(item).(map[string]any); ok {
					allOf = append(allOf, sub)
				}
			}
		case "const":
			out["enum"] = []any{v}
		case "type":
			if list, ok := v.([]any); ok {
				var types []string
				for _, t := range list {
					if s, ok := t.(string); ok {
						if s == "null" {
							out["nullable"] = true
							continue
						}
						types = append(types, s)
					}
				}
				if len(types) > 0 {
					out["type"] = types[0]
				}
			} else {
				out[k] = v
			}
		default:
			out[k] = v
		}
	}
	anyOf := append(variants["anyOf"], variants["oneOf"]...)
	for _, sub := range allOf {
		mergeAllOfMember(out, sub, &anyOf)
	}
	if len(anyOf) > 0 {
		out["anyOf"] = anyOf
	}
	if f, ok := out["format"].(string); ok {
		t, _ := out["type"].(string)
		if t == "" || strings.EqualFold(t, "string") {
			if _, allowed := googleStringFormats[f]; !allowed {
				delete(out, "format")
			}
		}
	}
	if enum, ok := out["enum"].([]any); ok {
		if _, hasType := out["type"]; !hasType && len(enum) > 0 {
			if _, isStr := enum[0].(string); isStr {
				out["type"] = "string"
			}
		}
	}
	return out
}
