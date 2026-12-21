// SPDX-License-Identifier: Apache-2.0

package acpclient

import (
	"bytes"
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

// currentModel returns the selected value of the model option, or "".
func currentModel(options []configOption) string {
	var current string
	if o := findModelOption(options); o != nil {
		_ = json.Unmarshal(o.CurrentValue, &current)
	}
	return current
}

// sessionModel follows the model of the session opened last, as the agent
// reports it. It is updated on the reader goroutine, so in the agent's order.
// All methods need Client.stateMu.
type sessionModel struct {
	id        string // of the session
	model     string
	requested string // last successful selection, before alias matching
	inferred  bool   // compatibility fallback when the selection reply omitted its model
}

func (s *sessionModel) observeResult(method string, result json.RawMessage) {
	if method != "session/new" && method != "session/set_config_option" {
		return
	}
	var r struct {
		SessionID     string         `json:"sessionId"`
		ConfigOptions []configOption `json:"configOptions"`
	}
	_ = json.Unmarshal(result, &r)
	model := currentModel(r.ConfigOptions)
	if method == "session/new" {
		if model == "" { // agents with the older session/set_model
			var legacy struct {
				Models struct {
					CurrentModelID string `json:"currentModelId"`
				} `json:"models"`
			}
			_ = json.Unmarshal(result, &legacy)
			model = legacy.Models.CurrentModelID
		}
		*s = sessionModel{id: r.SessionID, model: model}
	} else if model != "" {
		s.model, s.inferred = model, false
	}
}

// observeUpdate notes a model that the agent changed by itself, for example a
// fallback. claude-agent-acp also reports the models of subagents this way: in
// the main session they are marked with the tool call that started them.
func (s *sessionModel) observeUpdate(params json.RawMessage) {
	if !bytes.Contains(params, []byte("config_option_update")) {
		return
	}
	var p struct {
		SessionID string `json:"sessionId"`
		Update    struct {
			SessionUpdate string         `json:"sessionUpdate"`
			ConfigOptions []configOption `json:"configOptions"`
			Meta          struct {
				ClaudeCode struct {
					ParentToolUseID string `json:"parentToolUseId"`
				} `json:"claudeCode"`
			} `json:"_meta"`
		} `json:"update"`
	}
	if json.Unmarshal(params, &p) != nil || p.Update.SessionUpdate != "config_option_update" ||
		p.SessionID != s.id || p.Update.Meta.ClaudeCode.ParentToolUseID != "" {
		return
	}
	if findModelOption(p.Update.ConfigOptions) != nil {
		s.model, s.inferred = currentModel(p.Update.ConfigOptions), false
	}
}

// Model returns the agent's own name for the model of the session opened last,
// or "" if the agent did not report one.
func (c *Client) Model() string {
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	return c.session.model
}

// ModelIdentity snapshots the selection and session together. Model retains
// its historical fallback for empty acknowledgements, not version evidence.
func (c *Client) ModelIdentity() (requested, model string, reported bool) {
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	s := c.session
	return s.requested, s.model, !s.inferred && s.model != ""
}

// modelSelection keeps the original selection local. Only the matched value
// is sent to the agent, using its modern or legacy field name.
type modelSelection struct {
	SessionID string `json:"sessionId"`
	ConfigID  string `json:"configId,omitempty"`
	Value     string `json:"value,omitempty"`
	ModelID   string `json:"modelId,omitempty"`
	requested string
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
		raw, err := c.call(ctx, "session/set_config_option", modelSelection{
			SessionID: sessionID, ConfigID: c.model.configID, Value: value, requested: model,
		}, "", 0)
		if err != nil {
			return "", fmt.Errorf("set model %q: %w", model, err)
		}
		var out struct {
			ConfigOptions []configOption `json:"configOptions"`
		}
		_ = json.Unmarshal(raw, &out)
		current := currentModel(out.ConfigOptions)
		if current == "" {
			current = value
		}
		return current, nil
	case c.model.legacy:
		if _, err := c.call(ctx, "session/set_model", modelSelection{SessionID: sessionID, ModelID: value, requested: model}, "", 0); err != nil {
			return "", fmt.Errorf("set model %q: %w", model, err)
		}
		return value, nil
	}
	return "", fmt.Errorf("set model %q: %w", model, errors.New("the agent offers no model setting"))
}
