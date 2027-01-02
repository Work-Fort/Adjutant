// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/Work-Fort/Adjutant/native/internal/check"
	"github.com/Work-Fort/Adjutant/native/internal/config"
	"github.com/Work-Fort/Adjutant/native/internal/drain"
	"github.com/Work-Fort/Adjutant/native/internal/hive"
	"github.com/Work-Fort/Adjutant/native/internal/llm"
	"github.com/Work-Fort/Adjutant/native/internal/loop"
	"github.com/Work-Fort/Adjutant/native/internal/network"
	"github.com/Work-Fort/Adjutant/native/internal/runtimeswitch"
)

const (
	checkSystemPrompt = "This is a connection test. Reply with OK. Do not use any tools."
	checkPrompt       = "Reply with OK."
	checkHiveAttempts = 2
)

// keyVariables select the API key. A missing key ends the test, but only after
// the rest of the configuration was resolved for the report.
var keyVariables = []string{
	"ADJUTANT_NATIVE_API_KEY", "ADJUTANT_NATIVE_API_KEY_FILE",
	"ADJUTANT_OPENAI_API_KEY", "ADJUTANT_OPENAI_API_KEY_FILE", "ADJUTANT_GOOGLE_API_KEY_FILE",
	"ADJUTANT_ANTHROPIC_API_KEY", "ADJUTANT_ANTHROPIC_API_KEY_FILE", "ADJUTANT_CREDENTIAL_REF",
	"ADJUTANT_XAI_API_KEY", "ADJUTANT_XAI_API_KEY_FILE", "XAI_API_KEY", "XAI_API_KEY_FILE",
}

// runCheck implements --check: one tiny request with the configuration of a
// worker. Its logs hold no provider output.
func runCheck(timeout time.Duration, stdout io.Writer) int {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	report := check.Report{Result: check.Failed}
	finish := func(result check.Result, code int, reason string) int {
		report.Result = result
		log.Printf("adjutant-native: check: %s (provider=%s, harness=%s, model=%s): %s", result, report.Provider, report.Harness, report.Model, reason)
		report.Write(stdout)
		return code
	}

	cleanup, err := network.SetupTemporary()
	defer cleanup()
	if err != nil {
		return finish(check.Failed, check.ExitConfig, "network settings: "+err.Error())
	}

	cfg, err := resolveCheck(ctx)
	if errors.Is(err, errHandedOver) {
		return runtimeswitch.ExitCode // the other runtime prints the report
	}
	report.Provider, report.Harness, report.Model = cfg.Provider, cfg.Harness, cfg.OpenAIModel
	var llmClient loop.Completer
	if err == nil {
		if llmClient, err = newCompleter(cfg); err != nil {
			err = &configError{err}
		}
	}
	if err != nil {
		reason := healthDetail(cfg, err)
		var invalid *configError
		switch {
		case ctx.Err() != nil:
			result, reason := checkResult(ctx, err)
			return finish(result, result.ExitCode(), reason)
		case errors.Is(err, config.ErrNoKey):
			return finish(check.SignInRejected, check.SignInRejected.ExitCode(), reason)
		case errors.As(err, &invalid):
			return finish(check.Failed, check.ExitConfig, reason)
		}
		return finish(check.Failed, check.Failed.ExitCode(), reason)
	}

	// The clients log some details of a response.
	logs := log.Writer()
	log.SetOutput(io.Discard)
	resp, err := loop.NewRunner(llmClient, cfg.OpenAIModel, checkSystemPrompt, cfg, nil, nil).Check(ctx, checkPrompt)
	log.SetOutput(logs)
	if err == nil && !answered(resp) {
		err = errEmptyAnswer
	}
	result, reason := checkResult(ctx, err)
	return finish(result, result.ExitCode(), reason)
}

// configError marks a configuration that cannot work (check.ExitConfig).
type configError struct{ error }

func (e *configError) Unwrap() error { return e.error }

// errHandedOver ends a check without a report: the supervisor starts the check
// of the other runtime (handOff).
var errHandedOver = errors.New("handed over to the other runtime")

// resolveCheck resolves the configuration as for a worker. Also with an error,
// the result holds what is known of it. A profile for the other runtime of the
// combined image gives errHandedOver, and so does an env config that is only
// for an ACP agent.
func resolveCheck(ctx context.Context) (config.Config, error) {
	rawDispatch := os.Getenv(config.DispatchProfileEnv)
	if handOff(config.DispatchRuntime(rawDispatch)) {
		return config.Config{}, errHandedOver
	}
	cfg, err := resolveCheckConfig(ctx, rawDispatch)
	var invalid *configError
	if errors.As(err, &invalid) && strings.TrimSpace(rawDispatch) == "" && envNamesACP(os.Getenv) && handOff(runtimeswitch.ACP) {
		return cfg, errHandedOver
	}
	return cfg, err
}

// envNamesACP reports whether the environment configures an ACP agent and no
// provider of this runner. With Hive, its profile or agent record decides: the
// other runtime could hand a check back.
func envNamesACP(getenv func(string) string) bool {
	set := func(key string) bool { return strings.TrimSpace(getenv(key)) != "" }
	if !set("ADJUTANT_ACP_MODE") || set("HIVE_URL") {
		return false
	}
	if _, err := config.ParseProvider(getenv("ADJUTANT_PROVIDER")); err == nil && set("ADJUTANT_PROVIDER") {
		return false
	}
	return !set("ADJUTANT_HARNESS") && config.NativeEnv(getenv, "", "BASE_URL") == ""
}

func resolveCheckConfig(ctx context.Context, rawDispatch string) (config.Config, error) {
	lookup := check.Lookup(os.LookupEnv)
	cfg, err := config.LoadUnresolvedFrom(lookup)
	var noKey error
	if errors.Is(err, config.ErrNoKey) {
		noKey = err
		cfg, err = config.LoadUnresolvedFrom(check.Without(lookup, keyVariables...))
	}
	if err != nil {
		return cfg, &configError{err}
	}
	dispatch, err := config.ParseDispatchProfile(rawDispatch, cfg.ExpectedRuntimes...)
	if err != nil {
		return cfg, &configError{err}
	}
	cfg.Dispatched = dispatch != nil
	var prov hive.ProvisioningResponse
	if cfg.HiveURL != "" {
		prov, err = fetchProvisioning(ctx, cfg, min(cfg.HiveRetryAttempts, checkHiveAttempts), hive.ProvisioningQuery{})
		mismatch := errors.Is(err, hive.ErrRuntimeMismatch)
		if (err == nil || mismatch) && dispatch == nil && handOff(provisionedRuntime(prov)) {
			return cfg, errHandedOver
		}
		switch {
		case mismatch:
			return cfg, &configError{fmt.Errorf("hive bootstrap failed: %w", err)}
		case err != nil:
			return cfg, fmt.Errorf("hive bootstrap failed: %w", err)
		}
	}
	if dispatch != nil {
		prov.Profile = dispatch
	}
	cfg, err = applyConfig(cfg, prov.Profile)
	if err != nil {
		_ = cfg.Finalize() // sets the harness, also if the profile failed before
	}
	if cfg.OpenAIModel == "" {
		cfg.OpenAIModel = prov.Agent.Model
		cfg.ApplyModelDefaults(cfg.OpenAIModel)
	}
	switch {
	case noKey != nil:
		return cfg, noKey
	case err != nil:
		return cfg, &configError{err}
	case cfg.OpenAIModel == "":
		return cfg, &configError{errors.New("no model configured via ADJUTANT_NATIVE_MODEL (or ADJUTANT_OPENAI_MODEL) or Hive")}
	}
	cfg.LLMMaxRetries = 0
	return cfg, nil
}

var errEmptyAnswer = errors.New("empty answer")

// answered reports whether resp comes from a model. A wrong base URL can answer
// any request with an empty page.
func answered(resp llm.ChatResponse) bool {
	m := resp.Message
	return m.Content != "" || m.ReasoningContent != "" || len(m.ToolCalls) > 0 || (resp.ID != "" && resp.FinishReason != "")
}

// checkResult classifies the outcome of the request. The reason is for the log
// and has no provider output and no URL.
func checkResult(ctx context.Context, err error) (check.Result, string) {
	switch {
	case err == nil:
		return check.OK, "the model answered"
	case errors.Is(err, llm.ErrOutputLimit):
		return check.OK, "the model answered up to the output limit"
	case errors.Is(err, errEmptyAnswer):
		return check.Failed, "the answer was empty or not from a model API; check the base URL"
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return check.Timeout, "the time limit was reached"
	case ctx.Err() != nil:
		return check.Failed, "stopped by a signal"
	}
	switch failureReason(err) {
	case drain.ReasonSignIn:
		return check.SignInRejected, "the provider rejected the API key"
	case drain.ReasonProviderLimit:
		return check.LimitReached, "rate limit, used-up quota or overloaded provider"
	}
	if errors.Is(err, llm.ErrModelNotFound) {
		return check.ModelNotFound, "the provider does not know the model"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return check.Timeout, "the request took too long"
	}
	if reason := unreachableReason(err); reason != "" {
		return check.Unreachable, reason
	}
	if errors.Is(err, llm.ErrContextOverflow) {
		return check.Failed, "the request does not fit the context window of the model"
	}
	if status := llm.HTTPStatus(err); status != 0 {
		return check.Failed, fmt.Sprintf("the provider answered HTTP %d; the model may not support tools or a configured setting", status)
	}
	return check.Failed, "the provider answered with an error or an unexpected response"
}

// unreachableReason returns why no connection was made or kept, or "" if err
// has another cause.
func unreachableReason(err error) string {
	var (
		dns    *net.DNSError
		cert   *tls.CertificateVerificationError
		record tls.RecordHeaderError
		op     *net.OpError
		post   *url.Error // the request got no response
	)
	if reason := network.ProxyFailure(err); reason != "" {
		return reason
	}
	switch {
	case errors.As(err, &dns):
		return "the host name does not resolve"
	case errors.As(err, &cert):
		return "the TLS certificate is not trusted or not valid for the host"
	case errors.As(err, &record):
		return "the endpoint does not speak TLS"
	case errors.Is(err, syscall.ECONNREFUSED):
		return "the connection was refused"
	case errors.As(err, &op), errors.As(err, &post), errors.Is(err, io.ErrUnexpectedEOF):
		return "the connection failed"
	}
	return ""
}
