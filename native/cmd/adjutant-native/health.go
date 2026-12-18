// SPDX-License-Identifier: Apache-2.0

package main

import (
	"errors"
	"time"

	"github.com/Work-Fort/Adjutant/native/internal/config"
	"github.com/Work-Fort/Adjutant/native/internal/drain"
	"github.com/Work-Fort/Adjutant/native/internal/livez"
	"github.com/Work-Fort/Adjutant/native/internal/llm"
	"github.com/Work-Fort/Adjutant/native/internal/profileboot"
)

// failureReason returns the health reason for the error of a failed turn.
func failureReason(err error) drain.Reason {
	switch {
	case errors.Is(err, llm.ErrUnauthorized):
		return drain.ReasonSignIn
	case errors.Is(err, llm.ErrRateLimited), errors.Is(err, llm.ErrNoCredit):
		return drain.ReasonProviderLimit
	}
	return drain.ReasonPromptFailed
}

// healthDetail returns err for the health report, without secrets.
func healthDetail(cfg config.Config, err error) string {
	return profileboot.SanitizeDetail(err, cfg.OpenAIAPIKey, cfg.HiveToken)
}

// stuckAfter returns how long the main loop may take for one step, such as a
// model request with its retries or a tool call, before /livez reports it as
// stuck. A turn as a whole has no time limit. Replaced by tests.
var stuckAfter = func(cfg config.Config) time.Duration {
	retryDelay := cfg.LLMRetryMaxDelay
	if retryDelay <= 0 {
		retryDelay = llm.DefaultRetryPolicy().MaxDelay
	}
	request := time.Duration(cfg.LLMMaxRetries+1) * (llm.RequestTimeout + retryDelay)
	return max(request, cfg.BashTimeout, cfg.PromptDoneTimeout) + livez.StuckMargin
}
