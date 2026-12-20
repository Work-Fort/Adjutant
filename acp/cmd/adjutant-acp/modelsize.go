// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Work-Fort/Adjutant/acp/internal/config"
	"github.com/Work-Fort/Adjutant/acp/internal/hive"
)

const (
	// modelSizeParallel is how many Claude Code processes read sizes at once.
	modelSizeParallel = 3
	// modelSizeTimeout bounds the read of one model.
	modelSizeTimeout = 45 * time.Second
)

// modelSizes reads the real context size of each model. A model that cannot be
// read is left out of the answer.
type modelSizes func(ctx context.Context, ids []string) map[string]int

// withSizes sets the context window of the models that have a size.
func withSizes(list []hive.PutModel, sizes map[string]int) {
	for i := range list {
		if n, ok := sizes[list[i].ID]; ok && n > 0 {
			n := n
			list[i].ContextWindow = &n
		}
	}
}

// claudeModelSizes reads the sizes from Claude Code itself: the control
// request behind getContextUsage() of the Agent SDK, which needs no prompt and
// no sign-in. It runs in a new empty config folder without Claude credentials
// and without an auto-compact window, so rawMaxTokens is the model's real size.
func claudeModelSizes(cfg config.Config) modelSizes {
	return func(ctx context.Context, ids []string) map[string]int {
		out := map[string]int{}
		var mu sync.Mutex
		var wg sync.WaitGroup
		sem := make(chan struct{}, modelSizeParallel)
		for _, id := range ids {
			wg.Add(1)
			sem <- struct{}{}
			go func(id string) {
				defer wg.Done()
				defer func() { <-sem }()
				mctx, cancel := context.WithTimeout(ctx, modelSizeTimeout)
				defer cancel()
				n, err := readClaudeModelSize(mctx, cfg, id)
				if err != nil {
					log.Printf("adjutant-acp: models: the size of %s could not be read, leaving it out: %v", id, err)
					return
				}
				mu.Lock()
				out[id] = n
				mu.Unlock()
			}(id)
		}
		wg.Wait()
		return out
	}
}

// claudeSizeDropEnv is removed from the environment of the size read, so that
// it neither signs in nor changes the window.
var claudeSizeDropEnv = []string{
	"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "CLAUDE_CODE_OAUTH_TOKEN",
	"CLAUDE_CODE_AUTO_COMPACT_WINDOW", "CLAUDE_CONFIG_DIR",
}

func readClaudeModelSize(ctx context.Context, cfg config.Config, model string) (int, error) {
	bin := cfg.ClaudeCodeExecutable
	if bin == "" {
		bin = "claude"
	}
	dir, err := os.MkdirTemp("", "adjutant-model-size-*")
	if err != nil {
		return 0, err
	}
	defer os.RemoveAll(dir)
	cfgDir := filepath.Join(dir, "claude-config")
	if err := os.Mkdir(cfgDir, 0o700); err != nil {
		return 0, err
	}
	cmd := exec.CommandContext(ctx, bin, "-p", "--input-format", "stream-json", "--output-format", "stream-json", "--verbose", "--model", model)
	cmd.Dir = dir
	cmd.Env = append(slices.DeleteFunc(os.Environ(), func(kv string) bool {
		name, _, _ := strings.Cut(kv, "=")
		return slices.Contains(claudeSizeDropEnv, name)
	}), "CLAUDE_CONFIG_DIR="+cfgDir, "DBUS_SESSION_BUS_ADDRESS=unix:path=/nonexistent", "GIT_TERMINAL_PROMPT=0")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	// exec kills the group only while the process is not yet waited for.
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 2 * time.Second
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return 0, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return 0, err
	}
	if err := cmd.Start(); err != nil {
		return 0, err
	}
	defer func() {
		_ = stdin.Close()
		// Not yet waited for, so the process ID is still ours.
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		_ = cmd.Wait()
	}()
	if _, err := io.WriteString(stdin, `{"type":"control_request","request_id":"size","request":{"subtype":"get_context_usage"}}`+"\n"); err != nil {
		return 0, err
	}
	return parseClaudeSize(ctx, stdout)
}

// parseClaudeSize reads stream-json lines until the answer to the request.
func parseClaudeSize(ctx context.Context, r io.Reader) (int, error) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 1<<20), 16<<20)
	for sc.Scan() {
		var msg struct {
			Type     string `json:"type"`
			Response struct {
				Subtype   string `json:"subtype"`
				RequestID string `json:"request_id"`
				Error     string `json:"error"`
				Response  struct {
					RawMaxTokens int `json:"rawMaxTokens"`
				} `json:"response"`
			} `json:"response"`
		}
		if json.Unmarshal(sc.Bytes(), &msg) != nil || msg.Type != "control_response" || msg.Response.RequestID != "size" {
			continue
		}
		if msg.Response.Subtype != "success" {
			return 0, fmt.Errorf("claude code refused: %s", msg.Response.Error)
		}
		if msg.Response.Response.RawMaxTokens <= 0 {
			return 0, errors.New("claude code gave no rawMaxTokens")
		}
		return msg.Response.Response.RawMaxTokens, nil
	}
	if ctx.Err() != nil {
		return 0, ctx.Err()
	}
	if err := sc.Err(); err != nil {
		return 0, err
	}
	return 0, errors.New("claude code ended without an answer")
}
