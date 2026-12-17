// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/Work-Fort/Adjutant/acp/internal/auth"
	"github.com/Work-Fort/Adjutant/acp/internal/guard"
	"github.com/Work-Fort/Adjutant/acp/internal/watch"
)

type preToolUsePayload struct {
	ToolName  string `json:"tool_name"`
	ToolInput struct {
		Command string `json:"command"`
	} `json:"tool_input"`
}

func runGuardBash(stdin io.Reader, stdout, stderr io.Writer, getenv func(string) string) int {
	raw, err := io.ReadAll(io.LimitReader(stdin, 1<<20))
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "adjutant-acp --guard-bash: read stdin: %v\n", err)
		return 2
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return 0
	}

	var payload preToolUsePayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		_, _ = fmt.Fprintf(stderr, "adjutant-acp --guard-bash: invalid hook JSON: %v\n", err)
		return 2
	}
	if !strings.EqualFold(strings.TrimSpace(payload.ToolName), "Bash") {
		return 0
	}

	reason := ""
	if err := guard.CheckBashCommand(payload.ToolInput.Command); err != nil {
		reason = "Blocked by Adjutant bash guardrail: " + err.Error()
	} else if guard.IsHandIn(payload.ToolInput.Command) {
		reason = askHandInGate(getenv(watch.HandInSocketEnv), stderr)
	}
	if reason == "" {
		return 0
	}
	resp := map[string]any{
		"hookSpecificOutput": map[string]string{
			"hookEventName":            "PreToolUse",
			"permissionDecision":       "deny",
			"permissionDecisionReason": reason,
		},
	}
	enc, encErr := json.Marshal(resp)
	if encErr != nil {
		_, _ = fmt.Fprintln(stderr, reason)
		return 2
	}
	_, _ = stdout.Write(append(enc, '\n'))
	return 0
}

// askHandInGate asks the worker's runner on its socket whether the hand-in is
// held, and returns why ("" to go ahead). Without a runner to ask (not a
// worker, or the runner does not answer), the hand-in goes ahead.
func askHandInGate(socket string, stderr io.Writer) string {
	if strings.TrimSpace(socket) == "" {
		return ""
	}
	reason, err := watch.AskHandInGate(socket)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "adjutant-acp --guard-bash: cannot ask the runner about the hand-in, letting it go ahead: %v\n", err)
		return ""
	}
	return reason
}

func ensureClaudeSettings(claudeConfigDir, selfBin string, defaultTimeoutMS, maxTimeoutMS int) error {
	if strings.TrimSpace(claudeConfigDir) == "" {
		return nil
	}
	if strings.TrimSpace(selfBin) == "" {
		if exe, err := os.Executable(); err == nil && exe != "" {
			selfBin = exe
		} else {
			selfBin = "/usr/local/bin/adjutant-acp"
		}
	}

	settingsPath := filepath.Join(claudeConfigDir, "settings.json")
	existingRaw, readErr := os.ReadFile(settingsPath)
	root := make(map[string]any)
	if readErr == nil {
		if trimmed := bytes.TrimSpace(existingRaw); len(trimmed) > 0 {
			if err := json.Unmarshal(trimmed, &root); err != nil {
				return fmt.Errorf("parse %s: %w", settingsPath, err)
			}
			if root == nil {
				root = make(map[string]any)
			}
		}
	} else if !errors.Is(readErr, os.ErrNotExist) {
		return fmt.Errorf("read %s: %w", settingsPath, readErr)
	}

	envMap := ensureStringAnyMap(root, "env")
	if defaultTimeoutMS > 0 {
		envMap["BASH_DEFAULT_TIMEOUT_MS"] = strconv.Itoa(defaultTimeoutMS)
	}
	if maxTimeoutMS > 0 {
		envMap["BASH_MAX_TIMEOUT_MS"] = strconv.Itoa(maxTimeoutMS)
	}

	hooksMap := ensureStringAnyMap(root, "hooks")
	upsertGuardBashHook(hooksMap, selfBin+" --guard-bash")

	encoded, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return fmt.Errorf("encode %s: %w", settingsPath, err)
	}
	encoded = append(encoded, '\n')
	if readErr == nil && bytes.Equal(existingRaw, encoded) {
		return nil
	}
	return auth.WriteFileAtomic(settingsPath, encoded, 0o600)
}

func ensureStringAnyMap(parent map[string]any, key string) map[string]any {
	if existing, ok := parent[key].(map[string]any); ok && existing != nil {
		return existing
	}
	created := make(map[string]any)
	parent[key] = created
	return created
}

func upsertGuardBashHook(hooksMap map[string]any, guardCmd string) {
	desiredHook := map[string]any{
		"type":      "command",
		"command":   guardCmd,
		"timeout":   10,
		"onFailure": "block",
	}

	var preList []any
	if existing, ok := hooksMap["PreToolUse"].([]any); ok {
		preList = existing
	}

	for _, entryRaw := range preList {
		entry, ok := entryRaw.(map[string]any)
		if !ok {
			continue
		}
		matcher, _ := entry["matcher"].(string)
		if matcher != "Bash" {
			continue
		}
		inner, _ := entry["hooks"].([]any)
		for i, hRaw := range inner {
			hMap, ok := hRaw.(map[string]any)
			if !ok {
				continue
			}
			cmd, _ := hMap["command"].(string)
			if strings.Contains(cmd, "--guard-bash") {
				inner[i] = desiredHook
				entry["hooks"] = inner
				return
			}
		}
		entry["hooks"] = append(inner, desiredHook)
		return
	}

	hooksMap["PreToolUse"] = append(preList, map[string]any{
		"matcher": "Bash",
		"hooks":   []any{desiredHook},
	})
}
