// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/Work-Fort/Adjutant/acp/internal/config"
	"github.com/Work-Fort/Adjutant/acp/internal/network"
	"github.com/Work-Fort/Adjutant/acp/internal/workrecord"
)

// redactRecord is replaced by tests.
var redactRecord = network.Redact

// newWorkRecord returns the record of a worker, or nil if it is turned off.
func newWorkRecord(cfg config.Config) *workrecord.Recorder {
	if !cfg.WorkerRecord {
		return nil
	}
	return workrecord.New(workrecord.Options{
		Prefix:    "adjutant-acp: worker: record: ",
		Workspace: cfg.Workspace,
		Redact:    redactRecord,
	})
}

// addRecordSecrets tells the record which secrets cfg has. The ones in the
// environment it finds by itself.
func addRecordSecrets(record *workrecord.Recorder, cfg config.Config) {
	record.AddSecrets(
		[]string{cfg.AnthropicAPIKey, cfg.HiveToken},
		[]string{
			cfg.ClaudeCredentialsFile, filepath.Join(cfg.ClaudeConfigDir, ".credentials.json"),
			cfg.GeminiTokenFile, cfg.AgyTokenPath(), cfg.AuthSentinel,
			cfg.GitTokenFile, cfg.GitSSHKeyFile, cfg.HiveTLS.KeyFile,
		})
}

// maxReadTools bounds the tool calls an updateReader follows at a time.
const maxReadTools = 256

// updateReader turns the session updates of one agent process into calls of the
// record. The fields were checked with claude-agent-acp 0.118.0 and agy 1.5.31:
//
//   - Both name the tool in `name` and give commands the kind "execute".
//   - The command is in `rawInput`: `command` (claude) or `CommandLine` (agy).
//     claude sends it in the first tool_call_update, for a subagent in tool_call.
//   - agy has the exit code in `rawOutput.exit_code` and reports a command that
//     exited with another code than 0 as completed.
//   - claude reports it as failed, and the code is only in the text: "Exit code
//     N" in a code block. Other failures, such as a refused command, have none.
//   - claude completes a command that goes on in the background at once, marked
//     with `_meta.jetbrains.air.asyncTasks.backgrounded`. Its end is an
//     async_task_state_update, and code and output are in its output file.
//   - agy reports the end of such a command on the tool call.
//
// It is used by one goroutine only.
type updateReader struct {
	ctx    context.Context
	record *workrecord.Recorder
	client int64
	tools  map[string]*toolCall // commands, by session and tool call id
	tasks  map[string]*asyncTask
}

type toolCall struct {
	id         string // for the record
	output     string
	background bool
}

type asyncTask struct {
	tool  string // key in tools
	file  string
	state string // once it ended
}

var updateReaders atomic.Int64

func newUpdateReader(ctx context.Context, record *workrecord.Recorder) *updateReader {
	return &updateReader{
		ctx: ctx, record: record, client: updateReaders.Add(1),
		tools: map[string]*toolCall{}, tasks: map[string]*asyncTask{},
	}
}

type sessionUpdate struct {
	SessionID string `json:"sessionId"`
	Update    struct {
		Kind       string          `json:"sessionUpdate"`
		Content    json.RawMessage `json:"content"`
		ToolCallID string          `json:"toolCallId"`
		Name       string          `json:"name"`
		ToolKind   string          `json:"kind"`
		Status     string          `json:"status"`
		RawInput   json.RawMessage `json:"rawInput"`
		Args       json.RawMessage `json:"args"`
		RawOutput  json.RawMessage `json:"rawOutput"`

		AsyncTaskID    string `json:"asyncTaskId"`
		TaskType       string `json:"taskType"`
		State          string `json:"state"`
		OutputFilePath string `json:"outputFilePath"`

		Meta json.RawMessage `json:"_meta"`
	} `json:"update"`
}

type updateMeta struct {
	ClaudeCode struct {
		ParentToolUseID string `json:"parentToolUseId"` // of a subagent
		Kind            string `json:"kind"`            // "informational" for a message of the program
	} `json:"claudeCode"`
	JetBrains struct {
		Air struct {
			AsyncTasks struct {
				Backgrounded bool `json:"backgrounded"`
			} `json:"asyncTasks"`
		} `json:"air"`
	} `json:"jetbrains"`
}

func (u *updateReader) read(params json.RawMessage) {
	if u.ctx.Err() != nil {
		return // what ends now was ended by the shutdown
	}
	var p sessionUpdate
	if json.Unmarshal(params, &p) != nil {
		return
	}
	var meta updateMeta
	_ = json.Unmarshal(p.Update.Meta, &meta)
	key := p.SessionID + "/" + p.Update.ToolCallID

	switch p.Update.Kind {
	case "agent_message_chunk":
		if meta.ClaudeCode.ParentToolUseID == "" && meta.ClaudeCode.Kind != "informational" {
			u.record.Text(contentText(p.Update.Content))
		}
	case "tool_call":
		if meta.ClaudeCode.ParentToolUseID == "" {
			u.record.ToolCalled()
		}
		if (p.Update.ToolKind == "execute" || slices.Contains([]string{"Bash", "PowerShell", "run_command"}, p.Update.Name)) && len(u.tools) < maxReadTools {
			u.tools[key] = &toolCall{id: fmt.Sprintf("%d/%s", u.client, key)}
			u.record.Command(u.tools[key].id, "")
		}
		u.toolUpdate(key, &p, meta)
	case "tool_call_update":
		u.toolUpdate(key, &p, meta)
	case "async_task_spawned", "async_task_progress", "async_task_state_update":
		u.taskUpdate(key, &p)
	}
}

func (u *updateReader) toolUpdate(key string, p *sessionUpdate, meta updateMeta) {
	tool := u.tools[key]
	if tool == nil {
		return
	}
	for _, input := range []json.RawMessage{p.Update.RawInput, p.Update.Args} {
		if command := commandOf(input); command != "" {
			u.record.Command(tool.id, command)
			break
		}
	}
	if text := contentText(p.Update.Content); text != "" {
		tool.output = workrecord.Tail(text)
	}
	tool.background = tool.background || meta.JetBrains.Air.AsyncTasks.Backgrounded
	if p.Update.Status != "completed" && p.Update.Status != "failed" {
		return
	}
	if tool.background && p.Update.Status == "completed" {
		for id, task := range u.tasks {
			if task.tool == key && task.state != "" {
				u.endTask(id, task)
			}
		}
		return
	}

	res := workrecord.Result{Failed: p.Update.Status == "failed", Output: tool.output}
	if output, exit := rawOutput(p.Update.RawOutput); output != "" || exit != nil {
		res.Exit = exit
		if output != "" {
			res.Output = workrecord.Tail(output)
		}
	}
	if res.Exit == nil && res.Failed {
		res.Exit = codeIn(claudeExitCode, contentText(p.Update.Content))
	}
	u.record.CommandEnded(tool.id, res)
	delete(u.tools, key)
}

func (u *updateReader) taskUpdate(key string, p *sessionUpdate) {
	task := u.tasks[p.Update.AsyncTaskID]
	if task == nil {
		if p.Update.Kind != "async_task_spawned" || p.Update.TaskType == "turn" || u.tools[key] == nil || len(u.tasks) >= maxReadTools {
			return
		}
		task = &asyncTask{tool: key}
		u.tasks[p.Update.AsyncTaskID] = task
	}
	if p.Update.OutputFilePath != "" {
		task.file = p.Update.OutputFilePath
	}
	switch p.Update.State {
	case "completed", "failed", "stopped":
		task.state = p.Update.State
		// Otherwise the tool call has not been reported as a background one yet.
		if tool := u.tools[task.tool]; tool == nil || tool.background {
			u.endTask(p.Update.AsyncTaskID, task)
		}
	}
}

// endTask reports the end of a command that ran in the background.
func (u *updateReader) endTask(id string, task *asyncTask) {
	delete(u.tasks, id)
	tool := u.tools[task.tool]
	if tool == nil {
		return
	}
	delete(u.tools, task.tool)
	res := workrecord.Result{Failed: task.state == "failed"}
	if task.file != "" {
		res.Output = workrecord.ReadTail(task.file)
	}
	if task.state != "stopped" {
		res.Exit = codeIn(claudeBackgroundExitCode, res.Output)
	}
	if res.Exit == nil && task.state == "completed" {
		res.Exit = new(int)
	}
	u.record.CommandEnded(tool.id, res)
}

var (
	claudeExitCode           = regexp.MustCompile("^(?:`{3,}[a-z]*\n)?Exit code (\\d+)(?:\n|$)")
	claudeBackgroundExitCode = regexp.MustCompile(`\n\[exited with code (\d+)\]\s*$`)
)

func codeIn(re *regexp.Regexp, text string) *int {
	if m := re.FindStringSubmatch(text); m != nil {
		if code, err := strconv.Atoi(m[1]); err == nil {
			return &code
		}
	}
	return nil
}

// commandOf returns the command in the input of a tool call, or "".
func commandOf(input json.RawMessage) string {
	var v struct {
		Command     any `json:"command"`
		CommandLine any `json:"CommandLine"`
	}
	if len(input) == 0 || json.Unmarshal(input, &v) != nil {
		return ""
	}
	for _, c := range []any{v.Command, v.CommandLine} {
		if s, ok := c.(string); ok && s != "" {
			return s
		}
	}
	return ""
}

// rawOutput reads agy's output object, or a plain text.
func rawOutput(raw json.RawMessage) (output string, exit *int) {
	var v struct {
		Output   string `json:"output"`
		ExitCode *int   `json:"exit_code"`
	}
	if len(raw) == 0 || json.Unmarshal(raw, &output) == nil || json.Unmarshal(raw, &v) != nil {
		return output, nil
	}
	return v.Output, v.ExitCode
}

// contentText returns the text of a content block or of a list of them, which
// tool calls wrap once more.
func contentText(raw json.RawMessage) string {
	type block struct {
		Text    string `json:"text"`
		Content struct {
			Text string `json:"text"`
		} `json:"content"`
	}
	var one block
	if len(raw) == 0 || json.Unmarshal(raw, &one) == nil {
		return one.Text
	}
	var list []block
	_ = json.Unmarshal(raw, &list)
	var texts []string
	for _, b := range list {
		if t := b.Text + b.Content.Text; t != "" {
			texts = append(texts, t)
		}
	}
	return strings.Join(texts, "\n")
}
