// SPDX-License-Identifier: Apache-2.0

// Package hook runs optional, bounded, strictly fail-open post-turn hooks
// (currently the prompt_done event consumed by allot-push).
package hook

import (
	"bytes"
	"context"
	"errors"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/Work-Fort/Adjutant/acp/internal/spawn"
)

// Turn status values exported to hooks via ADJUTANT_TURN_STATUS.
const (
	StatusOK        = "ok"
	StatusCancelled = "cancelled"
	StatusTimeout   = "timeout"
	StatusError     = "error"
)

// EventPromptDone is the ADJUTANT_HOOK_EVENT value for post-turn hooks.
const EventPromptDone = "prompt_done"

// DefaultTimeout bounds a hook when Config.Timeout is unset.
const DefaultTimeout = 15 * time.Second

// waitDelay bounds how long Wait blocks on stdio pipes still held by
// descendants after the process group has been killed.
const waitDelay = 2 * time.Second

// maxOutputBytes caps captured hook stdout/stderr kept for diagnostics.
const maxOutputBytes = 4096

// secretEnvKeys are stripped from the inherited environment so hooks never
// receive direct credentials; file-path based credentials (ALLOT_TOKEN_FILE,
// ADJUTANT_TLS_*, FLOW_*) are passed through unchanged.
var secretEnvKeys = map[string]struct{}{
	"ANTHROPIC_API_KEY":          {},
	"ADJUTANT_NATIVE_API_KEY":    {},
	"ADJUTANT_OPENAI_API_KEY":    {},
	"ADJUTANT_ANTHROPIC_API_KEY": {},
	"OPENAI_API_KEY":             {},
	"ADJUTANT_XAI_API_KEY":       {},
	"XAI_API_KEY":                {},
	"HIVE_TOKEN":                 {},
	"STARPORT_TOKEN":             {},
	"CLAUDE_CODE_OAUTH_TOKEN":    {},
	"GH_TOKEN":                   {},
	"GITHUB_TOKEN":               {},
	"COPILOT_GITHUB_TOKEN":       {},
	"XAI_API_KEY":                {},
	"GROK_CODE_XAI_API_KEY":      {},
	"GROK_DEPLOYMENT_KEY":        {},
	"GROK_EXTRA_AUTH_KEY":        {},
	"GROK_AUTH":                  {},
}

// managedEnvKeys are owned by Env: inherited copies are dropped so stale
// parent values (e.g. ADJUTANT_ACP_MODE in a native runner) never leak.
var managedEnvKeys = map[string]struct{}{
	"ADJUTANT_HOOK_EVENT":             {},
	"ADJUTANT_AGENT_NAME":             {},
	"ADJUTANT_AGENT_DISPLAY_NAME":     {},
	"ADJUTANT_AGENT_ID":               {},
	"ADJUTANT_RUNTIME":                {},
	"ADJUTANT_ACP_MODE":               {},
	"ADJUTANT_STATE_DIR":              {},
	"ADJUTANT_WORKSPACE":              {},
	"CLAUDE_CONFIG_DIR":               {},
	"COPILOT_HOME":                    {},
	"GROK_HOME":                       {},
	"ADJUTANT_GEMINI_DIR":             {},
	"ADJUTANT_ACCOUNT":                {},
	"ADJUTANT_MODEL":                  {},
	"ADJUTANT_PROVIDER":               {},
	"ADJUTANT_TURN_STATUS":            {},
	"ADJUTANT_TURN_DURATION_MS":       {},
	"ADJUTANT_OPENAI_MODEL":           {},
	"ADJUTANT_TURN_PROMPT_TOKENS":     {},
	"ADJUTANT_TURN_COMPLETION_TOKENS": {},
	"ADJUTANT_TURN_TOTAL_TOKENS":      {},
	// Only Meta.SingleRun sets the first. The second is Flow's proof to the
	// runner, which the hook must not take for the runner's own check.
	"ALLOT_SINGLE_RUN":               {},
	"FLOW_ISOLATED_TRANSCRIPT_STATE": {},
}

// Config controls whether and how the prompt_done hook runs.
type Config struct {
	// Hook is the resolved executable path; empty disables the hook.
	Hook string
	// Args are passed verbatim as argv (must never contain secrets).
	Args []string
	// Timeout bounds the hook; zero means DefaultTimeout.
	Timeout time.Duration
	// Workspace is the hook's working directory.
	Workspace string
}

// Usage carries per-turn accumulated LLM token usage (adjutant-native only).
type Usage struct {
	Model            string
	PromptTokens     int
	CompletionTokens int
	TotalTokens      int
}

// Meta describes the finished turn. Empty string fields are omitted.
type Meta struct {
	// AgentName is the agent slug/identity (ADJUTANT_AGENT_NAME); it is never
	// Hive's display name, which goes in AgentDisplayName
	// (ADJUTANT_AGENT_DISPLAY_NAME).
	AgentName        string
	AgentDisplayName string
	// AgentID is Hive's stable agent ID (ADJUTANT_AGENT_ID); empty when Hive
	// provided none, never a name in its place.
	AgentID         string
	Runtime         string
	ACPMode         string
	StateDir        string
	Workspace       string
	ClaudeConfigDir string
	GeminiDir       string
	CopilotHome     string
	GrokHome        string
	// Account, Provider and Model are the effective profile's (a worker's
	// dispatch profile, else Hive's or the env config's).
	Account  string
	Provider string
	Model    string
	// AllotAccount and AllotProvider are the effective profile's Allot
	// slugs (Hive `allot_account` / `allot_provider`). When set they are
	// exported as ALLOT_ACCOUNT / ALLOT_PROVIDER, replacing inherited
	// copies; when empty, inherited values pass through unchanged.
	AllotAccount  string
	AllotProvider string
	// SingleRun reports that every transcript in the agent's folders is from
	// this worker run (ALLOT_SINGLE_RUN=1); left out when false.
	SingleRun bool
	Status    string
	Duration  time.Duration
	Usage     *Usage
}

// Result reports what happened; callers may ignore it (the hook is fail-open).
type Result struct {
	Ran      bool
	TimedOut bool
	Err      error
}

// Env returns the structured, non-secret ADJUTANT_* variables for meta.
func Env(meta Meta) []string {
	env := []string{"ADJUTANT_HOOK_EVENT=" + EventPromptDone}
	add := func(k, v string) {
		if v != "" {
			env = append(env, k+"="+v)
		}
	}
	add("ADJUTANT_AGENT_NAME", meta.AgentName)
	add("ADJUTANT_AGENT_DISPLAY_NAME", meta.AgentDisplayName)
	add("ADJUTANT_AGENT_ID", meta.AgentID)
	add("ADJUTANT_RUNTIME", meta.Runtime)
	add("ADJUTANT_ACP_MODE", meta.ACPMode)
	add("ADJUTANT_STATE_DIR", meta.StateDir)
	add("ADJUTANT_WORKSPACE", meta.Workspace)
	add("CLAUDE_CONFIG_DIR", meta.ClaudeConfigDir)
	add("ADJUTANT_GEMINI_DIR", meta.GeminiDir)
	add("COPILOT_HOME", meta.CopilotHome)
	add("GROK_HOME", meta.GrokHome)
	add("ADJUTANT_ACCOUNT", meta.Account)
	add("ADJUTANT_PROVIDER", meta.Provider)
	add("ADJUTANT_MODEL", meta.Model)
	add("ALLOT_ACCOUNT", meta.AllotAccount)
	add("ALLOT_PROVIDER", meta.AllotProvider)
	if meta.SingleRun {
		add("ALLOT_SINGLE_RUN", "1")
	}
	status := meta.Status
	if status == "" {
		status = StatusOK
	}
	add("ADJUTANT_TURN_STATUS", status)
	add("ADJUTANT_TURN_DURATION_MS", strconv.FormatInt(meta.Duration.Milliseconds(), 10))
	if meta.Usage != nil {
		add("ADJUTANT_OPENAI_MODEL", meta.Usage.Model)
		add("ADJUTANT_TURN_PROMPT_TOKENS", strconv.Itoa(meta.Usage.PromptTokens))
		add("ADJUTANT_TURN_COMPLETION_TOKENS", strconv.Itoa(meta.Usage.CompletionTokens))
		add("ADJUTANT_TURN_TOTAL_TOKENS", strconv.Itoa(meta.Usage.TotalTokens))
	}
	return env
}

// RunPromptDone executes the configured prompt_done hook, if any. It never
// returns an error to abort the turn: failures, non-zero exits, and timeouts
// are logged concisely via logf and reported in Result only.
//
// The hook runs detached from ctx cancellation (so final-turn usage still
// flushes during graceful SIGTERM shutdown) but is always bounded by
// cfg.Timeout. It runs in its own process group, which is SIGKILLed as a whole
// on timeout so grandchildren cannot linger.
func RunPromptDone(ctx context.Context, cfg Config, meta Meta, logf func(string, ...any)) Result {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	if strings.TrimSpace(cfg.Hook) == "" {
		return Result{}
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	if ctx == nil {
		ctx = context.Background()
	}
	hookCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
	defer cancel()

	// inheritedEnv is the hook's own allowlist; spawn.Tool still keeps the
	// trace capability and the runner's session bus out.
	cmd := spawn.Tool(hookCtx, cfg.Hook, cfg.Args, spawn.Options{
		Dir:     cfg.Workspace,
		Environ: append(inheritedEnv(meta), Env(meta)...),
	})
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	cmd.WaitDelay = waitDelay
	out := &limitedBuffer{max: maxOutputBytes}
	cmd.Stdout = out
	cmd.Stderr = out

	err := cmd.Run()
	// Reap any descendants left in the group even on a clean exit.
	if cmd.Process != nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	res := Result{Ran: true, Err: err}
	switch {
	case err == nil:
		return res
	case errors.Is(hookCtx.Err(), context.DeadlineExceeded):
		res.TimedOut = true
		logf("prompt_done hook %q timed out after %s (killed process group; continuing)", cfg.Hook, timeout)
	default:
		logf("prompt_done hook %q failed (continuing): %v%s", cfg.Hook, err, lastLine(out.String()))
	}
	return res
}

// inheritedEnv returns the parent environment without secrets and managed
// keys. ALLOT_ACCOUNT / ALLOT_PROVIDER are dropped only when meta sets them, so
// the effective profile overrides a stale inherited value (appearing once)
// while env-only runners keep passing theirs through.
func inheritedEnv(meta Meta) []string {
	src := os.Environ()
	out := make([]string, 0, len(src))
	for _, kv := range src {
		k, _, _ := strings.Cut(kv, "=")
		if _, secret := secretEnvKeys[k]; secret {
			continue
		}
		if _, managed := managedEnvKeys[k]; managed {
			continue
		}
		if (k == "ALLOT_ACCOUNT" && meta.AllotAccount != "") || (k == "ALLOT_PROVIDER" && meta.AllotProvider != "") {
			continue
		}
		out = append(out, kv)
	}
	return out
}

func lastLine(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	if i := strings.LastIndexByte(s, '\n'); i >= 0 {
		s = s[i+1:]
	}
	if len(s) > 200 {
		s = s[:200] + "..."
	}
	return ": " + s
}

type limitedBuffer struct {
	buf bytes.Buffer
	max int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if room := b.max - b.buf.Len(); room > 0 {
		if len(p) > room {
			b.buf.Write(p[:room])
		} else {
			b.buf.Write(p)
		}
	}
	return len(p), nil
}

func (b *limitedBuffer) String() string { return b.buf.String() }
