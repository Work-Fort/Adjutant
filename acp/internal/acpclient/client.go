// SPDX-License-Identifier: Apache-2.0

package acpclient

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/Work-Fort/Adjutant/acp/internal/guard"
)

const defaultCancelGrace = 10 * time.Second

// ErrIdleTimeout is returned when a turn makes no ACP stdout progress for IdleTimeout.
var ErrIdleTimeout = errors.New("acp turn idle timeout")

// ErrPromptCancelled is returned when a session/prompt turn is cancelled cleanly via
// session/cancel and the ACP server completes the prompt RPC within cancelGrace,
// leaving the subprocess and sessionID synchronized and reusable.
var ErrPromptCancelled = errors.New("acp prompt cancelled cleanly")

// Client manages a single ACP subprocess over newline-delimited JSON-RPC 2.0 stdio.
type Client struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	mu     sync.Mutex
	nextID atomic.Int64

	lines       chan lineResult
	done        chan error
	once        sync.Once
	cancelGrace time.Duration
}

type lineResult struct {
	line string
	err  error
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcEnvelope struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

// Start spawns bin with args in workDir, forcing DBUS_SESSION_BUS_ADDRESS=unix:path=/nonexistent
// and GIT_TERMINAL_PROMPT=0 so headless ACP agents never block on keyring or terminal prompts.
func Start(bin string, args []string, workDir string, extraEnv []string) (*Client, error) {
	cmd := exec.Command(bin, args...)
	if workDir != "" {
		cmd.Dir = workDir
	}
	env := append(os.Environ(), extraEnv...)
	env = append(env,
		"DBUS_SESSION_BUS_ADDRESS=unix:path=/nonexistent",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_CONFIG_NOSYSTEM=1",
	)
	cmd.Env = env
	cmd.Stderr = os.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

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
		lines:       make(chan lineResult, 64),
		done:        make(chan error, 1),
		cancelGrace: defaultCancelGrace,
	}

	go func() {
		scanner := bufio.NewScanner(stdout)
		scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
		for scanner.Scan() {
			c.lines <- lineResult{line: scanner.Text()}
		}
		if err := scanner.Err(); err != nil {
			c.lines <- lineResult{err: err}
		}
		close(c.lines)
		c.done <- cmd.Wait()
		close(c.done)
	}()

	return c, nil
}

// Initialize performs the ACP initialize handshake.
func (c *Client) Initialize(ctx context.Context) error {
	params := map[string]any{
		"protocolVersion":    1,
		"clientCapabilities": map[string]any{},
		"clientInfo": map[string]string{
			"name":    "adjutant-acp",
			"version": "0.1.0",
		},
	}
	_, err := c.call(ctx, "initialize", params, "", 0)
	return err
}

// NewSession opens a new ACP session rooted at cwd and returns its sessionId.
func (c *Client) NewSession(ctx context.Context, cwd string) (string, error) {
	params := map[string]any{
		"cwd":        cwd,
		"mcpServers": []any{},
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
	return out.SessionID, nil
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
	_, err := c.callSent(ctx, "session/prompt", params, sessionID, idleTimeout, onSent, nil)
	return err
}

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
	if result.StopReason != "end_turn" {
		return "", fmt.Errorf("acp turn stopped early (%q)", result.StopReason)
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
func (c *Client) Close() error {
	var closeErr error
	c.once.Do(func() {
		_ = c.stdin.Close()
		signalProcessGroup(c.cmd.Process, syscall.SIGTERM)
		select {
		case err, ok := <-c.done:
			if ok {
				closeErr = err
			}
		case <-time.After(5 * time.Second):
			signalProcessGroup(c.cmd.Process, syscall.SIGKILL)
			err, ok := <-c.done
			if ok {
				closeErr = err
			}
		}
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
	id := c.nextID.Add(1)
	req := map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  method,
		"params":  params,
	}
	if err := c.writeJSON(req); err != nil {
		return nil, fmt.Errorf("send %s: %w", method, err)
	}
	if onSent != nil {
		onSent()
	}

	var idleTimer *time.Timer
	var idleC <-chan time.Time
	resetIdle := func() {
		if idleTimer == nil {
			return
		}
		if !idleTimer.Stop() {
			select {
			case <-idleTimer.C:
			default:
			}
		}
		idleTimer.Reset(idleTimeout)
	}
	if idleTimeout > 0 {
		idleTimer = time.NewTimer(idleTimeout)
		idleC = idleTimer.C
		defer idleTimer.Stop()
	}

	var cancelGraceC <-chan time.Time
	var graceTimer *time.Timer
	defer func() {
		if graceTimer != nil {
			graceTimer.Stop()
		}
	}()
	startCancelGrace := func() {
		if graceTimer != nil {
			return
		}
		grace := c.cancelGrace
		if grace <= 0 {
			grace = defaultCancelGrace
		}
		graceTimer = time.NewTimer(grace)
		cancelGraceC = graceTimer.C
	}
	ctxDoneC := ctx.Done()
	cancelledForIdle := false
	cancelledByCtx := false

	wantID := strconv.FormatInt(id, 10)
	for {
		select {
		case <-ctxDoneC:
			if sessionID == "" {
				return nil, ctx.Err()
			}
			ctxDoneC = nil
			idleC = nil
			if idleTimer != nil {
				idleTimer.Stop()
			}
			if !cancelledForIdle {
				cancelledByCtx = true
				_ = c.CancelSession(sessionID)
				startCancelGrace()
			}
		case <-idleC:
			idleC = nil
			if !cancelledByCtx {
				cancelledForIdle = true
				_ = c.CancelSession(sessionID)
				startCancelGrace()
			}
		case <-cancelGraceC:
			if cancelledByCtx {
				return nil, ctx.Err()
			}
			return nil, ErrIdleTimeout
		case err, ok := <-c.done:
			if cancelledForIdle {
				return nil, ErrIdleTimeout
			}
			if cancelledByCtx {
				return nil, ctx.Err()
			}
			if !ok || err == nil {
				return nil, fmt.Errorf("acp process exited while waiting for %s", method)
			}
			return nil, fmt.Errorf("acp process exited while waiting for %s: %w", method, err)
		case item, ok := <-c.lines:
			if !ok {
				if cancelledForIdle {
					return nil, ErrIdleTimeout
				}
				if cancelledByCtx {
					return nil, ctx.Err()
				}
				err := <-c.done
				if err == nil {
					return nil, fmt.Errorf("acp stdout closed during %s", method)
				}
				return nil, fmt.Errorf("acp stdout closed during %s: %w", method, err)
			}
			if item.err != nil {
				return nil, fmt.Errorf("read acp stdout: %w", item.err)
			}
			line := strings.TrimSpace(item.line)
			if line == "" {
				continue
			}

			var env rpcEnvelope
			if err := json.Unmarshal([]byte(line), &env); err != nil {
				continue
			}
			resetIdle()

			if env.Method != "" && hasNonNullID(env.ID) {
				if err := c.handleServerRequest(env); err != nil {
					return nil, err
				}
				continue
			}
			if env.Method != "" {
				if onNotify != nil {
					onNotify(env.Method, env.Params)
				}
				continue
			}

			if matchID(env.ID, wantID) {
				if cancelledForIdle {
					if env.Error != nil {
						return nil, fmt.Errorf("%w: %s", ErrIdleTimeout, env.Error.Message)
					}
					return nil, ErrIdleTimeout
				}
				if cancelledByCtx {
					return nil, ErrPromptCancelled
				}
				if env.Error != nil {
					return nil, fmt.Errorf("acp %s error %d: %s", method, env.Error.Code, env.Error.Message)
				}
				return env.Result, nil
			}
		}
	}
}

func (c *Client) handleServerRequest(env rpcEnvelope) error {
	if env.Method == "session/request_permission" {
		outcome := selectPermissionOutcome(env.Params)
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

func selectPermissionOutcome(raw json.RawMessage) map[string]any {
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
		if cmd != "" && guard.CheckBashCommand(cmd) != nil {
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

func matchID(id json.RawMessage, want string) bool {
	s := strings.TrimSpace(string(id))
	if s == want {
		return true
	}
	var str string
	if json.Unmarshal(id, &str) == nil && str == want {
		return true
	}
	return false
}
