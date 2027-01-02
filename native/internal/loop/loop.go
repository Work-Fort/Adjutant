// SPDX-License-Identifier: Apache-2.0

package loop

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/Work-Fort/Adjutant/native/internal/config"
	"github.com/Work-Fort/Adjutant/native/internal/guard"
	"github.com/Work-Fort/Adjutant/native/internal/llm"
	"github.com/Work-Fort/Adjutant/native/internal/shell"
)

const (
	compactedToolPlaceholder = "result shown after the summary"
	compactPrompt            = "Context is nearing capacity. Summarize the conversation so far by calling `record_summary` with a concise handoff covering: active task, key decisions, modified files, command results, and exact next steps."
	handoffSummaryPrompt     = "You are about to be restarted and will lose this conversation. Summarize it for your next session by calling `record_summary` with a concise handoff covering: active task, key decisions, modified files, uncommitted work, command results, and exact next steps. Never include secrets."
	compactRetryShorter      = "COMPACT_RETRY_SHORTER: Your previous summary exceeded the maximum byte limit. Return a strictly shorter `record_summary` under %d bytes preserving only essential facts and next steps."
	compactSummaryOmitted    = "\n\n[... summary truncated: middle omitted to fit the byte limit ...]\n\n"
	compactToolOmitted       = "\n\n[... tool output truncated for compaction: middle omitted ...]\n\n"
	// compactRecentToolMaxBytes bounds each uninterpreted tool result kept in the
	// compaction input; compactRecentToolsTotalBytes bounds all of them together.
	compactRecentToolMaxBytes    = 8192
	compactRecentToolsTotalBytes = 16384
	compactSummaryTooLong        = "error: summary exceeded the %d-byte limit and was not recorded; a shorter summary is required."
)

// Completer executes a Chat Completions request.
type Completer interface {
	Complete(ctx context.Context, req llm.ChatRequest) (llm.ChatResponse, error)
}

// ServerCompactor is a Completer that can compact the history on the
// provider's side (llm.ChatRequest.ServerCompactTrigger), such as the
// Anthropic Messages API. ServerCompaction reports whether it can for model;
// it may turn false once the provider rejected it, and the loop then
// compacts the history itself again.
type ServerCompactor interface {
	ServerCompaction(model string) bool
}

// BashExecutor runs a shell command inside the workspace and returns formatted output.
type BashExecutor func(ctx context.Context, command string) string

// ToolBackend runs the bash and view_image tools somewhere else than beside the
// runner.
type ToolBackend interface {
	// Bash is a BashExecutor.
	Bash(ctx context.Context, command string) string
	// ReadFile reads the regular file at path, absolute or relative to the
	// workspace. It returns at most max+1 bytes, and nothing but an error if it
	// did not get all of them.
	ReadFile(ctx context.Context, path string, max int64) ([]byte, error)
}

// SetToolBackend runs the tools on b instead of beside the runner. Call it
// before the first turn.
func (r *Runner) SetToolBackend(b ToolBackend) {
	r.execBash, r.defaultBash = b.Bash, false
	r.readFile = b.ReadFile
}

// LocalBash is the bash tool beside the runner, with extraEnv.
func LocalBash(cfg config.Config, extraEnv []string) BashExecutor {
	return defaultBashExecutor(cfg.Workspace, cfg.BashTimeout, cfg.BashMaxOutputBytes, extraEnv)
}

// Runner maintains conversation history and executes the Bash-first agent loop.
type Runner struct {
	client           Completer
	model            string
	cfg              config.Config
	execBash         BashExecutor
	defaultBash      bool          // execBash is defaultBashExecutor, rebuilt by Reconfigure
	readFile         fileReader    // of view_image; nil: beside the runner
	registry         *ToolRegistry // the tools advertised and dispatched; never shared with another Runner
	history          []llm.Message
	lastPromptTokens int
	unseen           int           // trailing user messages of this turn that no completion answered
	active           []activeInput // this burst's explicitly supplied inputs (fresh input, steers) no completion answered yet
	revocations      int           // revocations that discarded the history
	abortOnRevoke    bool          // a revocation during this burst ends it with ErrAuthorizationRevoked
	measured         measuredPrompt
	turnUsage        llm.Usage
	authRefresher    AuthorizationRefresher
	preDispatchAuth  bool          // verify the authorization at burst start and before each tool call
	authFreshWindow  time.Duration // how long a refresh counts for preDispatchAuth
	authFreshUntil   time.Time     // end of that window for the last refresh; zero if it failed
	authUnused       bool          // refreshed since the last burst, which the next burst start may use
	authInvalidated  atomic.Bool   // set by InvalidateAuthorization, on any goroutine
	now              func() time.Time
	steerFn          func() string
	noticeFn         func(int) string
	holdFn           func(command string) string
	handoffSave      func(ctx context.Context, content string) string // set during an authorized handoff turn
	acceptedFn       func()
	progressFn       func()
	responseFn       func(llm.ChatResponse)
	workerLog        func(string, ...any)
	observer         Observer
	toolInterceptor  ToolInterceptor
}

// ToolInterceptor sees every tool call of a turn before it is dispatched. When
// intercepted is true, output is the result and the tool does not run: no
// file is read and no command starts. Offline replays use it; production
// runners never set one.
type ToolInterceptor func(ctx context.Context, name, rawArgs string) (output string, intercepted bool)

// SetToolInterceptor registers fn; nil removes it.
func (r *Runner) SetToolInterceptor(fn ToolInterceptor) {
	r.toolInterceptor = fn
}

// EvictNotice removes text, appended with a blank line to user messages (as
// by SetNoticeFunc), from the history again, so that a transient reminder
// does not reach later turns or a compaction summary. It returns how many
// messages changed.
func (r *Runner) EvictNotice(text string) int {
	if text == "" {
		return 0
	}
	// Copy first: earlier requests may still share the old backing array.
	r.history = slices.Clone(r.history)
	n := 0
	for i := range r.history {
		m := &r.history[i]
		if m.Role != "user" {
			continue
		}
		if trimmed, ok := strings.CutSuffix(m.Content, "\n\n"+text); ok {
			m.Content = trimmed
			n++
		} else if m.Content == text {
			m.Content = ""
			n++
		}
	}
	if n > 0 {
		r.resetPromptUsage()
	}
	return n
}

// Observer is told what the agent does. Its functions run on the goroutine of
// the turn.
type Observer interface {
	// Text is the text of one response.
	Text(text string)
	// ToolCalled comes before each tool call.
	ToolCalled()
	// CommandStarted and CommandEnded are for the bash tool. result is what the
	// model gets, starting with "exit_code: N" if the command ran.
	CommandStarted(command string)
	CommandEnded(result string)
}

// SetObserver registers o; nil removes it.
func (r *Runner) SetObserver(o Observer) {
	r.observer = o
}

// SetSystemPromptRefresher registers fn as an AuthorizationRefresher that
// never reports a revocation: see SetAuthorizationRefresher. nil removes it.
func (r *Runner) SetSystemPromptRefresher(fn func(ctx context.Context) (string, error)) {
	if fn == nil {
		r.SetAuthorizationRefresher(nil)
		return
	}
	r.SetAuthorizationRefresher(func(ctx context.Context) (Authorization, error) {
		prompt, err := fn(ctx)
		return Authorization{SystemPrompt: prompt}, err
	})
}

// Authorization is the result of refreshing what the agent may see before the
// runner builds a compaction or handoff request from its history.
type Authorization struct {
	// SystemPrompt is the freshly authorized system prompt. Empty keeps the
	// current one (only allowed without a revocation).
	SystemPrompt string
	// Revoked says that context loaded earlier in this session (a document,
	// a memory level, the agent's access) is no longer authorized. The
	// history may then hold revoked material and is never replayed or
	// summarized again.
	Revoked bool
	// Tools, if not nil, replaces the tools of the runner, which copies it: a
	// tool that is not in it is no longer advertised and cannot run, not even
	// for a call that the model made before. nil keeps the current tools. A
	// lost tool alone keeps the history; set Revoked if its earlier results
	// must go, too.
	Tools *ToolRegistry
}

// AuthorizationRefresher refreshes the agent's authorization. An error means
// it could not be verified: the runner then sends nothing built from its
// history (fail closed) and keeps the history unchanged.
type AuthorizationRefresher func(ctx context.Context) (Authorization, error)

// ErrAuthorizationRevoked is returned by SummarizeForHandoff and by a burst
// that must not go on when context loaded earlier was revoked: the
// conversation was discarded, not summarized, and no further tool ran.
var ErrAuthorizationRevoked = errors.New("authorization revoked: the conversation was discarded")

// ErrAuthorizationUnverified wraps an AuthorizationRefresher error: nothing
// built from the history was sent and no tool ran. The history is unchanged,
// except that a burst stopped before a tool call answers the calls that did
// not run (see SetPreDispatchAuthorization).
var ErrAuthorizationUnverified = errors.New("authorization could not be verified")

// revokedNotice replaces the discarded conversation after a revocation. It is
// written by the runner and holds nothing from the old history.
const revokedNotice = "[adjutant] The earlier conversation was discarded because access to some of the context it used was revoked. Continue from the current instructions only."

// notDispatched answers a tool call that the pre-dispatch fence stopped.
const notDispatched = "error: not executed: authorization could not be verified"

// SetAuthorizationRefresher registers fn, run before every compaction and
// handoff summary (and by RefreshAuthorization), so that no request built from
// the history carries a stale or revoked system prompt. nil removes it.
func (r *Runner) SetAuthorizationRefresher(fn AuthorizationRefresher) {
	r.authRefresher = fn
	r.authFreshUntil = time.Time{} // what another refresher said does not count
}

// AuthorizationRefresher returns the registered refresher (nil if none), for
// callers that suspend it around a compaction they refreshed for themselves.
func (r *Runner) AuthorizationRefresher() AuthorizationRefresher {
	return r.authRefresher
}

// defaultAuthFreshWindow is how long a refreshed authorization lets tools run
// without another refresh, unless InvalidateAuthorization is called.
const defaultAuthFreshWindow = 30 * time.Second

// maxAuthRefreshes bounds the refreshes of one check when the authorization is
// invalidated again during each of them.
const maxAuthRefreshes = 3

// SetPreDispatchAuthorization makes the runner verify the authorization at the
// start of a burst and before each of its tool calls (on for
// NewSharedHostRunner, off for NewRunner). A burst start refreshes it, unless
// the caller did so since the last burst. A tool call refreshes it only after
// InvalidateAuthorization or when the last refresh is older than the window of
// SetAuthorizationFreshWindow. The burst goes on only if that succeeds without
// a revocation:
//   - A revocation discards the history and ends the burst with
//     ErrAuthorizationRevoked.
//   - An error, or no AuthorizationRefresher at all, ends the burst with
//     ErrAuthorizationUnverified. The history is kept, and the calls that did
//     not run are answered as such.
//
// A burst that ends at its start has sent nothing, and its input is not in the
// history.
func (r *Runner) SetPreDispatchAuthorization(on bool) {
	r.preDispatchAuth = on
}

// SetAuthorizationFreshWindow sets how long a refreshed authorization counts
// for SetPreDispatchAuthorization (30 seconds by default). With d <= 0 every
// tool call refreshes it.
func (r *Runner) SetAuthorizationFreshWindow(d time.Duration) {
	r.authFreshWindow = d
	r.authFreshUntil = time.Time{}
}

// InvalidateAuthorization marks the authorization as stale, so that the next
// check of SetPreDispatchAuthorization refreshes it. Unlike the other methods
// it may be called on any goroutine, also during a burst.
func (r *Runner) InvalidateAuthorization() {
	r.authInvalidated.Store(true)
}

// RefreshAuthorization runs the AuthorizationRefresher (if any) and applies
// its result: Tools replaces the tools; an updated system prompt replaces
// history[0]; a revocation
// discards the whole history but the system prompt and an active trailing
// user message, without any model call. It returns whether a revocation
// discarded the history. On error the history is unchanged and the caller
// must not send anything built from it.
func (r *Runner) RefreshAuthorization(ctx context.Context) (revoked bool, err error) {
	if r.authRefresher == nil {
		return false, nil
	}
	// Cleared first: an invalidation during the refresh may be about something
	// the refresh did not see, so it has to survive it. The window also starts
	// here. Until the refresh succeeded the authorization is stale.
	r.authInvalidated.Store(false)
	r.authFreshUntil, r.authUnused = time.Time{}, false
	freshUntil := r.now().Add(r.authFreshWindow)
	auth, err := r.authRefresher(ctx)
	if err != nil {
		return false, fmt.Errorf("%w: %w", ErrAuthorizationUnverified, err)
	}
	prompt := strings.TrimSpace(auth.SystemPrompt) != ""
	if auth.Revoked {
		if !prompt {
			return false, errors.New("authorization refresh: revocation without a fresh system prompt")
		}
		r.setTools(auth.Tools)
		r.discardHistory(auth.SystemPrompt)
		r.authFreshUntil, r.authUnused = freshUntil, true
		return true, nil
	}
	r.setTools(auth.Tools)
	r.authFreshUntil, r.authUnused = freshUntil, true
	if prompt && r.history[0].Content != auth.SystemPrompt {
		// Copy first: earlier requests may still share the old backing array.
		r.history = slices.Clone(r.history)
		r.history[0] = llm.Message{Role: "system", Content: auth.SystemPrompt}
		r.resetPromptUsage()
	}
	return false, nil
}

// activeInput is an input of the burst under way that no completion answered
// yet: content is its message in the history, raw the part of it that was
// explicitly supplied as fresh input ("" if none can be separated).
type activeInput struct{ content, raw string }

// discardHistory rebuilds the history from prompt after a revocation. Only
// the raw fresh inputs of the burst under way (its explicitly supplied fresh
// input and mid-turn steers that no completion answered yet) are kept; never
// a summary, a notice, context the caller prepended to the burst, or the
// input of an answered or abandoned turn.
func (r *Runner) discardHistory(prompt string) {
	history := []llm.Message{
		{Role: "system", Content: prompt},
		{Role: "user", Content: revokedNotice},
	}
	unseen := 0
	for _, m := range r.history[max(1, len(r.history)-r.unseen):] {
		if m.Role != "user" {
			continue
		}
		i := slices.IndexFunc(r.active, func(a activeInput) bool { return a.content == m.Content })
		if i >= 0 && strings.TrimSpace(r.active[i].raw) != "" {
			// Only the raw input is kept, never what the runner or the
			// caller added to it (notices, recent context, resume text).
			history = append(history, llm.Message{Role: "user", Content: r.active[i].raw})
			unseen++
		}
	}
	r.history = history
	r.unseen = unseen
	if unseen == 0 {
		r.active = nil
	}
	r.revocations++
	r.lastPromptTokens = 0
	r.workerEvent("authorization_revoked")
	r.resetPromptUsage()
}

// SetSteerFunc registers a callback polled between tool steps (and before returning
// from a turn) to inject urgent mid-turn user messages directly into conversation history.
func (r *Runner) SetSteerFunc(fn func() string) {
	r.steerFn = fn
}

// SetNoticeFunc registers a callback polled with the number of completed
// iterations before each iteration of a burst. Its text is appended to the
// initial prompt or added as a new user message between iterations.
func (r *Runner) SetNoticeFunc(fn func(int) string) {
	r.noticeFn = fn
}

// SetHoldFunc registers a callback asked before every bash command that the
// guardrail allows. A text it returns refuses the command and is its result,
// such as a worker's hand-in held for Sharkfin messages.
// SetHandoffSaver makes the save_handoff tool work: fn stores the agent's
// note runner-side (the writer proof never reaches a tool process) and returns
// the tool result. nil (the default) makes the tool refuse. Set it only for an
// authorized handoff turn.
func (r *Runner) SetHandoffSaver(fn func(ctx context.Context, content string) string) {
	r.handoffSave = fn
}

func (r *Runner) SetHoldFunc(fn func(command string) string) {
	r.holdFn = fn
}

func (r *Runner) notice(completed int) string {
	if r.noticeFn == nil {
		return ""
	}
	return strings.TrimSpace(r.noticeFn(completed))
}

// SetAcceptedFunc registers a callback run after every successful turn
// completion: the model has now seen the burst and all steers injected so far.
func (r *Runner) SetAcceptedFunc(fn func()) {
	r.acceptedFn = fn
}

// SetProgressFunc registers a callback run before every model request and tool
// call, each of which has its own time limit.
func (r *Runner) SetProgressFunc(fn func()) {
	r.progressFn = fn
}

func (r *Runner) progress() {
	if r.progressFn != nil {
		r.progressFn()
	}
}

// SetResponseFunc registers a callback run for every model response, also for
// compaction and handoff summaries, and for a failed one that reports usage or a plan limit.
func (r *Runner) SetResponseFunc(fn func(llm.ChatResponse)) {
	r.responseFn = fn
}

func (r *Runner) completeOnce(ctx context.Context, summary bool, req llm.ChatRequest) (llm.ChatResponse, error) {
	r.progress()
	ctx = r.observeAttempts(ctx, summary)
	resp, err := r.client.Complete(ctx, req)
	r.logUsage(summary, resp.Usage)
	r.turnUsage.Add(resp.Usage)
	if r.responseFn != nil && (err == nil || resp.Usage.Reported || resp.PlanLimit != nil) {
		r.responseFn(resp)
	}
	return resp, err
}

func (r *Runner) appendPendingSteer() bool {
	if r.steerFn == nil {
		return false
	}
	steer := strings.TrimSpace(r.steerFn())
	if steer == "" {
		return false
	}
	r.history = append(r.history, llm.Message{
		Role:    "user",
		Content: "[Mid-turn redirect from user; adjust your next step immediately while preserving context]\n\n" + steer,
	})
	r.unseen++
	content := r.history[len(r.history)-1].Content
	r.active = append(r.active, activeInput{content: content, raw: content})
	return true
}

// NewRunner constructs a standalone Runner with the local tools (bash,
// view_image, save_handoff and record_summary), the given system prompt and
// optional extra env for bash.
func NewRunner(client Completer, model, systemPrompt string, cfg config.Config, bashEnv []string, customBash BashExecutor) *Runner {
	defaultBash := customBash == nil
	if defaultBash {
		customBash = defaultBashExecutor(cfg.Workspace, cfg.BashTimeout, cfg.BashMaxOutputBytes, bashEnv)
	}
	return &Runner{
		client:      client,
		model:       model,
		cfg:         cfg,
		execBash:    customBash,
		defaultBash: defaultBash,
		registry:    localTools(),

		authFreshWindow: defaultAuthFreshWindow,
		now:             time.Now,

		history: []llm.Message{
			{Role: "system", Content: systemPrompt},
		},
	}
}

// NewSharedHostRunner constructs a Runner for a process that hosts sessions of
// several Forts. It has only the tools in registry, which is copied (nil means
// NewToolRegistry), so no bash or view_image. It asks authorize at the start of
// a burst and before a tool call when the answer is no longer fresh; see
// SetPreDispatchAuthorization. A nil authorize fails every burst until
// SetAuthorizationRefresher sets one.
func NewSharedHostRunner(client Completer, model, systemPrompt string, cfg config.Config, registry *ToolRegistry, authorize AuthorizationRefresher) *Runner {
	if registry == nil {
		registry = NewToolRegistry()
	}
	return &Runner{
		client:          client,
		model:           model,
		cfg:             cfg,
		registry:        registry.clone(),
		authRefresher:   authorize,
		preDispatchAuth: true,
		authFreshWindow: defaultAuthFreshWindow,
		now:             time.Now,
		history: []llm.Message{
			{Role: "system", Content: systemPrompt},
		},
	}
}

// Reconfigure switches the runner to another client, model and config between
// turns, for example after a new Hive profile. The conversation is kept; token
// measurements of the old model are dropped, so the next compaction check
// estimates. With a non-nil bashEnv, the default bash tool gets that
// environment.
func (r *Runner) Reconfigure(client Completer, model string, cfg config.Config, bashEnv []string) {
	r.client = client
	r.model = model
	r.cfg = cfg
	r.resetPromptUsage()
	if r.defaultBash && bashEnv != nil {
		r.execBash = defaultBashExecutor(cfg.Workspace, cfg.BashTimeout, cfg.BashMaxOutputBytes, bashEnv)
	}
}

// SetBashEnv gives the default bash tool another environment between turns,
// keeping client, model, config and token measurements. It does nothing with
// a custom bash executor.
func (r *Runner) SetBashEnv(bashEnv []string) {
	if r.defaultBash {
		r.execBash = defaultBashExecutor(r.cfg.Workspace, r.cfg.BashTimeout, r.cfg.BashMaxOutputBytes, bashEnv)
	}
}

// LastTurnUsage returns LLM token usage accumulated across every completion
// (tool steps and compaction) of the most recent HandleBurst call, including
// partial usage when the burst ended in an error.
func (r *Runner) LastTurnUsage() llm.Usage {
	return r.turnUsage
}

// History returns a shallow copy of the current conversation history.
func (r *Runner) History() []llm.Message {
	out := make([]llm.Message, len(r.history))
	copy(out, r.history)
	return out
}

// TurnLimitError means the burst used its last iteration without finishing.
type TurnLimitError struct{ Limit int }

func (e *TurnLimitError) Error() string {
	return fmt.Sprintf("exceeded max turns (%d) handling burst", e.Limit)
}

// HandleBurst appends an incoming message burst and runs tool turns until
// completion. The whole burst text counts as fresh input: after a revocation
// it is kept (without the runner's notices).
func (r *Runner) HandleBurst(ctx context.Context, burstText string) (string, error) {
	return r.HandleBurstWithRawInput(ctx, burstText, burstText)
}

// HandleBurstWithRawInput is HandleBurst for a burst text that wraps the
// explicitly supplied fresh input rawFreshInput in context of the caller's
// (recent messages, notices, resume instructions). When a compaction during
// the burst finds that context loaded earlier was revoked, only rawFreshInput
// (and raw mid-turn steers) survive. With an empty rawFreshInput nothing can
// be separated: the burst's inputs are withdrawn and it ends with
// ErrAuthorizationRevoked before any further request.
func (r *Runner) HandleBurstWithRawInput(ctx context.Context, burstText, rawFreshInput string) (string, error) {
	r.turnUsage = llm.Usage{}
	if strings.TrimSpace(burstText) == "" {
		return "", nil
	}
	if r.preDispatchAuth {
		// Before the input is added: a burst that fails here leaves nothing
		// of it in the history, nor anything for Withdraw to remove.
		r.unseen, r.active = 0, nil
		defer func() { r.authUnused = false }()
		if !r.authUnused || !r.authorizationFresh() {
			if err := r.verifyAuthorization(ctx); err != nil {
				return "", fmt.Errorf("burst start: %w", err)
			}
		}
	}
	// The fresh input is recorded before the turn-zero notice is appended.
	rawFreshInput = strings.TrimSpace(rawFreshInput)
	if text := r.notice(0); text != "" {
		burstText += "\n\n" + text
	}
	r.history = append(r.history, llm.Message{
		Role:    "user",
		Content: burstText,
	})
	r.unseen = 1
	r.active = []activeInput{{content: burstText, raw: rawFreshInput}}
	defer func() { r.active = nil }()
	revocations := r.revocations
	abortOnRevoke := r.abortOnRevoke || rawFreshInput == ""
	// aborted ends the burst when a compaction during it discarded the
	// history and the caller asked for that (HandleBurstAbortingOnRevocation)
	// or the burst has no separable fresh input: its inputs are withdrawn
	// too, and no further request is made.
	aborted := func() bool {
		if !abortOnRevoke || r.revocations == revocations {
			return false
		}
		r.Withdraw()
		return true
	}

	// send builds and sends the next turn request. A request that may ask
	// the provider to compact the history is only built after authorization
	// (and the system prompt) was refreshed: a failed refresh sends nothing
	// and leaves the history as it is, and a revocation rebuilds it from the
	// fresh system prompt and the raw fresh input first.
	prepare := func() error {
		if _, err := r.RefreshAuthorization(ctx); err != nil {
			return fmt.Errorf("server compaction: %w", err)
		}
		if aborted() {
			return ErrAuthorizationRevoked
		}
		return nil
	}
	// rebuild refreshes and builds the turn request again, for a resend of
	// a request that may compact the history on the server.
	rebuild := func() (llm.ChatRequest, error) {
		if err := prepare(); err != nil {
			return llm.ChatRequest{}, err
		}
		return r.turnRequest(), nil
	}
	send := func() (llm.ChatResponse, error) {
		if r.serverCompactTrigger() > 0 {
			if err := prepare(); err != nil {
				return llm.ChatResponse{}, err
			}
		}
		return r.complete(ctx, false, rebuild, r.turnRequest())
	}

	for turn := 0; r.cfg.MaxTurns <= 0 || turn < r.cfg.MaxTurns; turn++ {
		if turn > 0 {
			r.appendPendingSteer()
			if text := r.notice(turn); text != "" {
				r.history = append(r.history, llm.Message{Role: "user", Content: text})
				r.unseen++
			}
		}
		if r.shouldCompact() && r.serverCompactTrigger() == 0 {
			// Fail closed: when authorization cannot be verified the burst
			// stops here, before any further request (summary or turn) is
			// built from the history under an unverified system prompt.
			if err := r.Compact(ctx); err != nil {
				return "", fmt.Errorf("proactive compaction: %w", err)
			}
			if aborted() {
				return "", ErrAuthorizationRevoked
			}
		}

		resp, err := send()
		// Resends of a request that may compact on the server happen here,
		// each one after a fresh authorization refresh and a rebuild: at
		// most one downgrade without server compaction and maxControlRetries
		// after the provider rejected a thinking / effort control.
		downgraded := false
		for controlRetries := 0; err != nil; {
			if errors.Is(err, llm.ErrServerCompactionUnsupported) && !downgraded {
				// The client remembers it for the model; the request is
				// rebuilt without it, after compacting the history ourselves
				// when it is over the threshold.
				downgraded = true
				r.workerEvent("server_compaction_unsupported")
				if r.shouldCompact() {
					err = r.Compact(ctx)
				} else {
					_, err = r.RefreshAuthorization(ctx)
				}
				if err != nil {
					return "", fmt.Errorf("server compaction downgrade: %w", err)
				}
				if aborted() {
					return "", ErrAuthorizationRevoked
				}
			} else if errors.Is(err, llm.ErrCapabilityDowngrade) && controlRetries < maxControlRetries {
				controlRetries++
				r.workerEvent("capability_retry")
			} else {
				break
			}
			resp, err = send()
		}
		if errors.Is(err, llm.ErrContextOverflow) && len(r.history) > 2 {
			if compErr := r.compact(ctx, true); compErr != nil {
				return "", fmt.Errorf("overflow compaction: %w (original: %v)", compErr, err)
			}
			if aborted() {
				return "", ErrAuthorizationRevoked
			}
			r.workerEvent("overflow_retry")
			resp, err = send()
		}
		if err != nil {
			return "", err
		}
		r.unseen = 0
		r.active = nil
		if r.acceptedFn != nil {
			r.acceptedFn()
		}

		if resp.Compacted && len(r.history) > 0 {
			// The provider summarized everything before this response into
			// the compaction block it carries and ignores those messages from
			// now on: only the system prompt is kept ahead of it.
			r.history = r.history[:1]
			r.unseen = 0
			r.resetPromptUsage()
			r.workerEvent("server_compaction")
		}
		// The context size is that of the reply, not the billed prompt (which
		// also counts a server-side compaction step).
		contextPrompt := resp.ContextPromptTokens
		if contextPrompt == 0 {
			contextPrompt = resp.Usage.PromptTokens
		}
		if contextPrompt > 0 {
			r.lastPromptTokens = contextPrompt
		}

		assistantMsg := resp.Message
		if assistantMsg.Role == "" {
			assistantMsg.Role = "assistant"
		}
		r.history = append(r.history, assistantMsg)
		contextCompletion := resp.ContextCompletionTokens
		if contextCompletion == 0 {
			contextCompletion = resp.Usage.CompletionTokens
		}
		if contextPrompt > 0 {
			r.measured = measuredPrompt{tokens: contextPrompt + contextCompletion, messages: len(r.history)}
		}

		if r.observer != nil {
			r.observer.Text(assistantMsg.Content)
		}
		if len(assistantMsg.ToolCalls) == 0 {
			if r.appendPendingSteer() {
				continue
			}
			return assistantMsg.Content, nil
		}

		for i, tc := range assistantMsg.ToolCalls {
			r.progress()
			if err := r.authorizeDispatch(ctx); err != nil {
				if errors.Is(err, ErrAuthorizationUnverified) {
					// The history is kept: answer the calls that did not
					// run, or the provider would reject a later request.
					for _, skipped := range assistantMsg.ToolCalls[i:] {
						r.history = append(r.history, llm.Message{Role: "tool", ToolCallID: skipped.ID, Content: notDispatched})
					}
				}
				return "", err
			}
			if r.observer != nil {
				r.observer.ToolCalled()
			}
			trace, tracing := r.observer.(interface {
				ToolStart(name, arguments string)
				ToolEnd(output string)
			})
			if tracing {
				trace.ToolStart(tc.Function.Name, tc.Function.Arguments)
			}
			result := r.runToolCall(ctx, tc)
			if tracing {
				trace.ToolEnd(result.Content)
			}
			result.Role, result.ToolCallID = "tool", tc.ID
			r.history = append(r.history, result)
		}
	}

	return "", &TurnLimitError{Limit: r.cfg.MaxTurns}
}

// maxControlRetries bounds the resends after the provider rejected a thinking
// or effort control on a request that may compact on the server (each 400
// names one control).
const maxControlRetries = 2

// completeTurn sends the next turn request once (no rebuild on a resend).
func (r *Runner) completeTurn(ctx context.Context) (llm.ChatResponse, error) {
	return r.complete(ctx, false, nil, r.turnRequest())
}

// turnRequest is the next turn request, built from the history now.
func (r *Runner) turnRequest() llm.ChatRequest {
	maxOut := r.turnOutputLimit()
	return llm.ChatRequest{
		Model:                 r.model,
		Messages:              r.history,
		Tools:                 r.registry.tools,
		ToolChoice:            "auto",
		ReasoningBudgetTokens: reasoningBudgetWithin(r.cfg.ReasoningBudgetTokens, maxOut),
		ReasoningEffort:       r.cfg.ReasoningEffort,
		MaxOutputTokens:       maxOut,
		ServerCompactTrigger:  r.serverCompactTrigger(),
	}
}

// serverCompactTrigger is the input size at which the provider is asked to
// compact the history (the same context_window x compact_threshold at which
// the loop compacts it itself), or 0 when the provider cannot compact for this
// model or the size is below what it accepts.
func (r *Runner) serverCompactTrigger() int {
	sc, ok := r.client.(ServerCompactor)
	if !ok || !sc.ServerCompaction(r.model) {
		return 0
	}
	trigger := int(float64(r.cfg.ContextWindow) * r.cfg.CompactThreshold)
	if trigger < llm.MinServerCompactTrigger {
		return 0
	}
	return trigger
}

// runToolCall returns a message with the content of the result. The session's
// registry is the only way to a tool: a name that is not in it, also one of a
// built-in tool, is answered with an error and nothing runs.
func (r *Runner) runToolCall(ctx context.Context, tc llm.ToolCall) llm.Message {
	if r.toolInterceptor != nil {
		if out, ok := r.toolInterceptor(ctx, tc.Function.Name, tc.Function.Arguments); ok {
			return llm.Message{Content: out}
		}
	}
	run, ok := r.registry.handlers[tc.Function.Name]
	if !ok {
		return llm.Message{Content: fmt.Sprintf("error: unknown tool %q", tc.Function.Name)}
	}
	return run(r, ctx, tc.Function.Arguments)
}

// authorizeDispatch is the pre-dispatch fence: with SetPreDispatchAuthorization
// it returns an error unless the next tool call may run, and refreshes the
// authorization for that if it is no longer fresh. A revocation has then
// discarded the history.
func (r *Runner) authorizeDispatch(ctx context.Context) error {
	if !r.preDispatchAuth || r.authorizationFresh() {
		return nil
	}
	if err := r.verifyAuthorization(ctx); err != nil {
		return fmt.Errorf("tool dispatch: %w", err)
	}
	return nil
}

// authorizationFresh reports whether the last refresh still counts.
func (r *Runner) authorizationFresh() bool {
	return r.authRefresher != nil && !r.authInvalidated.Load() && r.now().Before(r.authFreshUntil)
}

// verifyAuthorization refreshes the authorization, again if it was invalidated
// meanwhile. Its error is always an ErrAuthorizationRevoked (the history was
// discarded) or an ErrAuthorizationUnverified.
func (r *Runner) verifyAuthorization(ctx context.Context) error {
	if r.authRefresher == nil {
		return fmt.Errorf("%w: no authorization refresher", ErrAuthorizationUnverified)
	}
	for range maxAuthRefreshes {
		revoked, err := r.RefreshAuthorization(ctx)
		switch {
		case errors.Is(err, ErrAuthorizationUnverified):
			return err
		case err != nil: // an unusable result, such as a revocation without a prompt
			return fmt.Errorf("%w: %w", ErrAuthorizationUnverified, err)
		case revoked:
			return ErrAuthorizationRevoked
		case !r.authInvalidated.Load():
			return nil
		}
	}
	return fmt.Errorf("%w: invalidated during every refresh", ErrAuthorizationUnverified)
}

// runBash returns the result of the bash tool.
func (r *Runner) runBash(ctx context.Context, arguments string) (result string) {
	var args struct {
		Command string `json:"command"`
	}
	err := json.Unmarshal([]byte(arguments), &args)
	if r.observer != nil {
		r.observer.CommandStarted(args.Command)
		defer func() { r.observer.CommandEnded(result) }()
	}
	if err != nil {
		return fmt.Sprintf("error: invalid bash arguments: %v", err)
	}
	if strings.TrimSpace(args.Command) == "" {
		return "error: command must not be empty"
	}
	if err := guard.CheckBashCommand(args.Command); err != nil {
		return "error: blocked by Adjutant bash guardrail: " + err.Error()
	}
	if r.holdFn != nil {
		if text := r.holdFn(args.Command); text != "" {
			return text
		}
	}
	return r.execBash(ctx, args.Command)
}

// Withdraw removes the messages of the last, failed HandleBurst that no
// completion answered, so that the caller can send them again.
func (r *Runner) Withdraw() {
	r.history = r.history[:len(r.history)-r.unseen]
	r.unseen = 0
	r.active = nil
}

// HandleBurstAbortingOnRevocation is HandleBurst for a turn that must not go
// on after a revocation, such as a handoff turn: when a compaction during the
// burst finds that context loaded earlier was revoked, the burst's inputs are
// withdrawn and it ends with ErrAuthorizationRevoked before any further
// request.
func (r *Runner) HandleBurstAbortingOnRevocation(ctx context.Context, burstText string) (string, error) {
	r.abortOnRevoke = true
	defer func() { r.abortOnRevoke = false }()
	return r.HandleBurst(ctx, burstText)
}

// Compact performs KV-cache-preserving client-side self-compaction using the same
// model, system prompt, and tools prefix with CompactReasoningBudgetTokens or
// CompactReasoningEffort.
func (r *Runner) Compact(ctx context.Context) error {
	return r.compact(ctx, false)
}

// compact is Compact. overflowed says that the history did not fit the window.
func (r *Runner) compact(ctx context.Context, overflowed bool) error {
	if len(r.history) <= 1 {
		return nil
	}

	// Authorization is refreshed before the summarizer input is built: the
	// summarizer sees the current system prompt, never a stale one. After a
	// revocation the history is discarded without a summary (no model call);
	// if authorization cannot be verified, compaction fails with the history
	// unchanged and nothing is sent.
	revoked, err := r.RefreshAuthorization(ctx)
	if err != nil {
		return fmt.Errorf("compaction: %w", err)
	}
	if revoked {
		return nil
	}

	// The active trailing user message is excluded from the summarizer input and
	// re-appended verbatim after the summary so it appears exactly once.
	var trailingUser *llm.Message
	toSummarize := r.history
	last := r.history[len(r.history)-1]
	if last.Role == "user" && len(r.history) > 2 {
		copyLast := last
		trailingUser = &copyLast
		toSummarize = r.history[:len(r.history)-1]
	}

	summary, err := r.summarize(ctx, toSummarize, compactPrompt, r.cfg.CompactMaxBytes, overflowed)
	if err != nil {
		return err
	}

	newHistory := []llm.Message{
		r.history[0],
		{
			Role:    "user",
			Content: "Conversation summary from earlier turns:\n\n" + summary,
		},
	}
	if trailingUser != nil {
		newHistory = append(newHistory, *trailingUser)
	}
	r.history = newHistory
	if trailingUser == nil {
		r.unseen = 0
	}
	r.workerEvent("compaction")
	r.unseen = min(r.unseen, 1) // older ones went into the summary
	r.resetPromptUsage()
	return nil
}

// SummarizeForHandoff returns a summary of the conversation for a restart,
// using the compaction request without changing the history. LastTurnUsage then
// covers this call only. Authorization is refreshed first: after a revocation
// the history is discarded and ErrAuthorizationRevoked returned, and when it
// cannot be verified the error is returned; neither makes a model call.
func (r *Runner) SummarizeForHandoff(ctx context.Context, maxBytes int) (string, error) {
	r.turnUsage = llm.Usage{}
	revoked, err := r.RefreshAuthorization(ctx)
	if err != nil {
		return "", err
	}
	if revoked {
		return "", ErrAuthorizationRevoked
	}
	if r.cfg.CompactMaxBytes > 0 && r.cfg.CompactMaxBytes < maxBytes {
		maxBytes = r.cfg.CompactMaxBytes
	}
	return r.summarize(ctx, r.history, handoffSummaryPrompt, maxBytes, false)
}

// SetSystemPrompt replaces the system prompt for subsequent requests.
func (r *Runner) SetSystemPrompt(prompt string) {
	r.history[0] = llm.Message{Role: "system", Content: prompt}
	r.resetPromptUsage()
}

// summarize asks the model for a summary of msgs of at most maxBytes (if > 0).
//
// With responses-loop, what the model has already seen stays unchanged: OpenAI
// drops the reasoning items that follow an edited one, and its prompt cache ends
// there. Only a history that does not fit the window is shortened like for the
// other harnesses.
func (r *Runner) summarize(ctx context.Context, msgs []llm.Message, prompt string, maxBytes int, overflowed bool) (string, error) {
	keepSeen := r.cfg.Harness == config.HarnessResponsesLoop && !overflowed
	input := buildCompactInput(msgs, keepSeen)
	if overflowed {
		input = llm.DropImages(input, imageOmittedNote)
	}
	summary, err := r.summarizeInput(ctx, input, prompt, maxBytes)
	if (keepSeen || llm.HasImages(input)) && errors.Is(err, llm.ErrContextOverflow) {
		input = llm.DropImages(buildCompactInput(msgs, false), imageOmittedNote)
		r.workerEvent("overflow_retry")
		return r.summarizeInput(ctx, input, prompt, maxBytes)
	}
	return summary, err
}

func (r *Runner) summarizeInput(ctx context.Context, compactMsgs []llm.Message, prompt string, maxBytes int) (string, error) {
	compactMsgs = append(compactMsgs, llm.Message{
		Role:    "user",
		Content: prompt,
	})

	maxOut := r.compactOutputLimit(compactMsgs)
	resp, err := r.complete(ctx, true, nil, llm.ChatRequest{
		Model:                 r.model,
		Messages:              compactMsgs,
		Tools:                 r.registry.tools,
		ToolChoice:            "auto",
		ReasoningBudgetTokens: reasoningBudgetWithin(r.cfg.CompactReasoningBudgetTokens, maxOut),
		ReasoningEffort:       r.cfg.CompactReasoningEffort,
		MaxOutputTokens:       maxOut,
	})
	if err != nil {
		return "", fmt.Errorf("compaction request: %w", err)
	}

	summary, err := extractSummary(resp.Message)
	if err != nil {
		return "", fmt.Errorf("compaction summary: %w", err)
	}
	if maxBytes > 0 && len(summary) > maxBytes {
		retryMsgs := buildCompactRetryMessages(compactMsgs, resp.Message, maxBytes)
		r.workerEvent("shorter_retry")
		maxOut := r.compactOutputLimit(retryMsgs)
		retryResp, retryErr := r.complete(ctx, true, nil, llm.ChatRequest{
			Model:                 r.model,
			Messages:              retryMsgs,
			Tools:                 r.registry.tools,
			ToolChoice:            "auto",
			ReasoningBudgetTokens: reasoningBudgetWithin(r.cfg.CompactReasoningBudgetTokens, maxOut),
			ReasoningEffort:       r.cfg.CompactReasoningEffort,
			MaxOutputTokens:       maxOut,
		})
		if retryErr != nil {
			return "", fmt.Errorf("compaction shorter-summary retry: %w", retryErr)
		}
		shorter, shortErr := extractSummary(retryResp.Message)
		if shortErr != nil {
			return "", fmt.Errorf("compaction shorter-summary retry: %w", shortErr)
		}
		summary = truncateHeadTail(shorter, maxBytes, compactSummaryOmitted)
	}
	return summary, nil
}

// buildCompactInput copies msgs for the summarizer. Tool results already followed
// by a later assistant message were interpreted by the model and are replaced with
// compactedToolPlaceholder; uninterpreted recent tool results (e.g. Bash output
// produced right before compaction) are kept as bounded, UTF-8-safe excerpts so the
// summary can record them. An image stays with an uninterpreted result only.
// keepSeen leaves the interpreted ones unchanged.
func buildCompactInput(msgs []llm.Message, keepSeen bool) []llm.Message {
	lastAssistant := -1
	recentTools := 0
	for i, msg := range msgs {
		switch msg.Role {
		case "assistant":
			lastAssistant = i
			recentTools = 0
		case "tool":
			recentTools++
		}
	}
	perTool := compactRecentToolMaxBytes
	if recentTools > 0 && compactRecentToolsTotalBytes/recentTools < perTool {
		perTool = compactRecentToolsTotalBytes / recentTools
	}

	out := make([]llm.Message, 0, len(msgs)+1)
	for i, msg := range msgs {
		copied := msg
		if copied.Role == "tool" {
			if i < lastAssistant {
				if !keepSeen {
					copied.Content = compactedToolPlaceholder
					copied.Images = nil
				}
			} else if perTool > 0 {
				copied.Content = truncateHeadTail(copied.Content, perTool, compactToolOmitted)
			} else {
				// More results than budget bytes. truncateHeadTail treats 0 as
				// "no limit", so drop the content here; the message itself stays
				// to keep its tool call answered.
				copied.Content = ""
			}
		}
		out = append(out, copied)
	}
	return out
}

// buildCompactRetryMessages returns a fresh, protocol-valid transcript asking the
// model for a shorter summary: every assistant tool call is answered by a matching
// tool message before the user retry prompt. compactMsgs is never mutated.
func buildCompactRetryMessages(compactMsgs []llm.Message, assistant llm.Message, maxBytes int) []llm.Message {
	retryMsgs := make([]llm.Message, 0, len(compactMsgs)+len(assistant.ToolCalls)+2)
	retryMsgs = append(retryMsgs, compactMsgs...)
	if assistant.Role == "" {
		assistant.Role = "assistant"
	}
	retryMsgs = append(retryMsgs, assistant)
	for _, tc := range assistant.ToolCalls {
		retryMsgs = append(retryMsgs, llm.Message{
			Role:       "tool",
			ToolCallID: tc.ID,
			Content:    fmt.Sprintf(compactSummaryTooLong, maxBytes),
		})
	}
	return append(retryMsgs, llm.Message{
		Role:    "user",
		Content: fmt.Sprintf(compactRetryShorter, maxBytes),
	})
}

// truncateHeadTail bounds s to at most maxBytes bytes without splitting UTF-8
// runes, keeping both the beginning and the end of s around the omission marker.
// When maxBytes cannot fit the marker plus some content, a rune-safe prefix of s
// is returned instead.
func truncateHeadTail(s string, maxBytes int, marker string) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	avail := maxBytes - len(marker)
	if avail < 2 {
		return s[:runeStartAtOrBefore(s, maxBytes)]
	}
	headBytes := avail - avail/2
	tailBytes := avail / 2
	head := s[:runeStartAtOrBefore(s, headBytes)]
	tailStart := len(s) - tailBytes
	for tailStart < len(s) && !utf8.RuneStart(s[tailStart]) {
		tailStart++
	}
	return head + marker + s[tailStart:]
}

// runeStartAtOrBefore returns the largest index <= n (and <= len(s)) that does
// not fall inside a multi-byte UTF-8 sequence.
func runeStartAtOrBefore(s string, n int) int {
	if n >= len(s) {
		return len(s)
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return n
}

// extractSummary validates a compaction response and returns its summary text.
// A valid record_summary tool call is preferred; non-empty prose is accepted only
// when the response carries no tool calls (OpenAI-compatible endpoints that reply
// in prose). Unrelated tool calls, malformed record_summary arguments, and empty
// responses are rejected so a failed compaction never wipes history.
func extractSummary(msg llm.Message) (string, error) {
	if len(msg.ToolCalls) == 0 {
		summary := strings.TrimSpace(msg.Content)
		if summary == "" {
			return "", errors.New("empty compaction response: no record_summary call and no content")
		}
		return summary, nil
	}
	summary := ""
	for _, tc := range msg.ToolCalls {
		if tc.Function.Name != "record_summary" {
			return "", fmt.Errorf("unexpected tool call %q during compaction", tc.Function.Name)
		}
		var args struct {
			Summary string `json:"summary"`
		}
		if err := json.Unmarshal([]byte(tc.Function.Arguments), &args); err != nil {
			return "", fmt.Errorf("malformed record_summary arguments: %w", err)
		}
		trimmed := strings.TrimSpace(args.Summary)
		if trimmed == "" {
			return "", errors.New("record_summary called with empty summary")
		}
		if summary == "" {
			summary = trimmed
		}
	}
	return summary, nil
}

func (r *Runner) shouldCompact() bool {
	if len(r.history) <= 2 {
		return false
	}
	limit := int(float64(r.cfg.ContextWindow) * r.cfg.CompactThreshold)
	if r.lastPromptTokens >= limit {
		return true
	}
	if prompt, ok := r.measuredWithTail(); ok && prompt >= limit {
		return true
	}
	return r.estimateTokens() >= limit
}

func (r *Runner) estimateTokens() int {
	totalChars, images := 0, 0
	for _, m := range r.history {
		totalChars += len(m.Content) + len(m.ReasoningContent)
		for _, tc := range m.ToolCalls {
			totalChars += len(tc.Function.Name) + len(tc.Function.Arguments)
		}
		images += len(m.Images)
	}
	return totalChars/4 + images*imageTokens
}

func defaultBashExecutor(workspace string, timeout time.Duration, maxBytes int, extraEnv []string) BashExecutor {
	if timeout <= 0 {
		timeout = 120 * time.Second
	}
	if maxBytes <= 0 {
		maxBytes = 32768
	}
	return func(ctx context.Context, command string) string {
		runCtx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()

		cmd := shell.Command(runCtx, workspace, extraEnv, command)

		var out bytes.Buffer
		cmd.Stdout = &out
		cmd.Stderr = &out

		done, err := shell.Start(cmd, "bash tool")
		if err == nil {
			err = cmd.Wait()
			done()
		}
		output := truncateOutput(out.String(), maxBytes)

		if err == nil {
			if output == "" {
				return "exit_code: 0\n(no output)"
			}
			return "exit_code: 0\n" + output
		}

		if runCtx.Err() == context.DeadlineExceeded {
			return fmt.Sprintf("exit_code: 124 (timed out after %s)\n%s", timeout, output)
		}

		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return fmt.Sprintf("exit_code: %d\n%s", exitErr.ExitCode(), output)
		}
		return fmt.Sprintf("error: %v\n%s", err, output)
	}
}

func truncateOutput(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	half := maxBytes / 2
	omitted := len(s) - (half * 2)
	return s[:half] + fmt.Sprintf("\n... [truncated %d bytes] ...\n", omitted) + s[len(s)-half:]
}

// TranscriptForHandoff renders the latest user and assistant messages as
// plain text of at most maxBytes (if > 0), newest kept, without asking the
// model. It hands the conversation over when the provider cannot answer, such
// as during a provider-limit backoff before a runtime switch (wi_740014f0).
func (r *Runner) TranscriptForHandoff(maxBytes int) string {
	const header = "Conversation so far (latest messages, written by the runner because the provider could not summarize it):\n"
	var parts []string
	size := len(header)
	for i := len(r.history) - 1; i > 0; i-- { // history[0] is the system prompt
		m := r.history[i]
		text := strings.TrimSpace(m.Content)
		if text == "" || (m.Role != "user" && m.Role != "assistant") {
			continue
		}
		part := "\n[" + m.Role + "]\n" + text + "\n"
		if maxBytes > 0 && size+len(part) > maxBytes {
			if len(parts) == 0 {
				room := maxBytes - size - len("\n["+m.Role+"]\n…\n")
				if room > 0 {
					parts = append(parts, "\n["+m.Role+"]\n…"+strings.ToValidUTF8(text[len(text)-room:], "")+"\n")
				}
			}
			break
		}
		parts = append(parts, part)
		size += len(part)
	}
	if len(parts) == 0 {
		return ""
	}
	slices.Reverse(parts)
	return header + strings.Join(parts, "")
}
