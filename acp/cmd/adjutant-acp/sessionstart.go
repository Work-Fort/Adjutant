// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// callWithin runs one step of a session start (an ACP call named step) with a
// time limit of its own. When that limit, and not ctx, ends the call, the
// error names the step and how long it waited, so the worker log shows which
// step was slow.
func callWithin[T any](ctx context.Context, step string, limit time.Duration, call func(context.Context) (T, error)) (T, error) {
	callCtx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	v, err := call(callCtx)
	if err != nil && ctx.Err() == nil && errors.Is(callCtx.Err(), context.DeadlineExceeded) {
		err = fmt.Errorf("%s did not answer within %s: %w", step, limit, err)
	}
	return v, err
}
