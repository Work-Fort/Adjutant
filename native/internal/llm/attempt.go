// SPDX-License-Identifier: Apache-2.0

package llm

import "context"

type attemptKey struct{}

// AttemptObserver is scoped to one Complete call. It sees only counts, not
// request headers, response identifiers, or provider errors.
type AttemptObserver struct {
	BeforeSend     func()
	DiscardedUsage func(Usage)
}

func WithAttemptObserver(ctx context.Context, observer AttemptObserver) context.Context {
	return context.WithValue(ctx, attemptKey{}, observer)
}

func Attempts(ctx context.Context) AttemptObserver {
	observer, _ := ctx.Value(attemptKey{}).(AttemptObserver)
	return observer
}
