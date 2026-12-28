// SPDX-License-Identifier: Apache-2.0

package anthropic

import (
	"context"
	"fmt"

	sdk "github.com/anthropics/anthropic-sdk-go"

	"github.com/Work-Fort/Adjutant/native/internal/catalog"
)

var _ catalog.Lister = (*Client)(nil)

// ListModels lists models through the Anthropic Models API (catalog.Lister).
// It also reports whether the list is whole: false if the loop stopped at its
// cap before the last page.
func (c *Client) ListModels(ctx context.Context) ([]catalog.Model, bool, error) {
	var out []catalog.Model
	whole := true
	pager := c.api.Models.ListAutoPaging(ctx, sdk.ModelListParams{Limit: sdk.Int(100)})
	for pager.Next() {
		m := pager.Current()
		// The API keeps retired models in its list. Leaving them out keeps
		// the list whole: a complete report must not offer them.
		if m.Lifecycle == sdk.ModelInfoLifecycleRetired {
			continue
		}
		// Raw values are parsed because the SDK coerces strings and
		// fractions into MaxInputTokens and MaxTokens.
		out = append(out, catalog.Model{
			ID:              m.ID,
			DisplayName:     m.DisplayName,
			ContextWindow:   catalog.ParseTokens(m.JSON.MaxInputTokens.Raw()),
			DefaultSettings: catalog.DefaultSettings{MaxOutputTokens: catalog.ParseTokens(m.JSON.MaxTokens.Raw())}.OrNil(),
		})
		if len(out) >= catalog.HardMaxModels*2 {
			whole = false
			break
		}
	}
	if err := pager.Err(); err != nil {
		return nil, false, fmt.Errorf("list anthropic models: %w", err)
	}
	return out, whole, nil
}
