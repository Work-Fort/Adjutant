// SPDX-License-Identifier: Apache-2.0

package acpclient

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// puppet is an ACP agent played by the test: it prints what the test writes to
// a FIFO and logs what it receives.
type puppet struct {
	*Client
	t   *testing.T
	out *os.File
	log string
}

func newPuppet(t *testing.T) *puppet {
	t.Helper()
	dir := t.TempDir()
	p := &puppet{t: t, log: filepath.Join(dir, "in")}
	fifo, bin := filepath.Join(dir, "out"), filepath.Join(dir, "acp")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	script := fmt.Sprintf("#!/usr/bin/env bash\ncat > '%s' <&0 &\nexec cat '%s'\n", p.log, fifo)
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	c, err := Start(bin, nil, dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	p.Client = c
	c.cancelGrace = 5 * time.Second
	c.turns.cancelQuiet = 50 * time.Millisecond
	c.SetSelfTurnQuiet(150 * time.Millisecond)
	if p.out, err = os.OpenFile(fifo, os.O_WRONLY, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = p.out.Close()
		_ = c.Close()
	})
	return p
}

func (p *puppet) say(line string) {
	p.t.Helper()
	if _, err := p.out.WriteString(line + "\n"); err != nil {
		p.t.Fatal(err)
	}
}

// update sends a session/update; fields is the inside of the update object.
func (p *puppet) update(kind, fields string) {
	p.t.Helper()
	if fields != "" {
		fields = "," + fields
	}
	p.say(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s","update":{"sessionUpdate":"` + kind + `"` + fields + `}}}`)
}

func (p *puppet) turnStarts(id string) {
	p.update("async_task_spawned", `"asyncTaskId":"`+id+`","taskType":"turn","name":"Claude is working"`)
}

func (p *puppet) turnEnds(id, state string) {
	p.update("async_task_state_update", `"asyncTaskId":"`+id+`","state":"`+state+`"`)
}

func (p *puppet) received() string {
	data, _ := os.ReadFile(p.log)
	return string(data)
}

func (p *puppet) waitFor(what string, cond func() bool) {
	p.t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !cond(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			p.t.Fatalf("timed out waiting for %s; agent received:\n%s", what, p.received())
		}
	}
}

func (p *puppet) waitReceived(want string) {
	p.t.Helper()
	p.waitFor(want, func() bool { return strings.Contains(p.received(), want) })
}

// sync returns once everything said so far was handled.
func (p *puppet) sync() {
	p.t.Helper()
	id := fmt.Sprintf(`"sync-%d"`, time.Now().UnixNano())
	p.say(`{"jsonrpc":"2.0","id":` + id + `,"method":"ping"}`)
	p.waitReceived(id)
}

type followed struct {
	turn SelfTurn
	err  error
}

func (p *puppet) follow(ctx context.Context, idle time.Duration) <-chan followed {
	ch := make(chan followed, 1)
	go func() {
		turn, err := p.FollowSelfTurn(ctx, "s", idle)
		ch <- followed{turn, err}
	}()
	return ch
}

func (p *puppet) result(ch <-chan followed) followed {
	p.t.Helper()
	select {
	case r := <-ch:
		if p.SelfTurnPending() {
			p.t.Error("turn still pending after it was followed")
		}
		return r
	case <-time.After(10 * time.Second):
		p.t.Fatal("self-started turn did not end")
		return followed{}
	}
}

func (p *puppet) requireRunning(ch <-chan followed) {
	p.t.Helper()
	select {
	case r := <-ch:
		p.t.Fatalf("turn ended early: %+v", r)
	case <-time.After(400 * time.Millisecond): // well over the quiet period
	}
}

// An idle agent must be able to write more than any buffer holds, and get
// its requests answered, with no prompt in flight.
func TestIdleAgentIsReadAndAnswered(t *testing.T) {
	p := newPuppet(t)
	noise := strings.Repeat("x", 4000)
	written := make(chan struct{})
	go func() {
		defer close(written)
		for range 1000 {
			p.update("usage_update", `"pad":"`+noise+`"`)
		}
	}()
	select {
	case <-written:
	case <-time.After(10 * time.Second):
		t.Fatal("agent blocked on its output")
	}
	if p.SelfTurnPending() {
		t.Fatal("usage updates are not a turn")
	}
	p.say(`{"jsonrpc":"2.0","id":7,"method":"session/request_permission","params":{"options":[{"optionId":"yes","kind":"allow_once"}]}}`)
	p.waitReceived(`"optionId":"yes"`)
	p.say(`{"jsonrpc":"2.0","id":8,"method":"session/request_permission","params":{"toolCall":{"rawInput":{"command":"while true; do sleep 5; done"}},"options":[{"optionId":"no","kind":"reject_once"},{"optionId":"yes","kind":"allow_once"}]}}`)
	p.waitReceived(`"optionId":"no"`)
}

func TestReportedSelfTurn(t *testing.T) {
	p := newPuppet(t)
	p.turnStarts("t1")
	p.update("agent_message_chunk", "")
	<-p.SelfTurnStarted()
	ch := p.follow(context.Background(), 0)
	p.requireRunning(ch) // silence does not end it
	p.turnEnds("other", "completed")
	p.turnEnds("t1", "completed")
	r := p.result(ch)
	if r.err != nil || r.turn.Failed || r.turn.Ended.Sub(r.turn.Started) < 300*time.Millisecond {
		t.Fatalf("got %+v", r)
	}
	// The adapter sends the usage after the end.
	p.update("usage_update", `"used":1`)
	p.sync()
	if p.SelfTurnPending() {
		t.Fatal("trailing usage started a turn")
	}

	// Turns that end before anyone looks are kept, in order.
	p.turnStarts("t2")
	p.turnEnds("t2", "failed")
	p.turnStarts("t3")
	p.turnEnds("t3", "completed")
	p.sync()
	for _, wantFailed := range []bool{true, false} {
		turn, err := p.FollowSelfTurn(context.Background(), "s", 0)
		if err != nil || turn.Failed != wantFailed {
			t.Fatalf("got %+v, %v", turn, err)
		}
	}
	if p.SelfTurnPending() {
		t.Fatal("pending after both")
	}
}

func TestUnreportedSelfTurnEndsAfterQuiet(t *testing.T) {
	p := newPuppet(t)
	for _, kind := range []string{"usage_update", "session_info_update", "available_commands_update", "tool_call_update"} {
		p.update(kind, `"toolCallId":"old","status":"completed"`)
	}
	p.sync()
	if p.SelfTurnPending() {
		t.Fatal("idle updates started a turn")
	}

	p.update("tool_call", `"toolCallId":"a","status":"pending"`)
	p.waitFor("turn", p.SelfTurnPending)
	ch := p.follow(context.Background(), 0)
	p.requireRunning(ch) // a tool call is open
	p.update("tool_call_update", `"toolCallId":"a","status":"in_progress"`)
	p.requireRunning(ch)
	p.update("tool_call_update", `"toolCallId":"a","status":"completed"`)
	if r := p.result(ch); r.err != nil || r.turn.Failed || time.Since(r.turn.Ended) < 100*time.Millisecond {
		t.Fatalf("the quiet period must not count as part of the turn: %+v", r)
	}
}

func TestPromptDuringSelfTurn(t *testing.T) {
	prompt := func(p *puppet, id int) chan error {
		errs := make(chan error, 1)
		go func() { errs <- p.Prompt(context.Background(), "s", "hi") }()
		p.waitReceived(fmt.Sprintf(`"id":%d,"jsonrpc":"2.0","method":"session/prompt"`, id))
		return errs
	}
	p := newPuppet(t)
	p.turnStarts("t1")
	p.waitFor("turn", p.SelfTurnPending)
	errs := prompt(p, 1)
	if p.SelfTurnPending() {
		t.Fatal("the turn belongs to the prompt now")
	}
	p.turnEnds("t1", "completed")
	p.update("agent_message_chunk", "")
	p.say(`{"jsonrpc":"2.0","id":1,"result":{"stopReason":"end_turn"}}`)
	if err := <-errs; err != nil {
		t.Fatal(err)
	}
	if p.SelfTurnPending() {
		t.Fatal("prompt output started a turn")
	}

	// A turn that outlives the prompt is tracked again.
	errs = prompt(p, 2)
	p.turnStarts("t2")
	p.say(`{"jsonrpc":"2.0","id":2,"result":{"stopReason":"end_turn"}}`)
	if err := <-errs; err != nil {
		t.Fatal(err)
	}
	ch := p.follow(context.Background(), 0)
	p.requireRunning(ch)
	p.turnEnds("t2", "completed")
	if r := p.result(ch); r.err != nil {
		t.Fatal(r.err)
	}
}

func TestCancelSelfTurn(t *testing.T) {
	t.Run("reported", func(t *testing.T) {
		p := newPuppet(t)
		p.turnStarts("t1")
		p.waitFor("turn", p.SelfTurnPending)
		ctx, cancel := context.WithCancel(context.Background())
		ch := p.follow(ctx, 0)
		cancel()
		p.waitReceived(`"session/cancel"`)
		p.requireRunning(ch)
		p.turnEnds("t1", "failed")
		if r := p.result(ch); !errors.Is(r.err, ErrPromptCancelled) {
			t.Fatalf("got %+v", r)
		}
	})
	t.Run("unreported", func(t *testing.T) {
		p := newPuppet(t)
		p.SetSelfTurnQuiet(time.Minute)
		p.update("agent_message_chunk", "")
		p.waitFor("turn", p.SelfTurnPending)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if r := p.result(p.follow(ctx, 0)); !errors.Is(r.err, ErrPromptCancelled) {
			t.Fatalf("got %+v", r)
		}
	})
	t.Run("ignored", func(t *testing.T) {
		p := newPuppet(t)
		p.cancelGrace = 100 * time.Millisecond
		p.turnStarts("t1")
		p.waitFor("turn", p.SelfTurnPending)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if r := p.result(p.follow(ctx, 0)); !errors.Is(r.err, context.Canceled) {
			t.Fatalf("got %+v", r)
		}
	})
}

func TestStalledSelfTurn(t *testing.T) {
	p := newPuppet(t)
	p.update("tool_call", `"toolCallId":"a"`)
	p.waitFor("turn", p.SelfTurnPending)
	ch := p.follow(context.Background(), 500*time.Millisecond)
	for range 8 { // activity keeps it alive
		time.Sleep(100 * time.Millisecond)
		p.update("usage_update", "")
	}
	if strings.Contains(p.received(), "session/cancel") {
		t.Fatal("cancelled despite activity")
	}
	p.waitReceived(`"session/cancel"`)
	p.update("tool_call_update", `"toolCallId":"a","status":"failed"`)
	if r := p.result(ch); !errors.Is(r.err, ErrIdleTimeout) {
		t.Fatalf("got %+v", r)
	}
}

func TestAgentExitsDuringSelfTurn(t *testing.T) {
	p := newPuppet(t)
	p.turnStarts("t1")
	p.waitFor("turn", p.SelfTurnPending)
	ch := p.follow(context.Background(), 0)
	_ = p.out.Close()
	if r := p.result(ch); r.err == nil || !r.turn.Failed {
		t.Fatalf("got %+v", r)
	}
	// A later prompt must not be taken for delivered.
	sent := false
	err := p.PromptWithSent(context.Background(), "s", "hi", 0, func() { sent = true })
	if err == nil || sent {
		t.Fatalf("err %v, sent %v", err, sent)
	}
}

func TestBackgroundTasks(t *testing.T) {
	p := newPuppet(t)
	p.update("async_task_spawned", `"asyncTaskId":"b1","taskType":"shell","name":"build"`)
	p.update("async_task_spawned", `"asyncTaskId":"b2","taskType":"monitor","name":"logs"`)
	p.update("async_task_progress", `"asyncTaskId":"b1","outputFilePath":"/tmp/b1.output"`)
	p.update("async_task_state_update", `"asyncTaskId":"b1","state":"paused"`)
	p.sync()
	want := "[{b1 shell build /tmp/b1.output} {b2 monitor logs }]"
	if got := fmt.Sprint(p.BackgroundTasks()); got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
	p.update("async_task_state_update", `"asyncTaskId":"b1","state":"completed"`)
	p.sync()
	if got := fmt.Sprint(p.BackgroundTasks()); got != "[{b2 monitor logs }]" {
		t.Fatalf("got %s", got)
	}
	if p.SelfTurnPending() {
		t.Fatal("a background task is not a turn")
	}
}

// Output of a background subagent that runs on after the prompt ended is not a
// turn, nor part of one; the turn that its end starts is.
func TestSubagentOutputIsNotATurn(t *testing.T) {
	const sub = `"_meta":{"claudeCode":{"toolName":"Bash","parentToolUseId":"agent1"}}`
	p := newPuppet(t)
	p.update("tool_call", sub+`,"toolCallId":"s1","status":"pending"`)
	p.update("agent_message_chunk", sub+`,"content":{"type":"text","text":"working"}`)
	p.update("tool_call_update", `"toolCallId":"s1","status":"in_progress"`)
	p.say(`{"jsonrpc":"2.0","id":7,"method":"session/request_permission","params":{"toolCall":{"toolCallId":"s2","_meta":{"claudeCode":{"parentToolUseId":"agent1"}}},"options":[{"optionId":"yes","kind":"allow_once"}]}}`)
	p.waitReceived(`"optionId":"yes"`)
	p.update("async_task_spawned", sub+`,"asyncTaskId":"b1","taskType":"shell","name":"build"`)
	p.sync()
	if p.SelfTurnPending() {
		t.Fatal("subagent output started a turn")
	}
	if got := fmt.Sprint(p.BackgroundTasks()); got != "[{b1 shell build }]" {
		t.Fatalf("background task of a subagent: %s", got)
	}

	// The subagent's tool call stays open during the turn that the agent starts.
	p.turnStarts("t1")
	p.update("agent_message_chunk", `"content":{"type":"text","text":"The agent finished."}`)
	<-p.SelfTurnStarted()
	ch := p.follow(context.Background(), 0)
	p.turnEnds("t1", "completed")
	if r := p.result(ch); r.err != nil || r.turn.Failed {
		t.Fatalf("got %+v", r)
	}
	p.update("tool_call_update", `"toolCallId":"s1","status":"completed"`)
	p.sync()
	if p.SelfTurnPending() {
		t.Fatal("the end of a subagent's tool call started a turn")
	}

	// Without a start marker, a subagent's open tool call does not keep the
	// agent's own turn going.
	p.update("tool_call", sub+`,"toolCallId":"s3","status":"pending"`)
	p.update("agent_message_chunk", `"content":{"type":"text","text":"mine"}`)
	p.waitFor("turn", p.SelfTurnPending)
	if r := p.result(p.follow(context.Background(), 0)); r.err != nil {
		t.Fatalf("got %+v", r)
	}
}
