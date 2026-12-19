// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Work-Fort/Adjutant/acp/internal/acpclient"
	"github.com/Work-Fort/Adjutant/acp/internal/config"
)

const turnEndFmt = `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s","update":{"sessionUpdate":"async_task_state_update","asyncTaskId":"turn-1","state":%q}}}` + "\n"

// emit makes the fake agent print session updates and waits until it did.
func (h *daemonHarness) emit(updates ...string) {
	h.t.Helper()
	var b strings.Builder
	for _, u := range updates {
		fmt.Fprintf(&b, `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s","update":%s}}`+"\n", u)
	}
	h.emitRaw(b.String())
}

func (h *daemonHarness) emitRaw(lines string) {
	h.t.Helper()
	path := filepath.Join(h.root, "x.emit")
	if err := os.WriteFile(path+".tmp", []byte(lines), 0o600); err != nil {
		h.t.Fatal(err)
	}
	if err := os.Rename(path+".tmp", path); err != nil {
		h.t.Fatal(err)
	}
	h.waitFor("fake agent output", func() bool { _, err := os.Stat(path); return os.IsNotExist(err) })
}

// selfTurn starts a turn that a cancel ends as failed.
func (h *daemonHarness) selfTurn() {
	h.t.Helper()
	if err := os.WriteFile(filepath.Join(h.root, "self-turn"), []byte(fmt.Sprintf(turnEndFmt, "failed")), 0o600); err != nil {
		h.t.Fatal(err)
	}
	h.emit(`{"sessionUpdate":"async_task_spawned","asyncTaskId":"turn-1","taskType":"turn","name":"Claude is working"}`,
		`{"sessionUpdate":"tool_call","toolCallId":"c1","status":"pending"}`)
}

func (h *daemonHarness) endSelfTurn() {
	h.t.Helper()
	_ = os.Remove(filepath.Join(h.root, "self-turn"))
	h.emitRaw(fmt.Sprintf(turnEndFmt, "completed"))
}

func (h *daemonHarness) cancels() int {
	return strings.Count(readFile(h.t, filepath.Join(h.root, "cancels")), "cancel")
}

func (h *daemonHarness) requireHooks(want ...string) {
	h.t.Helper()
	expect := "prompt_done " + strings.Join(want, "\nprompt_done ") + "\n"
	h.waitFor("hooks "+strings.Join(want, ","), func() bool { return strings.Count(readFile(h.t, h.hookLog), "\n") >= len(want) })
	if got := readFile(h.t, h.hookLog); got != expect {
		h.t.Fatalf("hook log %q, want %q", got, expect)
	}
}

func TestDrainWaitsForSelfStartedTurn(t *testing.T) {
	h := startDaemon(t, nil)
	h.work()
	h.selfTurn()
	h.requireDrain("draining")
	h.deliver("m.msg", "[#x#2] kazw (user): @tester urgent-now")
	h.waitSaved("urgent-now")
	time.Sleep(300 * time.Millisecond)
	h.requireDrain("draining", "--status")
	h.endSelfTurn()
	h.waitStatus("drained")
	h.requireHooks("ok", "ok") // the turn's hook ran before drained
	if h.cancels() != 0 || len(h.prompts()) != 1 {
		t.Fatalf("%d cancels, %d prompts", h.cancels(), len(h.prompts()))
	}
	h.sigterm(5 * time.Second)
}

func TestMessageWaitsForSelfStartedTurn(t *testing.T) {
	h := startDaemon(t, nil)
	h.work()
	h.selfTurn()
	h.emitRaw(`{"jsonrpc":"2.0","id":7,"method":"session/request_permission","params":{"options":[{"optionId":"yes","kind":"allow_once"}]}}` + "\n")
	h.waitFor("permission reply", func() bool {
		return strings.Contains(readFile(t, filepath.Join(h.root, "replies")), `"optionId":"yes"`)
	})
	h.deliver("m.msg", "[#x#2] a (agent): patient")
	h.waitSaved("patient")
	time.Sleep(300 * time.Millisecond)
	if len(h.prompts()) != 1 {
		t.Fatal("message was sent into the running turn")
	}
	h.endSelfTurn()
	h.waitPrompts(2)
	h.requireHooks("ok", "ok", "ok")
	if h.newIn(1, "patient") != 1 || h.cancels() != 0 {
		t.Fatalf("prompt %q, %d cancels", h.prompts()[1], h.cancels())
	}
	h.sigterm(5 * time.Second)
}

func TestUrgentMentionRedirectsSelfStartedTurn(t *testing.T) {
	h := startDaemon(t, nil)
	h.work()
	h.selfTurn()
	time.Sleep(200 * time.Millisecond) // let the runner follow the turn
	h.deliver("m.msg", "[#x#2] kazw (user): @tester urgent-now")
	h.waitPrompts(2)
	h.requireHooks("ok", "cancelled", "ok")
	h.requireSent(1, "redirected mid-turn", "urgent-now")
	h.requireNotSent(1, "Agent identity") // same session
	if h.cancels() != 1 {
		t.Fatalf("%d cancels", h.cancels())
	}
	h.sigterm(5 * time.Second)
}

func TestStalledSelfStartedTurnIsCancelled(t *testing.T) {
	h := startDaemon(t, map[string]string{"ADJUTANT_IDLE_TURN_TIMEOUT": "400ms"})
	h.work()
	h.selfTurn()
	h.requireHooks("ok", "timeout")
	h.work()
	h.requireSent(1, "Agent identity") // new session, like after a stalled prompt
	h.sigterm(5 * time.Second)
}

// An agent without turn markers: the turn ends after the quiet period.
func TestDrainWaitsForUnreportedTurn(t *testing.T) {
	h := startDaemon(t, map[string]string{"ADJUTANT_SELF_TURN_QUIET": "300ms"})
	h.work()
	h.emit(`{"sessionUpdate":"tool_call","toolCallId":"c1","status":"pending"}`)
	h.requireDrain("draining")
	time.Sleep(600 * time.Millisecond)
	h.requireDrain("draining", "--status")
	h.emit(`{"sessionUpdate":"tool_call_update","toolCallId":"c1","status":"completed"}`)
	h.waitStatus("drained")
	h.requireHooks("ok", "ok")
	h.sigterm(5 * time.Second)
}

func TestHandoffListsBackgroundTasksAndDrainedAgentStaysIdle(t *testing.T) {
	h, hive, _ := handoffDaemon(t, nil)
	h.agentSaves(noteContent)
	h.start()
	h.work()
	h.emit(`{"sessionUpdate":"async_task_spawned","asyncTaskId":"b1","taskType":"shell","name":"long\nbuild","outputFilePath":"/tmp/b1.output"}`)
	h.drained() // not waited for
	h.requireSent(1, handoffMarker, "- long build (shell), output: /tmp/b1.output")

	// The task ends now and wakes the agent.
	h.emit(`{"sessionUpdate":"async_task_state_update","asyncTaskId":"b1","state":"completed"}`)
	h.selfTurn()
	h.requireHooks("ok", "ok", "cancelled")
	h.requireDrain("drained", "--status")
	if hive.note() != noteContent {
		t.Fatal("note lost")
	}

	h.requireDrain("running", "--cancel")
	h.work()
	h.requireSent(2, "restart announced earlier was cancelled", "A turn you started by yourself", "some-work")
	h.sigterm(5 * time.Second)
}

func TestSIGTERMDuringSelfStartedTurn(t *testing.T) {
	h := startDaemon(t, nil)
	h.work()
	h.selfTurn()
	time.Sleep(200 * time.Millisecond)
	h.sigterm(5 * time.Second)
	h.requireHooks("ok", "cancelled")
}

func TestOnlyClaudeGetsAsyncTaskCapability(t *testing.T) {
	for mode, want := range map[string]bool{"claude": true, "generic": false} {
		t.Run(mode, func(t *testing.T) {
			// The mode's credentials gate is not under test.
			h := startDaemon(t, map[string]string{"ADJUTANT_ACP_MODE": mode, "ANTHROPIC_API_KEY": "test"})
			h.work()
			if got := strings.Contains(readFile(t, filepath.Join(h.root, "inits")), `"asyncTasks"`); got != want {
				t.Errorf("capability sent: %v, want %v", got, want)
			}
			h.sigterm(5 * time.Second)
		})
	}
}

func TestBackgroundSubagentsOnlyOutsideWorkerMode(t *testing.T) {
	for _, worker := range []bool{false, true} {
		cfg := config.Config{ACPMode: "claude"}
		if worker {
			cfg.FlowWorkItemID = "wi_1"
		}
		raw, err := json.Marshal(clientCapabilities(cfg))
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Contains(string(raw), `"backgroundSubagents"`); got == worker {
			t.Errorf("worker %v: backgroundSubagents sent: %v (%s)", worker, got, raw)
		}
		if !strings.Contains(string(raw), `"asyncTasks"`) {
			t.Errorf("worker %v: no asyncTasks: %s", worker, raw)
		}
	}
}

func TestBackgroundTaskNoticeIsBounded(t *testing.T) {
	tasks := make([]acpclient.BackgroundTask, 25)
	for i := range tasks {
		tasks[i].Name = strings.Repeat("ü", 5000)
	}
	got := backgroundTaskNotice(tasks)
	if len(got) > 12000 || !strings.Contains(got, "and 5 more") {
		t.Fatalf("%d bytes: %.200s", len(got), got)
	}
}
