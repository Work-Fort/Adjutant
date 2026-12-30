// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"regexp"
	"time"

	"github.com/Work-Fort/Adjutant/acp/internal/acpclient"
	"github.com/Work-Fort/Adjutant/acp/internal/profileboot"
)

// modelRetryBackoff is the wait before each retry of the model setting.
var modelRetryBackoff = []time.Duration{time.Second, 2 * time.Second, 4 * time.Second}

// rpcInternalError is the JSON-RPC code "Internal error", with which agents
// report a failed request to their provider.
const rpcInternalError = -32603

// transientNetworkPattern matches the network, DNS and gateway failures that
// agents pass on as text only. The status codes must stand alone, so that a
// longer number does not count.
var transientNetworkPattern = regexp.MustCompile(`(?i)network error|connection refused|connection reset|i/o timeout|` +
	`econnrefused|econnreset|etimedout|enotfound|eai_again|temporary failure in name resolution|` +
	`fetch failed|socket hang up|tls handshake timeout|\b50[234]\b`)

// transientNetworkError reports whether err is an agent's answer that a short
// network failure can explain: an internal error without an errorKind whose
// message names such a failure.
func transientNetworkError(err error) bool {
	var call *acpclient.CallError
	return errors.As(err, &call) && call.Code == rpcInternalError &&
		acpclient.ErrorKind(err) == "" && transientNetworkPattern.MatchString(call.Message)
}

// setModelWithRetry calls set, and again after each wait of backoff while it
// fails with a transient network error. Any other error, and the end of ctx,
// ends it at once. sleep is sleepContext, except in tests.
func setModelWithRetry(ctx context.Context, backoff []time.Duration, sleep func(context.Context, time.Duration) error, set func(context.Context) (string, error)) (string, error) {
	for attempt := 0; ; attempt++ {
		selected, err := set(ctx)
		if err == nil || ctx.Err() != nil || attempt >= len(backoff) || !transientNetworkError(err) {
			return selected, err
		}
		log.Printf("adjutant-acp: the model setting failed with a network error; retry %d of %d in %s: %s",
			attempt+1, len(backoff), backoff[attempt], profileboot.Sanitize(err))
		if ctxErr := sleep(ctx, backoff[attempt]); ctxErr != nil {
			return "", fmt.Errorf("%w while waiting to retry: %w", ctxErr, err)
		}
	}
}

// sleepContext waits for d, or returns the error of ctx when that ends first.
func sleepContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
