// SPDX-License-Identifier: Apache-2.0

package acpclient

import (
	"context"
	"encoding/json"
	"errors"
	"time"
)

// DefaultSelfTurnQuiet is how long an agent that does not report the end of
// its self-started turns must be silent before such a turn counts as ended.
const DefaultSelfTurnQuiet = 30 * time.Second

// defaultCancelQuiet replaces the quiet period once the turn was cancelled.
const defaultCancelQuiet = time.Second

// AsyncTaskCapabilities are the client capabilities that make claude-agent-acp
// report background tasks, and the turns Claude Code starts by itself, as
// async_task_* session updates. Without them such a turn has no start or end
// marker. The adapter defines this extension under the name of the first client
// that used it.
//
// With backgroundSubagents, a prompt ends at the agent's result also while
// subagents that it started in the background still run; their output then
// arrives between turns, marked with the tool call that started them (see
// subagentOutput). Without it the adapter holds the prompt open until they
// end, so that nothing else can be prompted meanwhile.
func AsyncTaskCapabilities(backgroundSubagents bool) map[string]any {
	capabilities := []string{"asyncTasks"}
	if backgroundSubagents {
		capabilities = append(capabilities, "backgroundSubagents")
	}
	return map[string]any{
		"_meta": map[string]any{"jetbrains": map[string]any{"air": map[string]any{
			"version":      1,
			"capabilities": capabilities,
		}}},
	}
}

// maxSubagentTools bounds the tool calls of subagents that are remembered.
const maxSubagentTools = 1024

// SelfTurn describes a finished turn that the agent started without a prompt,
// for example because a background task ended.
type SelfTurn struct {
	Started time.Time
	Ended   time.Time // without an end marker: the last sign of activity
	Failed  bool      // the agent reported a failure, or exited
}

// BackgroundTask is work the agent reported as running outside of its turns.
type BackgroundTask struct {
	ID         string
	Type       string
	Name       string
	OutputFile string
}

// selfTurn is a turn in progress or not yet followed. The fields are guarded
// by Client.stateMu; info and exited are final once done is closed.
type selfTurn struct {
	info       SelfTurn
	exited     bool   // ended by the end of the agent's output
	id         string // async task id; "" if the agent gives no end marker
	openTools  map[string]struct{}
	cancelling bool
	quiet      *time.Timer
	activity   chan struct{}
	done       chan struct{}
}

// turnTracker finds self-started turns in the agent's output. All methods need
// Client.stateMu.
type turnTracker struct {
	quiet       time.Duration
	cancelQuiet time.Duration
	prompts     int         // session/prompt calls in flight
	current     *selfTurn   // running now
	queue       []*selfTurn // not yet followed, including current
	started     chan struct{}
	openID      string // turn that the agent reported as running, also during a prompt
	tasks       []BackgroundTask
	// subagentTools are the open tool calls of subagents: their updates do not
	// name the subagent again.
	subagentTools map[string]struct{}
}

// SetSelfTurnQuiet changes the quiet period (default DefaultSelfTurnQuiet).
func (c *Client) SetSelfTurnQuiet(d time.Duration) {
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	if d > 0 {
		c.turns.quiet = d
	}
}

// SelfTurnStarted is signalled when the agent starts a turn by itself. Check
// SelfTurnPending before waiting. It is nil for a nil Client.
func (c *Client) SelfTurnStarted() <-chan struct{} {
	if c == nil {
		return nil
	}
	return c.turns.started
}

// SelfTurnPending reports whether there is a self-started turn, running or
// ended, that FollowSelfTurn has not returned yet.
func (c *Client) SelfTurnPending() bool {
	if c == nil {
		return false
	}
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	return len(c.turns.queue) > 0
}

// BackgroundTasks returns the running background tasks the agent reported.
func (c *Client) BackgroundTasks() []BackgroundTask {
	if c == nil {
		return nil
	}
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	return append([]BackgroundTask(nil), c.turns.tasks...)
}

// FollowSelfTurn waits for the oldest pending self-started turn to end. Like
// PromptWithIdle it sends session/cancel when ctx ends or the turn stalls, and
// returns the same errors. Only after nil or ErrPromptCancelled is the session
// known to be usable.
func (c *Client) FollowSelfTurn(ctx context.Context, sessionID string, idleTimeout time.Duration) (SelfTurn, error) {
	c.stateMu.Lock()
	if len(c.turns.queue) == 0 {
		c.stateMu.Unlock()
		return SelfTurn{}, errors.New("no self-started acp turn")
	}
	t := c.turns.queue[0]
	c.stateMu.Unlock()

	cancelTurn := func() {
		_ = c.CancelSession(sessionID)
		c.stateMu.Lock()
		defer c.stateMu.Unlock()
		t.cancelling = true
		c.turns.armQuiet(c, t)
	}
	end := c.await(ctx, idleTimeout, t.activity, t.done, cancelTurn)

	c.stateMu.Lock()
	c.turns.end(t, time.Now(), true) // no-op unless it is being abandoned
	c.turns.remove(t)
	info, exited := t.info, t.exited
	c.stateMu.Unlock()

	switch {
	case end.idle:
		return info, ErrIdleTimeout
	case end.cancelled && end.finished && !exited:
		return info, ErrPromptCancelled
	case end.cancelled:
		return info, ctx.Err()
	case exited || !end.finished:
		return info, c.outputEnded("a self-started turn")
	}
	return info, nil
}

// observe updates the tracker from one agent message.
func (tr *turnTracker) observe(c *Client, method string, params json.RawMessage) {
	if method != "session/update" && method != "session/request_permission" {
		return
	}
	var p struct {
		ToolCall struct {
			Meta subagentMeta `json:"_meta"`
		} `json:"toolCall"`
		Update struct {
			Meta           subagentMeta `json:"_meta"`
			SessionUpdate  string       `json:"sessionUpdate"`
			ToolCallID     string       `json:"toolCallId"`
			Status         string       `json:"status"`
			AsyncTaskID    string       `json:"asyncTaskId"`
			TaskType       string       `json:"taskType"`
			Name           string       `json:"name"`
			State          string       `json:"state"`
			OutputFilePath string       `json:"outputFilePath"`
		} `json:"update"`
	}
	if json.Unmarshal(params, &p) != nil && method == "session/update" {
		return
	}
	u := p.Update
	now := time.Now()
	subagent := tr.subagentOutput(method, p.ToolCall.Meta, u.Meta, u.SessionUpdate, u.ToolCallID, u.Status)

	switch u.SessionUpdate {
	case "async_task_spawned":
		if u.TaskType != "turn" {
			tr.tasks = append(tr.tasks, BackgroundTask{ID: u.AsyncTaskID, Type: u.TaskType, Name: u.Name, OutputFile: u.OutputFilePath})
			break
		}
		tr.openID = u.AsyncTaskID
		if tr.current != nil {
			tr.current.id = u.AsyncTaskID
		} else if tr.prompts == 0 {
			tr.begin(u.AsyncTaskID, now)
		}
	case "async_task_progress", "async_task_state_update":
		for i := range tr.tasks {
			if tr.tasks[i].ID != u.AsyncTaskID {
				continue
			}
			if u.OutputFilePath != "" {
				tr.tasks[i].OutputFile = u.OutputFilePath
			}
			if terminalState(u.State) {
				tr.tasks = append(tr.tasks[:i], tr.tasks[i+1:]...)
			}
			break
		}
		if terminalState(u.State) && u.AsyncTaskID == tr.openID {
			tr.openID = ""
			if tr.current != nil && tr.current.id == u.AsyncTaskID {
				tr.current.info.Failed = u.State == "failed"
				tr.end(tr.current, now, false)
			}
		}
	}

	if tr.prompts > 0 || subagent {
		return // the output belongs to the prompt, or to a subagent
	}
	if tr.current == nil {
		// Only output of the model starts a turn. Usage, titles, command lists
		// and output of background tasks also arrive while the agent is idle.
		switch {
		case method == "session/request_permission":
		case u.SessionUpdate == "agent_message_chunk", u.SessionUpdate == "agent_thought_chunk", u.SessionUpdate == "tool_call":
		default:
			return
		}
		tr.begin("", now)
	}
	t := tr.current
	t.info.Ended = now
	if u.SessionUpdate == "tool_call" || u.SessionUpdate == "tool_call_update" {
		if u.Status == "completed" || u.Status == "failed" {
			delete(t.openTools, u.ToolCallID)
		} else if u.SessionUpdate == "tool_call" {
			t.openTools[u.ToolCallID] = struct{}{}
		}
	}
	signal(t.activity)
	tr.armQuiet(c, t)
}

// subagentMeta is the part of an update's _meta that names the tool call
// (Agent) of the subagent that produced it.
type subagentMeta struct {
	ClaudeCode struct {
		ParentToolUseID string `json:"parentToolUseId"`
	} `json:"claudeCode"`
}

// subagentOutput reports whether an agent message is output of a subagent,
// and keeps track of the subagents' open tool calls. Such output neither
// starts nor extends a turn: a background subagent runs on between turns (see
// AsyncTaskCapabilities), and its end starts a turn of its own.
func (tr *turnTracker) subagentOutput(method string, requestMeta, updateMeta subagentMeta, kind, toolCallID, status string) bool {
	if method == "session/request_permission" {
		return requestMeta.ClaudeCode.ParentToolUseID != ""
	}
	_, known := tr.subagentTools[toolCallID]
	if updateMeta.ClaudeCode.ParentToolUseID == "" && (!known || toolCallID == "") {
		return false
	}
	switch {
	case kind != "tool_call" && kind != "tool_call_update":
	case status == "completed" || status == "failed":
		delete(tr.subagentTools, toolCallID)
	case !known && toolCallID != "":
		if tr.subagentTools == nil || len(tr.subagentTools) >= maxSubagentTools {
			tr.subagentTools = map[string]struct{}{}
		}
		tr.subagentTools[toolCallID] = struct{}{}
	}
	return true
}

func terminalState(s string) bool { return s == "completed" || s == "failed" || s == "stopped" }

func (tr *turnTracker) begin(id string, now time.Time) {
	t := &selfTurn{
		info:      SelfTurn{Started: now, Ended: now},
		id:        id,
		openTools: map[string]struct{}{},
		activity:  make(chan struct{}, 1),
		done:      make(chan struct{}),
	}
	tr.current = t
	tr.queue = append(tr.queue, t)
	signal(tr.started)
}

// end finishes t if it is running.
func (tr *turnTracker) end(t *selfTurn, at time.Time, failed bool) {
	if t == nil || tr.current != t {
		return
	}
	if t.quiet != nil {
		t.quiet.Stop()
	}
	t.info.Ended = at
	t.info.Failed = t.info.Failed || failed
	tr.current = nil
	close(t.done)
}

func (tr *turnTracker) remove(t *selfTurn) {
	for i, q := range tr.queue {
		if q == t {
			tr.queue = append(tr.queue[:i], tr.queue[i+1:]...)
			return
		}
	}
}

// armQuiet restarts the quiet period of a turn without an end marker. It does
// not run while a tool call is open.
func (tr *turnTracker) armQuiet(c *Client, t *selfTurn) {
	if t.quiet != nil {
		t.quiet.Stop()
		t.quiet = nil
	}
	if tr.current != t || t.id != "" || len(t.openTools) > 0 {
		return
	}
	d := tr.quiet
	if t.cancelling {
		d = min(d, tr.cancelQuiet)
	}
	var timer *time.Timer
	timer = time.AfterFunc(d, func() {
		c.stateMu.Lock()
		defer c.stateMu.Unlock()
		if t.quiet == timer { // else re-armed meanwhile
			tr.end(t, t.info.Ended, false)
		}
	})
	t.quiet = timer
}

// promptStarted notes a session/prompt. The agent takes the prompt into a turn
// that is still running, so that turn is now part of the prompt.
func (tr *turnTracker) promptStarted() {
	tr.prompts++
	if t := tr.current; t != nil {
		tr.end(t, time.Now(), false)
		tr.remove(t)
	}
}

// promptEnded notes the end of a session/prompt. A turn that the agent still
// reports as running goes on without it.
func (tr *turnTracker) promptEnded() {
	tr.prompts--
	if tr.prompts == 0 && tr.openID != "" && tr.current == nil {
		tr.begin(tr.openID, time.Now())
	}
}

// outputEnded ends everything: the agent exited or cannot be read any more.
func (tr *turnTracker) outputEnded() {
	tr.openID = ""
	tr.tasks = nil
	tr.subagentTools = nil
	if t := tr.current; t != nil {
		t.exited = true
		tr.end(t, time.Now(), true)
	}
}

func signal(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}
