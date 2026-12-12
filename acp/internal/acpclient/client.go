// SPDX-License-Identifier: GPL-3.0-or-later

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
)

// Client manages a single ACP subprocess over newline-delimited JSON-RPC 2.0 stdio.
type Client struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	mu     sync.Mutex
	nextID atomic.Int64

	lines chan lineResult
	done  chan error
	once  sync.Once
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
		cmd:   cmd,
		stdin: stdin,
		lines: make(chan lineResult, 64),
		done:  make(chan error, 1),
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
	_, err := c.call(ctx, "initialize", params)
	return err
}

// NewSession opens a new ACP session rooted at cwd and returns its sessionId.
func (c *Client) NewSession(ctx context.Context, cwd string) (string, error) {
	params := map[string]any{
		"cwd":        cwd,
		"mcpServers": []any{},
	}
	raw, err := c.call(ctx, "session/new", params)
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
	params := map[string]any{
		"sessionId": sessionID,
		"prompt": []map[string]string{
			{
				"type": "text",
				"text": text,
			},
		},
	}
	_, err := c.call(ctx, "session/prompt", params)
	return err
}

// Close terminates the ACP subprocess gracefully, escalating to SIGKILL after 5s.
func (c *Client) Close() error {
	var closeErr error
	c.once.Do(func() {
		_ = c.stdin.Close()
		if c.cmd.Process != nil {
			_ = c.cmd.Process.Signal(syscall.SIGTERM)
		}
		select {
		case err, ok := <-c.done:
			if ok {
				closeErr = err
			}
		case <-time.After(5 * time.Second):
			if c.cmd.Process != nil {
				_ = c.cmd.Process.Kill()
			}
			err, ok := <-c.done
			if ok {
				closeErr = err
			}
		}
	})
	return closeErr
}

func (c *Client) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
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

	wantID := strconv.FormatInt(id, 10)
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case err, ok := <-c.done:
			if !ok || err == nil {
				return nil, fmt.Errorf("acp process exited while waiting for %s", method)
			}
			return nil, fmt.Errorf("acp process exited while waiting for %s: %w", method, err)
		case item, ok := <-c.lines:
			if !ok {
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

			if env.Method != "" && hasNonNullID(env.ID) {
				if err := c.handleServerRequest(env); err != nil {
					return nil, err
				}
				continue
			}
			if env.Method != "" {
				continue
			}

			if matchID(env.ID, wantID) {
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
		Options []struct {
			OptionID string `json:"optionId"`
			Kind     string `json:"kind"`
		} `json:"options"`
	}
	if err := json.Unmarshal(raw, &params); err == nil && len(params.Options) > 0 {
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
	return map[string]any{
		"outcome": "cancelled",
	}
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
