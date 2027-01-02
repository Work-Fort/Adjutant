// SPDX-License-Identifier: Apache-2.0

package acpclient

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/Work-Fort/Adjutant/acp/internal/guard"
	"github.com/Work-Fort/Adjutant/acp/internal/network"
	"github.com/Work-Fort/Adjutant/acp/internal/spawn"
)

const defaultCancelGrace = 10 * time.Second

// stderrWait is how long the rest of the stderr of an agent that has exited is
// read, because programs it started can keep it open.
const stderrWait = 2 * time.Second

// ErrIdleTimeout is returned when a turn makes no ACP stdout progress for IdleTimeout.
var ErrIdleTimeout = errors.New("acp turn idle timeout")

// ErrPromptCancelled is returned when a session/prompt turn is cancelled cleanly via
// session/cancel and the ACP server completes the prompt RPC within cancelGrace,
// leaving the subprocess and sessionID synchronized and reusable.
var ErrPromptCancelled = errors.New("acp prompt cancelled cleanly")

// ErrStoppedEarly is returned by PromptForText for a turn that ended with
// another stopReason than end_turn (see StopReason).
var ErrStoppedEarly = errors.New("acp turn stopped early")

// Client manages a single ACP subprocess over newline-delimited JSON-RPC 2.0 stdio.
type Client struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	mu     sync.Mutex
	nextID atomic.Int64

	once        sync.Once
	cancelGrace time.Duration

	refusePermissions atomic.Bool
	// holdCommand tells whether to refuse a shell command for a reason of the
	// runner (a held hand-in); nil holds none.
	holdCommand atomic.Pointer[func(command string) bool]

	readDone chan struct{} // closed when the agent's output ended
	readErr  error         // valid after readDone
	exited   chan struct{} // closed when the process was reaped
	exitErr  error         // valid after exited

	model         modelSetting // of the session opened last
	sessionModels []KnownModel // offered in the session opened last
	agentVersion  string       // from initialize; "" if not reported
	loadSession   bool         // from initialize: the agent has session/load
	resumeSession bool         // from initialize: the agent has session/resume
	stopReason    string       // of the last successful PromptWithSent
	promptUsage   *PromptUsage // since the last TakePromptUsage

	stateMu       sync.Mutex
	onModelChange func()
	onUpdate      func(params json.RawMessage) // see SetUpdateFunc
	onModelSignal func(model string)           // see SetModelSignalFunc
	calls         map[string]*pendingCall      // by request id
	turns         turnTracker
	session       sessionModel
	loading       bool // session/load is replaying the conversation
}

// pendingCall is a request waiting for its response.
type pendingCall struct {
	selection modelSelection
	method    string
	load      string // session/load: the session
	prompt    bool
	onNotify  func(method string, params json.RawMessage) // runs on the reader goroutine
	activity  chan struct{}
	response  rpcEnvelope // valid after done
	done      chan struct{}
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Kind    string `json:"-"` // data.errorKind
}

// CallError is an error the agent answered a request with.
type CallError struct {
	Method  string
	Code    int
	Message string
	// Kind is claude-agent-acp's data.errorKind, for example "rate_limit"; ""
	// if the agent sent none.
	Kind string
}

func (e *CallError) Error() string {
	return fmt.Sprintf("acp %s error %d: %s", e.Method, e.Code, e.Message)
}

// UnmarshalJSON also reads data.errorKind, and data.details, where agents put
// the cause of an "Internal error". The Grok Build CLI puts it in data.message,
// or sends a string as data. Data of any other shape is ignored.
func (e *rpcError) UnmarshalJSON(raw []byte) error {
	var v struct {
		Code    int             `json:"code"`
		Message string          `json:"message"`
		Data    json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		return err
	}
	e.Code, e.Message = v.Code, v.Message
	var data struct {
		Details string `json:"details"`
		Message string `json:"message"`
	}
	var text string
	switch {
	case json.Unmarshal(v.Data, &text) == nil && text != "":
		e.Message += ": " + text
	case json.Unmarshal(v.Data, &data) != nil:
	case data.Details != "":
		e.Message += ": " + data.Details
	case data.Message != "":
		e.Message += ": " + data.Message
	}
	var kind struct {
		ErrorKind string `json:"errorKind"`
	}
	if json.Unmarshal(v.Data, &kind) == nil {
		e.Kind = kind.ErrorKind
	}
	return nil
}

type rpcEnvelope struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

// Start spawns bin with args in workDir through spawn.Tool: the agent inherits
// only the allowlisted environment (no DBUS_SESSION_BUS_ADDRESS, so headless
// agents never block on a keyring) and gets GIT_TERMINAL_PROMPT=0. Variables
// named in dropEnv are not inherited even when allowlisted.
func Start(bin string, args []string, workDir string, extraEnv []string, dropEnv ...string) (*Client, error) {
	return start(bin, args, workDir, extraEnv, dropEnv, os.Stderr)
}

// Flusher is a log that holds back the last line until it is complete.
type Flusher interface {
	io.Writer
	Flush()
}

// StartWithLog is Start with another place for the agent's log.
func StartWithLog(log Flusher, bin string, args []string, workDir string, extraEnv []string, dropEnv ...string) (*Client, error) {
	return start(bin, args, workDir, extraEnv, dropEnv, log)
}

// StartForCheck is Start for a provider test: the agent's log is dropped, and
// requests for a permission are refused.
func StartForCheck(bin string, args []string, workDir string, extraEnv []string, dropEnv ...string) (*Client, error) {
	c, err := start(bin, args, workDir, extraEnv, dropEnv, nil)
	if c != nil {
		c.refusePermissions.Store(true)
	}
	return c, err
}

func start(bin string, args []string, workDir string, extraEnv, drop []string, stderr io.Writer) (*Client, error) {
	// The agent is a tool (wi_b3fc4cb1 §4): it gets the allowlisted
	// environment, not os.Environ(). drop narrows the allowlist further (for
	// example account variables a profile replaces); extraEnv may set them.
	env := append(slices.Clip(extraEnv),
		"GIT_TERMINAL_PROMPT=0",
		"GIT_CONFIG_NOSYSTEM=1",
	)
	cmd := spawn.Tool(context.Background(), bin, args, spawn.Options{Dir: workDir, Env: env, Drop: drop})
	if _, ok := stderr.(Flusher); !ok && stderr != nil && network.Active() {
		stderr = network.RedactLines(stderr)
	}
	cmd.Stderr = stderr
	if _, ok := stderr.(Flusher); ok {
		cmd.WaitDelay = stderrWait
	}

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("acp stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("acp stdout pipe: %w", err)
	}

	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start %s: %w", bin, err)
	}

	c := &Client{
		cmd:         cmd,
		stdin:       stdin,
		cancelGrace: defaultCancelGrace,
		readDone:    make(chan struct{}),
		exited:      make(chan struct{}),
		calls:       map[string]*pendingCall{},
		turns: turnTracker{
			quiet:       DefaultSelfTurnQuiet,
			cancelQuiet: defaultCancelQuiet,
			started:     make(chan struct{}, 1),
		},
	}
	go c.readLoop(stdout)
	return c, nil
}

// readLoop handles the agent's output for as long as the process lives, whether
// or not a call is waiting, so that the agent never blocks on a full pipe or an
// unanswered request.
func (c *Client) readLoop(stdout io.Reader) {
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		var env rpcEnvelope
		if json.Unmarshal(scanner.Bytes(), &env) == nil {
			c.dispatch(env)
		}
	}
	c.readErr = scanner.Err()
	c.stateMu.Lock()
	c.turns.outputEnded()
	c.stateMu.Unlock()
	close(c.readDone)
	c.exitErr = c.cmd.Wait()
	if errors.Is(c.exitErr, exec.ErrWaitDelay) {
		c.exitErr = nil // the agent itself ended normally
	}
	if stderr, ok := c.cmd.Stderr.(Flusher); ok {
		stderr.Flush()
	}
	close(c.exited)
}

func (c *Client) dispatch(env rpcEnvelope) {
	if env.Method != "" && hasNonNullID(env.ID) {
		// Not on this goroutine: a write can block until the agent reads, and
		// the agent may first need its output read.
		go func() { _ = c.handleServerRequest(env) }()
	}
	var changed, signalModel func()
	defer func() {
		if signalModel != nil {
			signalModel()
		}
		if changed != nil {
			changed()
		}
	}()
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	for _, call := range c.calls {
		signal(call.activity)
		if call.onNotify != nil && env.Method != "" && !hasNonNullID(env.ID) {
			call.onNotify(env.Method, env.Params)
		}
	}
	if env.Method != "" {
		if c.loading {
			return // history, not news
		}
		c.turns.observe(c, env.Method, env.Params)
		if env.Method == "session/update" {
			before := c.session
			c.session.observeUpdate(env.Params)
			if c.session != before {
				changed = c.onModelChange
			}
			if fn := c.onModelSignal; fn != nil {
				if model, ok := observedModel(env.Params, c.session.id); ok {
					signalModel = func() { fn(model) }
				}
			}
			if c.onUpdate != nil {
				c.onUpdate(env.Params)
			}
		}
		return
	}
	id := idKey(env.ID)
	if call := c.calls[id]; call != nil {
		c.forgetLocked(id)
		call.response = env
		if call.load != "" {
			c.loading = false // in wire order: what follows is live again
		}
		if env.Error == nil {
			// Apply an acknowledged selection in wire order, never overwriting
			// a later fallback from the reader with a caller-side assignment.
			if sel := call.selection; sel.requested != "" {
				c.session.requested = sel.requested
				c.session.model, c.session.inferred = sel.Value, true
				if sel.ModelID != "" {
					c.session.model = sel.ModelID
				}
			}
			c.session.observeResult(call.method, env.Result)
			if call.load != "" {
				c.session.id = call.load // not in the result
			}
		}
		close(call.done)
	}
}

// SetModelChangeFunc runs fn after a main-session model update, outside
// stateMu but before reading the next event (which may authorize a tool).
func (c *Client) SetModelChangeFunc(fn func()) {
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	c.onModelChange = fn
}

// SetUpdateFunc registers fn for the parameters of every session/update, in and
// between turns. It runs on the goroutine that reads the agent's output, so it
// must be quick and must not use the Client.
func (c *Client) SetUpdateFunc(fn func(params json.RawMessage)) {
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	c.onUpdate = fn
}

// forgetLocked removes a call that was answered or given up.
func (c *Client) forgetLocked(id string) {
	call := c.calls[id]
	if call == nil {
		return
	}
	delete(c.calls, id)
	if call.prompt {
		c.turns.promptEnded()
	}
}

// Initialize performs the ACP initialize handshake. capabilities may be nil.
func (c *Client) Initialize(ctx context.Context, capabilities map[string]any) error {
	// The runner does no file work for the agent (wi_b3fc4cb1 §4): it never
	// advertises fs or terminal, and handleServerRequest answers fs/* and
	// terminal/* with method-not-found.
	capabilities = maps.Clone(capabilities)
	if capabilities == nil {
		capabilities = map[string]any{}
	}
	delete(capabilities, "fs")
	delete(capabilities, "terminal")
	params := map[string]any{
		"protocolVersion":    1,
		"clientCapabilities": capabilities,
		"clientInfo": map[string]string{
			"name":    "adjutant-acp",
			"version": "0.1.0",
		},
	}
	raw, err := c.call(ctx, "initialize", params, "", 0)
	if err != nil {
		return err
	}
	var out struct {
		AgentInfo struct {
			Version string `json:"version"`
		} `json:"agentInfo"`
	}
	_ = json.Unmarshal(raw, &out) // the version is optional
	c.agentVersion = out.AgentInfo.Version
	// Apart from the version, so that a value of an unknown shape in one does
	// not hide the other.
	var caps struct {
		AgentCapabilities struct {
			LoadSession json.RawMessage `json:"loadSession"`
			Session     struct {
				Resume json.RawMessage `json:"resume"`
			} `json:"sessionCapabilities"`
		} `json:"agentCapabilities"`
	}
	_ = json.Unmarshal(raw, &caps)
	c.loadSession = string(caps.AgentCapabilities.LoadSession) == "true"
	resume := string(caps.AgentCapabilities.Session.Resume)
	c.resumeSession = resume != "" && resume != "null" && resume != "false"
	return nil
}

// SupportsLoadSession reports whether the agent told Initialize that it can
// load an earlier session (LoadSession).
func (c *Client) SupportsLoadSession() bool { return c.loadSession }

// SupportsResumeSession reports whether the agent told Initialize that it has
// session/resume, which this client does not use.
func (c *Client) SupportsResumeSession() bool { return c.resumeSession }

// AgentVersion returns the version the agent reported to Initialize, or "".
func (c *Client) AgentVersion() string { return c.agentVersion }

// NewSession opens a new ACP session rooted at cwd and returns its sessionId.
func (c *Client) NewSession(ctx context.Context, cwd string) (string, error) {
	return c.NewSessionWithMeta(ctx, cwd, nil)
}

// NewSessionWithMeta is NewSession with the agent-specific _meta, if not nil.
func (c *Client) NewSessionWithMeta(ctx context.Context, cwd string, meta map[string]any) (string, error) {
	params := map[string]any{
		"cwd":        cwd,
		"mcpServers": []any{},
	}
	if meta != nil {
		params["_meta"] = meta
	}
	raw, err := c.call(ctx, "session/new", params, "", 0)
	if err != nil {
		return "", err
	}
	var out struct {
		SessionID string `json:"sessionId"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", fmt.Errorf("decode session/new response: %w", err)
	}
	if out.SessionID == "" {
		return "", errors.New("session/new returned empty sessionId")
	}
	c.model = parseModelSetting(raw)
	c.sessionModels = parseSessionModels(raw)
	return out.SessionID, nil
}

// loadSessionParams are the parameters of session/load.
type loadSessionParams struct {
	SessionID  string `json:"sessionId"`
	Cwd        string `json:"cwd"`
	MCPServers []any  `json:"mcpServers"`
}

// LoadSession continues the earlier session sessionID, rooted at cwd. The agent
// replays the conversation before it answers: these updates start no turn and
// reach none of the registered functions. After an error other than a *CallError
// (the agent did not answer) the Client cannot be used any more.
func (c *Client) LoadSession(ctx context.Context, sessionID, cwd string) error {
	if strings.TrimSpace(sessionID) == "" {
		return errors.New("session/load needs a session id")
	}
	raw, err := c.call(ctx, "session/load", loadSessionParams{SessionID: sessionID, Cwd: cwd, MCPServers: []any{}}, "", 0)
	if err != nil {
		return err
	}
	c.model = parseModelSetting(raw)
	c.sessionModels = parseSessionModels(raw)
	return nil
}

// Prompt sends a text prompt turn to sessionID and waits for completion.
func (c *Client) Prompt(ctx context.Context, sessionID, text string) error {
	return c.PromptWithIdle(ctx, sessionID, text, 0)
}

// PromptWithIdle sends a text prompt turn to sessionID and enforces idleTimeout
// across ACP stdout updates, sending session/cancel if stalled or cancelled.
func (c *Client) PromptWithIdle(ctx context.Context, sessionID, text string, idleTimeout time.Duration) error {
	return c.PromptWithSent(ctx, sessionID, text, idleTimeout, nil)
}

// PromptWithSent is PromptWithIdle plus onSent, called once the prompt was
// written to the agent. If it returns an error without calling onSent, the
// agent never received the prompt.
func (c *Client) PromptWithSent(ctx context.Context, sessionID, text string, idleTimeout time.Duration, onSent func()) error {
	params := map[string]any{
		"sessionId": sessionID,
		"prompt": []map[string]string{
			{
				"type": "text",
				"text": text,
			},
		},
	}
	raw, err := c.callSent(ctx, "session/prompt", params, sessionID, idleTimeout, onSent, nil)
	if err != nil {
		return err
	}
	var result struct {
		StopReason string `json:"stopReason"`
	}
	_ = json.Unmarshal(raw, &result) // only reported
	c.stopReason = result.StopReason
	return nil
}

// StopReason returns why the last successful PromptWithSent or PromptForText
// ended, for example
// "end_turn", or "cancelled" if something else than this client cancelled it.
func (c *Client) StopReason() string { return c.stopReason }

// maxFinalText bounds the text collected by PromptForText.
const maxFinalText = 256 << 10

// PromptForText is PromptWithIdle returning the agent's final message: the text
// it sent after its last tool call. A turn that did not end normally (refusal,
// token limit, ...) is an error.
func (c *Client) PromptForText(ctx context.Context, sessionID, text string, idleTimeout time.Duration) (string, error) {
	params := map[string]any{
		"sessionId": sessionID,
		"prompt":    []map[string]string{{"type": "text", "text": text}},
	}
	var final strings.Builder
	raw, err := c.callSent(ctx, "session/prompt", params, sessionID, idleTimeout, nil, func(method string, raw json.RawMessage) {
		var p struct {
			Update struct {
				SessionUpdate string          `json:"sessionUpdate"`
				Content       json.RawMessage `json:"content"`
			} `json:"update"`
		}
		if method != "session/update" || json.Unmarshal(raw, &p) != nil {
			return
		}
		switch p.Update.SessionUpdate {
		case "tool_call":
			final.Reset()
		case "agent_message_chunk":
			var block struct {
				Text string `json:"text"`
			}
			if json.Unmarshal(p.Update.Content, &block) == nil && final.Len()+len(block.Text) <= maxFinalText {
				final.WriteString(block.Text)
			}
		}
	})
	if err != nil {
		return "", err
	}
	var result struct {
		StopReason string `json:"stopReason"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return "", fmt.Errorf("decode session/prompt response: %w", err)
	}
	c.stopReason = result.StopReason
	if result.StopReason != "end_turn" {
		return "", fmt.Errorf("%w (%q)", ErrStoppedEarly, result.StopReason)
	}
	return final.String(), nil
}

// CancelSession sends a JSON-RPC session/cancel notification to abort an in-flight turn cleanly.
func (c *Client) CancelSession(sessionID string) error {
	if strings.TrimSpace(sessionID) == "" {
		return nil
	}
	return c.writeJSON(map[string]any{
		"jsonrpc": "2.0",
		"method":  "session/cancel",
		"params": map[string]string{
			"sessionId": sessionID,
		},
	})
}

// Close terminates the ACP subprocess group gracefully, escalating to SIGKILL after 5s.
func (c *Client) Close() error { return c.terminate(5 * time.Second) }

// CloseWithin is Close with the grace before SIGKILL bounded by ctx: it
// returns ctx's error if the agent has not exited by then.
func (c *Client) CloseWithin(ctx context.Context) error {
	grace := 5 * time.Second
	if d, ok := ctx.Deadline(); ok {
		grace = max(time.Until(d)/2, 0)
	}
	done := make(chan struct{})
	go func() { _ = c.terminate(grace); close(done) }()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// PID is the agent's process ID, which leads its process group.
func (c *Client) PID() int {
	if c.cmd.Process == nil {
		return 0
	}
	return c.cmd.Process.Pid
}

// Exited is closed once the agent process has exited and was waited for.
func (c *Client) Exited() <-chan struct{} { return c.exited }

func (c *Client) terminate(grace time.Duration) error {
	var closeErr error
	c.once.Do(func() {
		_ = c.stdin.Close()
		signalProcessGroup(c.cmd.Process, syscall.SIGTERM)
		select {
		case <-c.exited:
		case <-time.After(grace):
			signalProcessGroup(c.cmd.Process, syscall.SIGKILL)
			<-c.exited
		}
		closeErr = c.exitErr
	})
	return closeErr
}

func signalProcessGroup(proc *os.Process, sig syscall.Signal) {
	if proc == nil || proc.Pid <= 0 {
		return
	}
	if err := syscall.Kill(-proc.Pid, sig); err != nil {
		_ = proc.Signal(sig)
	}
}

func (c *Client) call(ctx context.Context, method string, params any, sessionID string, idleTimeout time.Duration) (json.RawMessage, error) {
	return c.callSent(ctx, method, params, sessionID, idleTimeout, nil, nil)
}

func (c *Client) callSent(ctx context.Context, method string, params any, sessionID string, idleTimeout time.Duration, onSent func(), onNotify func(method string, params json.RawMessage)) (json.RawMessage, error) {
	select {
	case <-c.readDone: // a request could still be written, but never answered
		return nil, fmt.Errorf("send %s: %w", method, c.outputEnded(method))
	default:
	}
	id := strconv.FormatInt(c.nextID.Add(1), 10)
	call := &pendingCall{
		method:   method,
		prompt:   method == "session/prompt",
		onNotify: onNotify,
		activity: make(chan struct{}, 1),
		done:     make(chan struct{}),
	}
	call.selection, _ = params.(modelSelection)
	if p, ok := params.(loadSessionParams); ok {
		call.load = p.SessionID
	}
	c.stateMu.Lock()
	c.calls[id] = call
	if call.load != "" {
		c.loading = true
	}
	if call.prompt {
		c.turns.promptStarted()
	}
	c.stateMu.Unlock()
	defer func() {
		c.stateMu.Lock()
		defer c.stateMu.Unlock()
		c.forgetLocked(id)
	}()

	req := map[string]any{
		"jsonrpc": "2.0",
		"id":      json.RawMessage(id),
		"method":  method,
		"params":  params,
	}
	if err := c.writeJSON(req); err != nil {
		return nil, fmt.Errorf("send %s: %w", method, err)
	}
	if onSent != nil {
		onSent()
	}

	var cancelTurn func()
	if sessionID != "" {
		cancelTurn = func() { _ = c.CancelSession(sessionID) }
	}
	end := c.await(ctx, idleTimeout, call.activity, call.done, cancelTurn)
	if call.prompt && end.finished {
		// Also of a cancelled prompt: its tokens were used.
		c.promptUsage = c.promptUsage.plus(parsePromptUsage(call.response.Result))
	}
	switch rpcErr := call.responseError(end); {
	case end.idle && rpcErr != nil:
		return nil, fmt.Errorf("%w: %s", ErrIdleTimeout, rpcErr.Message)
	case end.idle:
		return nil, ErrIdleTimeout
	case end.cancelled && end.finished:
		return nil, ErrPromptCancelled
	case end.cancelled:
		return nil, ctx.Err()
	case !end.finished:
		return nil, c.outputEnded(method)
	case rpcErr != nil:
		return nil, &CallError{Method: method, Code: rpcErr.Code, Message: rpcErr.Message, Kind: rpcErr.Kind}
	}
	return call.response.Result, nil
}

func (p *pendingCall) responseError(end ending) *rpcError {
	if !end.finished {
		return nil
	}
	return p.response.Error
}

// outputEnded describes why the agent can no longer be read. Call it only
// after its output ended.
func (c *Client) outputEnded(during string) error {
	if c.readErr != nil {
		return fmt.Errorf("read acp stdout: %w", c.readErr)
	}
	select {
	case <-c.exited:
		if c.exitErr != nil {
			return fmt.Errorf("acp process exited during %s: %w", during, c.exitErr)
		}
		return fmt.Errorf("acp process exited during %s", during)
	case <-time.After(time.Second):
		return fmt.Errorf("acp stdout closed during %s", during)
	}
}

// ending tells how await returned.
type ending struct {
	finished  bool // done was closed; else the agent ignored the cancel or its output ended
	cancelled bool // ctx ended first
	idle      bool // there was no activity for idleTimeout first
}

// await waits for done. When ctx ends, or nothing signals activity for
// idleTimeout (<= 0 disables), it calls cancelTurn once and allows cancelGrace
// for done. Without cancelTurn it returns at once when ctx ends.
func (c *Client) await(ctx context.Context, idleTimeout time.Duration, activity, done <-chan struct{}, cancelTurn func()) ending {
	var end ending
	finished := func() bool {
		select {
		case <-done:
			return true
		default:
			return false
		}
	}
	if finished() {
		end.finished = true
		return end
	}

	var idleTimer *time.Timer
	var idleC, graceC <-chan time.Time
	if idleTimeout > 0 {
		idleTimer = time.NewTimer(idleTimeout)
		idleC = idleTimer.C
		defer idleTimer.Stop()
	}
	ctxDone := ctx.Done()
	startCancel := func() {
		ctxDone, idleC = nil, nil
		cancelTurn()
		grace := c.cancelGrace
		if grace <= 0 {
			grace = defaultCancelGrace
		}
		timer := time.NewTimer(grace)
		graceC = timer.C
	}
	for {
		select {
		case <-done:
			end.finished = true
			return end
		case <-c.readDone:
			end.finished = finished() // the response may have been the last line
			return end
		case <-ctxDone:
			end.cancelled = true
			if cancelTurn == nil {
				return end
			}
			startCancel()
		case <-idleC:
			end.idle = true
			if cancelTurn == nil {
				return end
			}
			startCancel()
		case <-graceC:
			return end
		case <-activity:
			if idleC != nil {
				idleTimer.Reset(idleTimeout) // Go 1.23+: no stale tick remains
			}
		}
	}
}

func (c *Client) handleServerRequest(env rpcEnvelope) error {
	if env.Method == "session/request_permission" {
		outcome := map[string]any{"outcome": "cancelled"}
		if !c.refusePermissions.Load() {
			hold := func(string) bool { return false }
			if fn := c.holdCommand.Load(); fn != nil {
				hold = *fn
			}
			outcome = selectPermissionOutcome(env.Params, hold)
		}
		return c.writeJSON(map[string]any{
			"jsonrpc": "2.0",
			"id":      json.RawMessage(env.ID),
			"result": map[string]any{
				"outcome": outcome,
			},
		})
	}
	return c.writeJSON(map[string]any{
		"jsonrpc": "2.0",
		"id":      json.RawMessage(env.ID),
		"error": map[string]any{
			"code":    -32601,
			"message": "method not supported: " + env.Method,
		},
	})
}

// SetHoldCommand registers hold, which tells whether a shell command the agent
// asks permission for is refused, beyond the guardrail (nil for none).
func (c *Client) SetHoldCommand(hold func(command string) bool) {
	if hold == nil {
		c.holdCommand.Store(nil)
		return
	}
	c.holdCommand.Store(&hold)
}

func selectPermissionOutcome(raw json.RawMessage, hold func(command string) bool) map[string]any {
	var params struct {
		ToolCall struct {
			RawInput struct {
				Command string `json:"command"`
			} `json:"rawInput"`
		} `json:"toolCall"`
		RawInput struct {
			Command string `json:"command"`
		} `json:"rawInput"`
		Input struct {
			Command string `json:"command"`
		} `json:"input"`
		Options []struct {
			OptionID string `json:"optionId"`
			Kind     string `json:"kind"`
		} `json:"options"`
	}
	if err := json.Unmarshal(raw, &params); err == nil {
		cmd := firstNonEmpty(params.ToolCall.RawInput.Command, params.RawInput.Command, params.Input.Command)
		if cmd != "" && (guard.CheckBashCommand(cmd) != nil || hold(cmd)) {
			for _, opt := range params.Options {
				if opt.Kind == "reject_once" || opt.Kind == "reject_always" {
					return map[string]any{
						"outcome":  "selected",
						"optionId": opt.OptionID,
					}
				}
			}
			return map[string]any{
				"outcome": "cancelled",
			}
		}
		if len(params.Options) > 0 {
			for _, opt := range params.Options {
				if opt.Kind == "allow_once" || opt.Kind == "allow_always" {
					return map[string]any{
						"outcome":  "selected",
						"optionId": opt.OptionID,
					}
				}
			}
			return map[string]any{
				"outcome":  "selected",
				"optionId": params.Options[0].OptionID,
			}
		}
	}
	return map[string]any{
		"outcome": "cancelled",
	}
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func (c *Client) writeJSON(v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	data = append(data, '\n')
	c.mu.Lock()
	defer c.mu.Unlock()
	_, err = c.stdin.Write(data)
	return err
}

func hasNonNullID(id json.RawMessage) bool {
	s := strings.TrimSpace(string(id))
	return s != "" && s != "null"
}

// idKey returns a response id as sent, also if the agent made it a string.
func idKey(id json.RawMessage) string {
	var str string
	if json.Unmarshal(id, &str) == nil && str != "" {
		return str
	}
	return strings.TrimSpace(string(id))
}
