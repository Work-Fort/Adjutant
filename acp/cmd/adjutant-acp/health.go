// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"time"

	"github.com/Work-Fort/Adjutant/acp/internal/acpclient"
	"github.com/Work-Fort/Adjutant/acp/internal/config"
	"github.com/Work-Fort/Adjutant/acp/internal/drain"
	"github.com/Work-Fort/Adjutant/acp/internal/livez"
	"github.com/Work-Fort/Adjutant/acp/internal/profileboot"
)

// Error codes of the Agent Client Protocol.
const (
	acpAuthRequired  = -32000
	acpQuotaExceeded = -32003
)

// These find the cause in the message of an agent that gives neither an ACP
// code nor an error kind.
var (
	signInText = regexp.MustCompile(`(?i)\b(?:(?:HTTP|status|code|error)[ :=]+401\b|unauthenticated\b|unauthorized\b|invalid_grant\b|authentication[ _](?:required|failed|error)|not (?:logged in|signed in|authenticated)\b|run /login\b|copilot login\b|grok login\b|bad credentials\b|no authentication information found|not authorized to use (?:GitHub )?Copilot\b|(?:GitHub |Copilot )?token (?:is )?(?:invalid|expired|revoked)\b|(?:invalid|expired) (?:x-)?api[ -]key|API key (?:not valid|expired))`)
	limitText  = regexp.MustCompile(`(?i)\b(?:(?:HTTP|status|code|error)[ :=]+(?:429|529)\b|resource_exhausted\b|rate[ _-]?limit|(?:usage|session|weekly) limit\b|quota\b|overloaded|free-usage-exhausted|payment required)`)
)

// failureReason returns the health reason for err, or other if err names
// neither a sign-in problem nor a provider limit.
func failureReason(err error, other drain.Reason) drain.Reason {
	var call *acpclient.CallError
	if !errors.As(err, &call) {
		return other
	}
	switch call.Kind {
	case "authentication_failed", "oauth_org_not_allowed":
		return drain.ReasonSignIn
	case "rate_limit", "overloaded", "billing_error":
		return drain.ReasonProviderLimit
	}
	switch call.Code {
	case acpAuthRequired:
		return drain.ReasonSignIn
	case acpQuotaExceeded:
		return drain.ReasonProviderLimit
	}
	switch known := call.Kind != "" && call.Kind != "unknown"; {
	case known:
	case signInText.MatchString(call.Message):
		return drain.ReasonSignIn
	case limitText.MatchString(call.Message):
		return drain.ReasonProviderLimit
	}
	return other
}

func startFailureReason(err error) drain.Reason {
	return failureReason(err, drain.ReasonStartFailed)
}

// turnFailure returns why a turn that ended with err failed, or nil if it
// completed or was cancelled. Running into the prompt timeout is a failure,
// also if the agent then ended the turn cleanly. turnCtx is the turn's context.
func turnFailure(turnCtx context.Context, err error, promptTimeout time.Duration) error {
	if !errors.Is(err, acpclient.ErrPromptCancelled) && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if errors.Is(turnCtx.Err(), context.DeadlineExceeded) {
		return fmt.Errorf("the turn took longer than the prompt timeout (%s)", promptTimeout)
	}
	return nil
}

// healthDetail returns err for the health report, without secrets.
func healthDetail(cfg config.Config, err error) string {
	return profileboot.SanitizeDetail(err, cfg.AnthropicAPIKey, cfg.CopilotGitHubToken, cfg.XAIAPIKey, cfg.HiveToken)
}

// stuckAfter returns how long the main loop may take for one step before
// /livez reports it as stuck. Replaced by tests.
var stuckAfter = func(cfg config.Config) time.Duration {
	return max(cfg.PromptTimeout, cfg.HandoffTimeout, cfg.PromptDoneTimeout) + livez.StuckMargin
}
