// SPDX-License-Identifier: Apache-2.0

package acpclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// modelSetting is how the agent lets a client choose the session's model,
// taken from its session/new response.
type modelSetting struct {
	configID string // of the model config option, "" if there is none
	options  []modelOption
	legacy   bool // the older session/set_model
}

type modelOption struct {
	Value   string        `json:"value"`
	Name    string        `json:"name"`
	Options []modelOption `json:"options"` // set when this entry is a group
}

type configOption struct {
	ID           string          `json:"id"`
	Category     string          `json:"category"`
	CurrentValue json.RawMessage `json:"currentValue"` // a bool for some options
	Options      []modelOption   `json:"options"`
}

func findModelOption(options []configOption) *configOption {
	for i, o := range options {
		if o.ID == "model" {
			return &options[i]
		}
	}
	for i, o := range options {
		if o.Category == "model" {
			return &options[i]
		}
	}
	return nil
}

func parseModelSetting(session json.RawMessage) modelSetting {
	var s struct {
		ConfigOptions []configOption  `json:"configOptions"`
		Models        json.RawMessage `json:"models"`
	}
	_ = json.Unmarshal(session, &s) // without a model setting SetModel fails
	out := modelSetting{legacy: len(s.Models) > 0 && string(s.Models) != "null"}
	if o := findModelOption(s.ConfigOptions); o != nil {
		out.configID = o.ID
		for _, entry := range o.Options {
			if len(entry.Options) > 0 {
				out.options = append(out.options, entry.Options...)
			} else {
				out.options = append(out.options, entry)
			}
		}
	}
	return out
}

// match returns the listed value for model, or model itself: agents also
// accept aliases and models they do not list.
func (m modelSetting) match(model string) string {
	for _, o := range m.options {
		if o.Value == model {
			return model
		}
	}
	for _, o := range m.options {
		if strings.EqualFold(o.Value, model) || strings.EqualFold(o.Name, model) {
			return o.Value
		}
	}
	return model
}

// SetModel selects model for the session opened by NewSession. This is the only
// setting that wins over every environment variable and settings file of the
// agent, and the agent refuses a model it cannot use. It returns the agent's
// own name for the selected model.
func (c *Client) SetModel(ctx context.Context, sessionID, model string) (string, error) {
	value := c.model.match(model)
	switch {
	case c.model.configID != "":
		raw, err := c.call(ctx, "session/set_config_option", map[string]any{
			"sessionId": sessionID, "configId": c.model.configID, "value": value,
		}, "", 0)
		if err != nil {
			return "", fmt.Errorf("set model %q: %w", model, err)
		}
		var out struct {
			ConfigOptions []configOption `json:"configOptions"`
		}
		var current string
		if json.Unmarshal(raw, &out) == nil {
			if o := findModelOption(out.ConfigOptions); o != nil {
				_ = json.Unmarshal(o.CurrentValue, &current)
			}
		}
		if current == "" {
			current = value
		}
		return current, nil
	case c.model.legacy:
		if _, err := c.call(ctx, "session/set_model", map[string]any{"sessionId": sessionID, "modelId": value}, "", 0); err != nil {
			return "", fmt.Errorf("set model %q: %w", model, err)
		}
		return value, nil
	}
	return "", fmt.Errorf("set model %q: %w", model, errors.New("the agent offers no model setting"))
}
