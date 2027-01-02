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
	"slices"
	"strconv"
	"strings"

	"github.com/Work-Fort/Adjutant/acp/internal/auth"
	"github.com/Work-Fort/Adjutant/acp/internal/config"
	"github.com/Work-Fort/Adjutant/acp/internal/guard"
	"github.com/Work-Fort/Adjutant/acp/internal/toolfs"
	"github.com/Work-Fort/Adjutant/acp/internal/watch"
	"github.com/Work-Fort/Adjutant/acp/internal/worker"
)

// preToolUsePayload is the input of a preToolUse hook: Claude Code's
// (tool_name, tool_input), also sent by the Grok Build CLI, or the Copilot CLI's (toolName, toolArgs, where
// toolArgs is an object or a JSON-encoded one).
type preToolUsePayload struct {
	ToolName  string `json:"tool_name"`
	ToolInput struct {
		Command string `json:"command"`
	} `json:"tool_input"`

	CopilotToolName string          `json:"toolName"`
	CopilotToolArgs json.RawMessage `json:"toolArgs"`

	// The Grok Build CLI sends its tool call in tool_name and tool_input, and
	// says here whether it cut the input.
	GrokInputTruncated bool `json:"toolInputTruncated"`

	// AgyToolCall is the input of agy's hook: the shell command is in
	// toolCall.args.CommandLine. The name of the tool is not known for sure,
	// so the usual fields are tried.
	AgyToolCall *struct {
		Name     string `json:"name"`
		ToolName string `json:"toolName"`
		Args     struct {
			CommandLine *string `json:"CommandLine"`
		} `json:"args"`
	} `json:"toolCall"`
}

// copilotShellTools are the Copilot CLI tools that run a shell command.
var copilotShellTools = []string{"bash", "shell", "powershell", "run_shell_command"}

// grokShellTools are the Grok Build CLI tools that run a shell command, besides
// "bash", which is handled like Claude Code's.
var grokShellTools = []string{"run_terminal_command", "run_terminal_cmd", "monitor"}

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
	copilot := payload.ToolName == "" && payload.CopilotToolName != ""
	agy := payload.ToolName == "" && !copilot && payload.AgyToolCall != nil
	grok := slices.Contains(grokShellTools, strings.ToLower(strings.TrimSpace(payload.ToolName)))
	var command, reason string
	switch {
	case grok:
		// The CLI goes ahead when a hook fails, so what cannot be checked is
		// denied in words.
		command = payload.ToolInput.Command
		if payload.GrokInputTruncated {
			reason = "Blocked by Adjutant bash guardrail: the command is too long to check; write it to a file first"
		} else if strings.TrimSpace(command) == "" {
			reason = "Blocked by Adjutant bash guardrail: cannot read the command of the shell tool"
		}
	case agy:
		call := payload.AgyToolCall
		for _, name := range []string{call.Name, call.ToolName} {
			if name != "" && !strings.EqualFold(strings.TrimSpace(name), "run_command") {
				return writeAgyDecision(stdout, "")
			}
		}
		if call.Args.CommandLine == nil {
			reason = "Blocked by Adjutant bash guardrail: cannot read the command of the shell tool"
		} else {
			command = *call.Args.CommandLine
		}
	case copilot:
		if !slices.Contains(copilotShellTools, strings.ToLower(strings.TrimSpace(payload.CopilotToolName))) {
			return 0
		}
		var ok bool
		if command, ok = copilotCommand(payload.CopilotToolArgs); !ok {
			reason = "Blocked by Adjutant bash guardrail: cannot read the command of the shell tool"
		}
	case strings.EqualFold(strings.TrimSpace(payload.ToolName), "Bash"):
		command = payload.ToolInput.Command
	default:
		return 0
	}

	if reason == "" {
		if err := guard.CheckBashCommand(command); err != nil {
			reason = "Blocked by Adjutant bash guardrail: " + err.Error()
		} else if guard.RunsTransition(command, worker.HandInTransition(getenv)) {
			reason = askHandInGate(getenv(watch.HandInSocketEnv), stderr)
		}
	}
	if agy {
		return writeAgyDecision(stdout, reason)
	}
	if reason == "" {
		return 0
	}
	if grok {
		return writeAgyDecision(stdout, reason) // the same form of a denial
	}
	var resp any
	if copilot {
		resp = map[string]string{
			"permissionDecision":       "deny",
			"permissionDecisionReason": reason,
		}
	} else {
		resp = map[string]any{
			"hookSpecificOutput": map[string]string{
				"hookEventName":            "PreToolUse",
				"permissionDecision":       "deny",
				"permissionDecisionReason": reason,
			},
		}
	}
	enc, encErr := json.Marshal(resp)
	if encErr != nil {
		_, _ = fmt.Fprintln(stderr, reason)
		return 2
	}
	_, _ = stdout.Write(append(enc, '\n'))
	return 0
}

// writeAgyDecision prints agy's answer: an explicit allow, or a deny with
// the reason.
func writeAgyDecision(stdout io.Writer, reason string) int {
	resp := map[string]string{"decision": "allow"}
	if reason != "" {
		resp = map[string]string{"decision": "deny", "reason": reason}
	}
	enc, _ := json.Marshal(resp)
	_, _ = stdout.Write(append(enc, '\n'))
	return 0
}

// agyHookName is our entry in agy's hooks.json.
const agyHookName = "adjutant-guard"

func agyHooksPath(geminiDir string) string {
	return filepath.Join(geminiDir, "config", "hooks.json")
}

// ensureAgyHooks writes agy's PreToolUse hook that runs `<selfBin>
// --guard-bash` into <geminiDir>/config/hooks.json. Only our own entry is
// written; the others stay. A file that is not a JSON object is left alone.
func ensureAgyHooks(geminiDir, selfBin string) error {
	_, err := agyHooksOp.Do(hooksRequest{Dir: geminiDir, SelfBin: selfBin})
	return err
}

// The settings and guard hooks are in folders of the provider CLI, which runs
// as the tool user, so they are written by toolfs operations.
type hooksRequest struct{ Dir, SelfBin string }

type claudeSettingsRequest struct {
	Dir, SelfBin                   string
	DefaultTimeoutMS, MaxTimeoutMS int
	Overlay                        map[string]any
	ContextWindow                  int
}

var (
	agyHooksOp = toolfs.NewOp("hooks.agy", func(r hooksRequest) (bool, error) {
		return true, writeAgyHooks(r.Dir, r.SelfBin)
	})
	copilotHooksOp = toolfs.NewOp("hooks.copilot", func(r hooksRequest) (bool, error) {
		return true, writeCopilotHooks(r.Dir, r.SelfBin)
	})
	grokHooksOp = toolfs.NewOp("hooks.grok", func(r hooksRequest) (bool, error) {
		return true, writeGrokHooks(r.Dir, r.SelfBin)
	})
	claudeSettingsOp = toolfs.NewOp("settings.claude", func(r claudeSettingsRequest) (bool, error) {
		return true, writeClaudeSettings(r)
	})
)

func writeAgyHooks(geminiDir, selfBin string) error {
	if strings.TrimSpace(geminiDir) == "" {
		return nil
	}
	path := agyHooksPath(geminiDir)
	dir := filepath.Dir(path)
	existingRaw, readErr := toolfs.ReadOwn(path)
	root := make(map[string]any)
	if readErr == nil {
		if trimmed := bytes.TrimSpace(existingRaw); len(trimmed) > 0 {
			if err := json.Unmarshal(trimmed, &root); err != nil || root == nil {
				return fmt.Errorf("%s is not a JSON object, left as it is", path)
			}
		}
	} else if !errors.Is(readErr, os.ErrNotExist) {
		return fmt.Errorf("read %s: %w", path, readErr)
	}
	root[agyHookName] = map[string]any{
		"PreToolUse": []any{map[string]any{
			"matcher": "run_command",
			"hooks": []any{map[string]any{
				"type":    "command",
				"command": guardSelfBin(selfBin) + " --guard-bash",
				"timeout": 20, // the runner can post the hand-in report (at most 10 s) first
			}},
		}},
	}
	encoded, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return fmt.Errorf("encode %s: %w", path, err)
	}
	encoded = append(encoded, '\n')
	if readErr == nil && bytes.Equal(existingRaw, encoded) {
		return nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return auth.WriteFileAtomic(path, encoded, 0o600)
}

// copilotCommand returns the command in the toolArgs of a Copilot CLI shell
// tool, an object or a JSON string holding one.
func copilotCommand(raw json.RawMessage) (string, bool) {
	var encoded string
	if json.Unmarshal(raw, &encoded) == nil {
		raw = json.RawMessage(encoded)
	}
	var args struct {
		Command *string `json:"command"`
	}
	if err := json.Unmarshal(raw, &args); err != nil || args.Command == nil {
		return "", false
	}
	return *args.Command, true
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

// guardSelfBin returns selfBin, or this executable if it is "".
func guardSelfBin(selfBin string) string {
	if strings.TrimSpace(selfBin) != "" {
		return selfBin
	}
	if exe, err := os.Executable(); err == nil && exe != "" {
		return exe
	}
	return "/usr/local/bin/adjutant-acp"
}

// copilotHookFile is the file in COPILOT_HOME/hooks with the guard hook.
const copilotHookFile = "adjutant-guard.json"

// ensureCopilotHooks writes the Copilot CLI's preToolUse hook that runs
// `<selfBin> --guard-bash`, a second guard after session/request_permission:
// the CLI can run tools without asking for a permission. Other entries of the
// file stay.
func ensureCopilotHooks(copilotConfigDir, selfBin string) error {
	_, err := copilotHooksOp.Do(hooksRequest{Dir: copilotConfigDir, SelfBin: selfBin})
	return err
}

func writeCopilotHooks(copilotConfigDir, selfBin string) error {
	if strings.TrimSpace(copilotConfigDir) == "" {
		return nil
	}
	guardCmd := guardSelfBin(selfBin) + " --guard-bash"
	dir := filepath.Join(copilotConfigDir, "hooks")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	path := filepath.Join(dir, copilotHookFile)
	existingRaw, readErr := toolfs.ReadOwn(path)
	root := make(map[string]any)
	if readErr == nil {
		if trimmed := bytes.TrimSpace(existingRaw); len(trimmed) > 0 {
			if err := json.Unmarshal(trimmed, &root); err != nil || root == nil {
				root = make(map[string]any) // the file is ours; replace it
			}
		}
	} else if !errors.Is(readErr, os.ErrNotExist) {
		return fmt.Errorf("read %s: %w", path, readErr)
	}
	root["version"] = 1
	hooksMap := ensureStringAnyMap(root, "hooks")
	desired := map[string]any{
		"type":       "command",
		"bash":       guardCmd,
		"timeoutSec": 20, // the runner can post the hand-in report (at most 10 s) first
	}
	var list []any
	if existing, ok := hooksMap["preToolUse"].([]any); ok {
		list = existing
	}
	replaced := false
	for i, raw := range list {
		entry, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if cmd, _ := entry["bash"].(string); strings.Contains(cmd, "--guard-bash") {
			list[i] = desired
			replaced = true
			break
		}
	}
	if !replaced {
		list = append(list, desired)
	}
	hooksMap["preToolUse"] = list

	encoded, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return fmt.Errorf("encode %s: %w", path, err)
	}
	encoded = append(encoded, '\n')
	if readErr == nil && bytes.Equal(existingRaw, encoded) {
		return nil
	}
	return auth.WriteFileAtomic(path, encoded, 0o600)
}

// grokHookFile is the file in GROK_HOME/hooks with the guard hook.
const grokHookFile = "adjutant-guard.json"

// ensureGrokHooks writes the Grok Build CLI's PreToolUse hook that runs
// `<selfBin> --guard-bash`. The file is the runner's own: it is replaced as a
// whole, and other files in the folder stay.
func ensureGrokHooks(grokConfigDir, selfBin string) error {
	_, err := grokHooksOp.Do(hooksRequest{Dir: grokConfigDir, SelfBin: selfBin})
	return err
}

func writeGrokHooks(grokConfigDir, selfBin string) error {
	if strings.TrimSpace(grokConfigDir) == "" {
		return errors.New("no config folder")
	}
	dir := filepath.Join(grokConfigDir, "hooks")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	encoded, err := json.MarshalIndent(map[string]any{"hooks": map[string]any{
		"PreToolUse": []any{map[string]any{
			"matcher": "Bash|" + strings.Join(grokShellTools, "|"),
			"hooks": []any{map[string]any{
				"type":    "command",
				"command": guardSelfBin(selfBin) + " --guard-bash",
				"timeout": 20, // the runner can post the hand-in report (at most 10 s) first
			}},
		}},
	}}, "", "  ")
	if err != nil {
		return err
	}
	encoded = append(encoded, '\n')
	path := filepath.Join(dir, grokHookFile)
	if existing, err := toolfs.ReadOwn(path); err == nil && bytes.Equal(existing, encoded) {
		return nil
	}
	return auth.WriteFileAtomic(path, encoded, 0o600)
}

// claudeCleanupPeriodDays is the cleanupPeriodDays that Adjutant writes into
// Claude Code's settings.json (about 270 years). Claude Code deletes the
// transcripts older than that many days whenever it starts (30 by default).
// Never 0: the bundled Claude Code rejects values below 1 ("To keep
// transcripts for a long time, set a large number"), and older versions took
// 0 as "save no transcripts at all".
const claudeCleanupPeriodDays = 100000

// ensureClaudeSettings merges overlay (may be nil) into settings.json of
// claudeConfigDir, then the bash timeouts (unless the overlay sets them),
// cleanupPeriodDays (always claudeCleanupPeriodDays) and the `<selfBin>
// --guard-bash` PreToolUse hook. The file is only written when
// it changes.
func ensureClaudeSettings(claudeConfigDir, selfBin string, defaultTimeoutMS, maxTimeoutMS int, overlay map[string]any, contextWindow int) error {
	_, err := claudeSettingsOp.Do(claudeSettingsRequest{
		Dir: claudeConfigDir, SelfBin: selfBin,
		DefaultTimeoutMS: defaultTimeoutMS, MaxTimeoutMS: maxTimeoutMS,
		Overlay: overlay, ContextWindow: contextWindow,
	})
	return err
}

func writeClaudeSettings(r claudeSettingsRequest) error {
	claudeConfigDir, selfBin, overlay := r.Dir, r.SelfBin, r.Overlay
	defaultTimeoutMS, maxTimeoutMS, contextWindow := r.DefaultTimeoutMS, r.MaxTimeoutMS, r.ContextWindow
	if strings.TrimSpace(claudeConfigDir) == "" {
		return nil
	}
	selfBin = guardSelfBin(selfBin)

	settingsPath := filepath.Join(claudeConfigDir, "settings.json")
	existingRaw, readErr := toolfs.ReadOwn(settingsPath)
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

	mergeJSONObject(root, overlay)
	overlayEnv, _ := overlay["env"].(map[string]any)

	envMap := ensureStringAnyMap(root, "env")
	if _, set := overlayEnv["BASH_DEFAULT_TIMEOUT_MS"]; !set && defaultTimeoutMS > 0 {
		envMap["BASH_DEFAULT_TIMEOUT_MS"] = strconv.Itoa(defaultTimeoutMS)
	}
	if _, set := overlayEnv["BASH_MAX_TIMEOUT_MS"]; !set && maxTimeoutMS > 0 {
		envMap["BASH_MAX_TIMEOUT_MS"] = strconv.Itoa(maxTimeoutMS)
	}

	// An env entry of settings.json would win over the variable that carries
	// Hive's window to Claude Code (see prepareAgent), so Hive's value drops it.
	if contextWindow > 0 {
		delete(envMap, config.ClaudeContextWindowEnv)
	}

	// After the overlay, so that neither it nor settings.json can make
	// Claude Code delete conversations when it starts.
	root["cleanupPeriodDays"] = claudeCleanupPeriodDays

	// After the overlay, so that it cannot drop the guard.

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

// mergeJSONObject deep-merges src into dst: objects merge recursively, other
// values of src (scalars, arrays, null) replace those of dst. Values are
// copied, so later changes of dst do not change src.
func mergeJSONObject(dst, src map[string]any) {
	for k, v := range src {
		if srcObj, ok := v.(map[string]any); ok {
			if dstObj, ok := dst[k].(map[string]any); ok && dstObj != nil {
				mergeJSONObject(dstObj, srcObj)
				continue
			}
		}
		dst[k] = cloneJSONValue(v)
	}
}

func cloneJSONValue(v any) any {
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, e := range t {
			out[k] = cloneJSONValue(e)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, e := range t {
			out[i] = cloneJSONValue(e)
		}
		return out
	default:
		return v
	}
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
		"timeout":   20, // the runner can post the hand-in report (at most 10 s) first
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

// claudeContextWindowLog says which context window applies to Claude Code
// and where it comes from.
func claudeContextWindowLog(cfg config.Config) string {
	switch {
	case cfg.ClaudeContextWindow <= 0:
		return "adjutant-acp: claude context window: Claude Code's own default for the model (the Hive profile has no settings.context_window)"
	case cfg.ClaudeContextWindowRaised:
		return fmt.Sprintf("adjutant-acp: claude context window: %d tokens (Hive profile settings.context_window, raised to Claude Code's minimum); Claude Code limits it to the model's size", cfg.ClaudeContextWindow)
	default:
		return fmt.Sprintf("adjutant-acp: claude context window: %d tokens (Hive profile settings.context_window); Claude Code limits it to the model's size", cfg.ClaudeContextWindow)
	}
}
