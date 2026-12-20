// SPDX-License-Identifier: Apache-2.0

package acpclient

import (
	"context"
	"encoding/json"
	"fmt"
)

// MethodNotFound is the JSON-RPC code of a method that the agent does not know.
const MethodNotFound = -32601

// KnownModel is a model that the connector knows.
type KnownModel struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// KnownCandidate says that a candidate is another name of the known model
// KnownID.
type KnownCandidate struct {
	ID      string `json:"id"`
	KnownID string `json:"knownId"`
}

// ProviderModels is the answer to _providers/models.
type ProviderModels struct {
	KnownModels     []KnownModel     `json:"knownModels"`
	KnownCandidates []KnownCandidate `json:"knownCandidates"`
}

// ProviderModels asks the connector which models it knows (_providers/models).
// It needs no session and no sign-in. candidates are model IDs that are
// reported only when the connector knows them. The connector caches its answer
// for the life of its process: start a new one for each question.
func (c *Client) ProviderModels(ctx context.Context, candidates []string) (ProviderModels, error) {
	params := map[string]any{}
	if len(candidates) > 0 {
		params["candidateModels"] = candidates
	}
	raw, err := c.call(ctx, "_providers/models", params, "", 0)
	if err != nil {
		return ProviderModels{}, err
	}
	var out ProviderModels
	if err := json.Unmarshal(raw, &out); err != nil {
		return ProviderModels{}, fmt.Errorf("decode _providers/models: %w", err)
	}
	return out, nil
}
