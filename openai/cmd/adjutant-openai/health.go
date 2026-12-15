// SPDX-License-Identifier: Apache-2.0

package main

import (
	"errors"

	"github.com/Work-Fort/Adjutant/openai/internal/config"
	"github.com/Work-Fort/Adjutant/openai/internal/drain"
	"github.com/Work-Fort/Adjutant/openai/internal/llm"
	"github.com/Work-Fort/Adjutant/openai/internal/profileboot"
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
