// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/Work-Fort/Adjutant/acp/internal/acpclient"
	"github.com/Work-Fort/Adjutant/acp/internal/auth"
	"github.com/Work-Fort/Adjutant/acp/internal/check"
	"github.com/Work-Fort/Adjutant/acp/internal/config"
	"github.com/Work-Fort/Adjutant/acp/internal/drain"
	"github.com/Work-Fort/Adjutant/acp/internal/hive"
	"github.com/Work-Fort/Adjutant/acp/internal/network"
	"github.com/Work-Fort/Adjutant/acp/internal/runtimeswitch"
	"github.com/Work-Fort/Adjutant/acp/internal/spawn"
)

const (
	checkPrompt       = "This is a connection test. Reply with OK. Do not use any tools."
	checkHiveAttempts = 2
	// checkMaxCloseTime is the time kept for stopping the agent, which may be
	// saving a renewed sign-in.
	checkMaxCloseTime = 5 * time.Second
	acpInvalidParams  = -32602
)

// runCheck implements --check: one tiny prompt to the agent, started as for a
// worker. Its logs hold no output of the agent or provider.
func runCheck(timeout time.Duration, stdout io.Writer) int {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	closeTime := min(checkMaxCloseTime, timeout/4)
	ctx, cancel := context.WithTimeout(ctx, timeout-closeTime)
	defer cancel()

	cleanup, err := network.SetupTemporary()
	defer cleanup()
	if err != nil {
		log.Printf("adjutant-acp: check: %s: network settings: %v", check.Failed, err)
		check.Report{Result: check.Failed}.Write(stdout)
		return check.ExitConfig
	}

	// One tracker for the profile's credentials and the sign-in retry.
	creds := auth.NewSyncTracker()
	cfg, err := resolveCheck(ctx, creds)
	if errors.Is(err, errHandedOver) {
		return runtimeswitch.ExitCode // the other runtime prints the report
	}
	model := checkModel(cfg)
	if err == nil {
		model, err = checkAgent(ctx, cfg, creds, model, closeTime)
	}
	result, reason := checkResult(ctx, cfg, err)
	code := result.ExitCode()
	var invalid *configError
	if result == check.Failed && errors.As(err, &invalid) {
		code = check.ExitConfig
	}
	report := check.Report{Result: result, Provider: cfg.Provider, Harness: cfg.Harness(), Model: model}
	log.Printf("adjutant-acp: check: %s (provider=%s, harness=%s, model=%s): %s", result, report.Provider, report.Harness, report.Model, reason)
	report.Write(stdout)
	return code
}

// configError marks a configuration that cannot work (check.ExitConfig).
type configError struct{ error }

func (e *configError) Unwrap() error { return e.error }

// localError is an error of the runner itself: its text can be logged.
type localError struct{ error }

func (e *localError) Unwrap() error { return e.error }

var (
	errCheckNoTool  = errors.New("the agent is not installed or cannot be run")
	errCheckNoReply = errors.New("the agent ended the turn without an answer")
)

// errHandedOver ends a check without a report: the supervisor starts the check
// of the other runtime (handOff).
var errHandedOver = errors.New("handed over to the other runtime")

// resolveCheck resolves the configuration as for a worker. Also with an error,
// the result holds what is known of it. A profile for the other runtime of the
// combined image gives errHandedOver.
func resolveCheck(ctx context.Context, creds *auth.SyncTracker) (config.Config, error) {
	rawDispatch := os.Getenv(config.DispatchProfileEnv)
	if handOff(config.DispatchRuntime(rawDispatch)) {
		return config.Config{}, errHandedOver
	}
	lookup := check.Lookup(os.LookupEnv)
	cfg, err := config.LoadFromLookup(lookup)
	var noKey error
	if errors.Is(err, config.ErrNoKey) {
		noKey = &localError{err}
		cfg, err = config.LoadFromLookup(check.Without(lookup, "ANTHROPIC_API_KEY_FILE", "ANTHROPIC_API_KEY"))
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
			return cfg, &localError{fmt.Errorf("hive bootstrap failed: %w", err)}
		}
	}
	if dispatch != nil {
		prov.Profile = dispatch
	}
	if prov.Profile == nil || noKey != nil {
		return cfg, noKey
	}
	next, err := profileConfig(cfg, prov.Profile, creds)
	if err != nil {
		if next.Model == "" {
			next.Model = strings.TrimSpace(prov.Profile.Model)
		}
		return next, &configError{err}
	}
	return next, nil
}

// checkModel returns the configured model, or "" if the agent decides.
func checkModel(cfg config.Config) string {
	if cfg.Model != "" {
		return cfg.Model
	}
	switch cfg.Harness() {
	case config.HarnessClaude:
		return strings.TrimSpace(os.Getenv("ANTHROPIC_MODEL"))
	case config.HarnessAgy:
		return strings.TrimSpace(os.Getenv("AGY_CLI_MODEL"))
	case config.HarnessCopilot:
		return strings.TrimSpace(os.Getenv("COPILOT_MODEL"))
	}
	return ""
}

// checkAgent signs in and prompts the agent. It returns model, or if that is ""
// the one that the agent reports.
func checkAgent(ctx context.Context, cfg config.Config, creds *auth.SyncTracker, model string, closeTime time.Duration) (string, error) {
	if info, err := os.Stat(cfg.ACPBin); err != nil || info.IsDir() {
		return model, errCheckNoTool
	}
	if cfg.Harness() == config.HarnessClaude && cfg.ClaudeCodeExecutable != "" {
		if _, err := exec.LookPath(cfg.ClaudeCodeExecutable); err != nil {
			return model, errCheckNoTool
		}
	}
	if !cfg.FromProfile { // otherwise checked by ApplyProfile
		if cfg.AuthSentinel != "" && !auth.Ready(cfg.AuthSentinel) {
			return model, &localError{auth.ErrNoCredentials}
		}
		if _, err := syncWorkerCredentials(cfg, creds); err != nil {
			return model, &localError{err}
		}
	}

	reported, err := askAgent(ctx, cfg, closeTime)
	if err != nil && ctx.Err() == nil && failureReason(err, "") == drain.ReasonSignIn {
		// The shared sign-in may just have been renewed.
		if changed, syncErr := syncWorkerCredentials(cfg, creds); syncErr == nil && changed {
			reported, err = askAgent(ctx, cfg, closeTime)
		}
	}
	if model == "" {
		model = reported
	}
	return model, err
}

// askAgent runs the agent for one prompt. No process of it is left afterwards.
func askAgent(ctx context.Context, cfg config.Config, closeTime time.Duration) (model string, err error) {
	env, err := prepareAgent(cfg)
	if err != nil {
		return "", &localError{err}
	}
	secretEnv, err := agentSecretEnv(cfg)
	if err != nil {
		return "", &localError{err}
	}
	env = append(env, secretEnv...)
	var sessionMeta map[string]any
	switch cfg.Harness() { // the agents report a limit at once only without retries
	case config.HarnessClaude:
		env = append(env, "CLAUDE_CODE_MAX_RETRIES=0")
		// Saves no transcript. session/delete would only archive it, because of
		// our client capabilities.
		sessionMeta = map[string]any{"claudeCode": map[string]any{"options": map[string]any{"persistSession": false}}}
	case config.HarnessAgy:
		env = append(env, "AGY_CLI_MODEL_API_MAX_RETRIES=0")
	}
	dir := cfg.Workspace
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		parent := ""
		if spawn.Split() {
			parent = "/tmp" // the agent cannot enter the runner's own TMPDIR
		}
		if dir, err = os.MkdirTemp(parent, "adjutant-check-*"); err != nil {
			return "", &localError{err}
		}
		defer os.RemoveAll(dir)
		if spawn.Split() {
			if err := os.Chmod(dir, 0o755); err != nil {
				return "", &localError{err}
			}
		}
	}

	// No tools for the Copilot CLI, which may run one without asking for the
	// permission that StartForCheck refuses.
	c, err := acpclient.StartForCheck(cfg.ACPBin, cfg.CheckACPArgs(), dir, env, append(cfg.AccountEnv(), cfg.ModelEnv()...)...)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, fs.ErrPermission) || errors.Is(err, syscall.ENOEXEC) {
		return "", errCheckNoTool
	}
	if err != nil {
		return "", &localError{err}
	}
	defer c.CloseGroup(closeTime)

	if err := c.Initialize(ctx, clientCapabilities(cfg)); err != nil {
		return "", err
	}
	sid, err := c.NewSessionWithMeta(ctx, dir, sessionMeta)
	if err != nil {
		return "", err
	}
	if cfg.SetsModel() {
		if _, err := c.SetModel(ctx, sid, cfg.Model); err != nil {
			return c.Model(), err
		}
	}
	answer, stopReason, err := c.Ask(ctx, sid, checkPrompt)
	switch {
	case err != nil:
	case strings.HasPrefix(answer, agyFailure):
		err = &acpclient.CallError{Method: "session/prompt", Message: answer}
	case stopReason != "max_tokens" && (stopReason != "end_turn" || answer == ""):
		err = errCheckNoReply
	}
	return c.Model(), err
}

// agyFailure starts the text with which agy ends a turn, as if it succeeded,
// that failed because of the provider.
const agyFailure = "\u26a0"

// These find the cause in the message of an agent that gives no error kind.
// claude-agent-acp also gives "server_error" for an overload or if it has no
// connection.
var (
	modelText       = regexp.MustCompile(`(?i)\bmodels?\b.{0,160}?\b(?:not found|not exist|may not exist|not available)\b|\b(?:invalid|unknown|no such) model\b`)
	unreachableText = regexp.MustCompile(`(?i)\b(?:ECONNREFUSED|ECONNRESET|ENOTFOUND|EAI_AGAIN|ETIMEDOUT|EHOSTUNREACH|ENETUNREACH|EPROTO)\b|connection (?:error|refused|reset)|network issue|unable to connect|no such host|network is unreachable|\bdial tcp\b|\bx509:|TLS handshake|certificate`)
	errorKind       = regexp.MustCompile(`^[a-z_]{1,40}$`)
)

// checkResult classifies the outcome of a test. The reason is for the log and
// has no output of the agent or provider.
func checkResult(ctx context.Context, cfg config.Config, err error) (check.Result, string) {
	var (
		invalid *configError
		local   *localError
		call    *acpclient.CallError
		exit    *exec.ExitError
	)
	switch {
	case err == nil:
		return check.OK, "the model answered"
	case signInMissing(err), errors.Is(err, config.ErrNoKey):
		return check.SignInRejected, "the sign-in or API key is missing"
	case errors.Is(err, errCheckNoTool), errors.Is(err, config.ErrNoBinary):
		return check.ToolMissing, errCheckNoTool.Error()
	case errors.As(err, &invalid):
		return check.Failed, healthDetail(cfg, err)
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return check.Timeout, "the time limit was reached"
	case ctx.Err() != nil:
		return check.Failed, "stopped by a signal"
	case errors.As(err, &local):
		return check.Failed, healthDetail(cfg, err)
	case errors.Is(err, errCheckNoReply):
		return check.Failed, err.Error()
	case errors.As(err, &exit) && (exit.ExitCode() == 126 || exit.ExitCode() == 127):
		return check.ToolMissing, errCheckNoTool.Error() // or the interpreter of its script
	case !errors.As(err, &call):
		return check.Failed, "the agent exited, does not speak ACP or offers no model setting"
	}

	switch failureReason(err, "") {
	case drain.ReasonSignIn:
		return check.SignInRejected, "the provider rejected the sign-in or API key"
	case drain.ReasonProviderLimit:
		return check.LimitReached, "rate limit, used-up quota or overloaded provider"
	}
	setsModel := call.Method == "session/set_config_option" || call.Method == "session/set_model"
	noKind := call.Kind == "" || call.Kind == "unknown" || call.Kind == "server_error"
	switch {
	case call.Kind == "model_not_found", setsModel && call.Code == acpInvalidParams, noKind && modelText.MatchString(call.Message):
		return check.ModelNotFound, "the agent or provider refused the model"
	case noKind && unreachableText.MatchString(call.Message):
		return check.Unreachable, "the agent has no connection to the provider"
	case noKind && limitText.MatchString(call.Message):
		return check.LimitReached, "rate limit, used-up quota or overloaded provider"
	}
	kind := call.Kind
	if !errorKind.MatchString(kind) {
		kind = "unknown"
	}
	return check.Failed, fmt.Sprintf("the agent answered %s with error %d (kind %s)", call.Method, call.Code, kind)
}
