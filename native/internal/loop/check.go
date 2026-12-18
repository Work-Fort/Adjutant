// SPDX-License-Identifier: Apache-2.0

package loop

import (
	"context"

	"github.com/Work-Fort/Adjutant/native/internal/llm"
)

// Check sends prompt as a normal turn would, with the same tools, reasoning
// settings and output limit, and returns the first response. It runs no tool.
func (r *Runner) Check(ctx context.Context, prompt string) (llm.ChatResponse, error) {
	r.history = append(r.history, llm.Message{Role: "user", Content: prompt})
	return r.completeTurn(ctx)
}
