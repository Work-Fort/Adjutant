// SPDX-License-Identifier: Apache-2.0

package hive

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	hivev1 "github.com/Work-Fort/Proto/gen/go/workfort/hive/v1"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/Work-Fort/Adjutant/native/internal/config"
	"github.com/Work-Fort/Adjutant/native/internal/websearch"
)

// ToolBindingsPath is Hive's list of the tool accounts granted to the caller.
const ToolBindingsPath = "/v1/agents/me/tool-bindings"

// ToolBindings is the "tool_bindings" field of the provisioning response: a
// bare JSON array of workfort.hive.v1.ToolBinding, absent when the agent has
// no grant. Each element is decoded with ProtoJSON. An element that does not
// decode is left out, so the tool it was for fails closed, and it never fails
// the provisioning decode.
type ToolBindings []websearch.ToolBinding

// UnmarshalJSON implements json.Unmarshaler.
func (b *ToolBindings) UnmarshalJSON(data []byte) error {
	*b = nil
	var raw []json.RawMessage
	if json.Unmarshal(data, &raw) != nil {
		return nil // not an array: no bindings
	}
	opts := protojson.UnmarshalOptions{DiscardUnknown: true}
	for _, r := range raw {
		var tb hivev1.ToolBinding
		if opts.Unmarshal(r, &tb) == nil {
			*b = append(*b, toolBinding(&tb))
		}
	}
	return nil
}

// FetchToolBindings gets GET /v1/agents/me/tool-bindings, a
// workfort.hive.v1.ListToolBindingsResponse, with bounded retry. The runner
// uses it when it reloads the profile; at session start the bindings come with
// the provisioning response.
func FetchToolBindings(ctx context.Context, baseURL, token string, tlsCfg config.TLSConfig, attempts int, interval time.Duration) ([]websearch.ToolBinding, error) {
	httpClient, err := newHTTPClient(tlsCfg)
	if err != nil {
		return nil, err
	}
	endpoint := strings.TrimRight(baseURL, "/") + ToolBindingsPath
	_, body, err := fetchWithRetry(ctx, httpClient, endpoint, token, attempts, interval)
	if err != nil {
		return nil, err
	}
	var resp hivev1.ListToolBindingsResponse
	if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(body, &resp); err != nil {
		return nil, fmt.Errorf("decode tool bindings: %w", err)
	}
	return toolBindings(resp.GetBindings()), nil
}

// toolBindings copies the bindings from their wire type, nil for none.
func toolBindings(in []*hivev1.ToolBinding) []websearch.ToolBinding {
	var out []websearch.ToolBinding
	for _, tb := range in {
		out = append(out, toolBinding(tb))
	}
	return out
}

func toolBinding(tb *hivev1.ToolBinding) websearch.ToolBinding {
	out := websearch.ToolBinding{Tool: tb.GetTool(), ToolAccountID: tb.GetToolAccountId()}
	if src := tb.GetCredentialSource(); src != nil {
		out.CredentialSource = &websearch.ToolCredentialSource{Kind: src.GetKind(), Ref: src.GetRef()}
	}
	return out
}
