// SPDX-License-Identifier: Apache-2.0

package loop

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Work-Fort/Adjutant/native/internal/config"
	"github.com/Work-Fort/Adjutant/native/internal/llm"
)

type fakeCompleter struct {
	fn func(ctx context.Context, req llm.ChatRequest) (llm.ChatResponse, error)
}

func (f fakeCompleter) Complete(ctx context.Context, req llm.ChatRequest) (llm.ChatResponse, error) {
	return f.fn(ctx, req)
}

func testConfig() config.Config {
	return config.Config{
		Workspace:                    ".",
		ContextWindow:                1000,
		CompactThreshold:             0.75,
		ReasoningBudgetTokens:        4096,
		CompactReasoningBudgetTokens: 512,
		CompactMaxBytes:              128,
		MaxTurns:                     10,
		BashTimeout:                  5 * time.Second,
		BashMaxOutputBytes:           1024,
	}
}

func TestHandleBurstBashExecutionAndProactiveKVCompaction(t *testing.T) {
	var requests []llm.ChatRequest
	callNum := 0

	client := fakeCompleter{
		fn: func(_ context.Context, req llm.ChatRequest) (llm.ChatResponse, error) {
			requests = append(requests, req)
			callNum++
			switch callNum {
			case 1:
				return llm.ChatResponse{
					Message: llm.Message{
						Role: "assistant",
						ToolCalls: []llm.ToolCall{{
							ID:       "tc_1",
							Type:     "function",
							Function: llm.FunctionCall{Name: "bash", Arguments: `{"command":"echo ok"}`},
						}},
					},
					Usage: llm.Usage{PromptTokens: 800},
				}, nil
			case 2:
				// Compaction triggered proactively because 800 >= 750.
				// Return >128 bytes first to verify COMPACT_RETRY_SHORTER.
				return llm.ChatResponse{
					Message: llm.Message{
						Role:    "assistant",
						Content: strings.Repeat("too-long-", 30),
					},
				}, nil
			case 3:
				// Shorter retry prose fallback (no tool call).
				return llm.ChatResponse{
					Message: llm.Message{
						Role:    "assistant",
						Content: "Ran echo ok successfully; awaiting next request.",
					},
				}, nil
			default:
				return llm.ChatResponse{
					Message: llm.Message{
						Role:    "assistant",
						Content: "all done",
					},
					Usage: llm.Usage{PromptTokens: 200},
				}, nil
			}
		},
	}

	runner := NewRunner(client, "qwen-test", "system prompt", testConfig(), nil, func(_ context.Context, cmd string) string {
		if cmd != "echo ok" {
			t.Fatalf("unexpected cmd: %q", cmd)
		}
		return "exit_code: 0\nok"
	})

	reply, err := runner.HandleBurst(context.Background(), "#adjutant kazw: run echo")
	if err != nil {
		t.Fatalf("HandleBurst: %v", err)
	}
	if reply != "all done" {
		t.Fatalf("unexpected reply: %q", reply)
	}
	if len(requests) != 4 {
		t.Fatalf("expected 4 LLM calls, got %d", len(requests))
	}

	// Verify KV-preserving compaction invariants on call 2.
	compactReq := requests[1]
	if compactReq.ReasoningBudgetTokens != 512 {
		t.Fatalf("expected compact reasoning budget 512, got %d", compactReq.ReasoningBudgetTokens)
	}
	if len(compactReq.Tools) != len(requests[0].Tools) || compactReq.Messages[0].Content != "system prompt" {
		t.Fatal("compaction must preserve exact system prompt and tools prefix")
	}
	// Compaction ran right after the Bash call, before the model saw its output,
	// so the latest tool result must be preserved rather than placeholdered.
	foundOutput := false
	for _, m := range compactReq.Messages {
		if m.Role == "tool" && m.Content == "exit_code: 0\nok" {
			foundOutput = true
		}
	}
	if !foundOutput {
		t.Fatal("expected latest uninterpreted tool output in compaction prompt")
	}
	if !strings.Contains(requests[2].Messages[len(requests[2].Messages)-1].Content, "COMPACT_RETRY_SHORTER") {
		t.Fatal("expected COMPACT_RETRY_SHORTER on oversized summary")
	}
}

func TestHandleBurstOverflowCompactsOnceAndFailsFast(t *testing.T) {
	calls := 0
	client := fakeCompleter{
		fn: func(_ context.Context, req llm.ChatRequest) (llm.ChatResponse, error) {
			calls++
			if req.ReasoningBudgetTokens == 512 {
				return llm.ChatResponse{
					Usage: llm.Usage{Reported: true, PromptTokens: 12, CompletionTokens: 3},
					Message: llm.Message{
						Role: "assistant",
						ToolCalls: []llm.ToolCall{{
							ID:       "sum_1",
							Type:     "function",
							Function: llm.FunctionCall{Name: "record_summary", Arguments: `{"summary":"short summary"}`},
						}},
					},
				}, nil
			}
			return llm.ChatResponse{}, llm.ErrContextOverflow
		},
	}

	runner := NewRunner(client, "qwen-test", "sys", testConfig(), nil, nil)
	var events []string
	runner.SetWorkerLog(func(format string, args ...any) { events = append(events, fmt.Sprintf(format, args...)) })
	callbacks := 0
	runner.SetResponseFunc(func(llm.ChatResponse) { callbacks++ })
	// Seed prior history so overflow triggers one compaction + retry, then fails fast.
	runner.history = append(runner.history,
		llm.Message{Role: "user", Content: "first"},
		llm.Message{Role: "assistant", Content: "second"},
	)

	_, err := runner.HandleBurst(context.Background(), "third")
	const unknown = "worker_context summary=0 input_tokens=-1 output_tokens=-1 cached_input_tokens=-1"
	want := []string{unknown, "worker_context summary=1 input_tokens=12 output_tokens=3 cached_input_tokens=-1", "worker_context compaction=1", "worker_context overflow_retry=1", unknown}
	if callbacks != 1 || strings.Join(events, "\n") != strings.Join(want, "\n") {
		t.Fatalf("callbacks=%d log=%q", callbacks, events)
	}
	if !errors.Is(err, llm.ErrContextOverflow) {
		t.Fatalf("expected ErrContextOverflow fail-fast, got %v", err)
	}
	if calls != 3 {
		t.Fatalf("expected 3 calls (fail -> compact -> fail fast), got %d", calls)
	}
}

func TestDefaultBashExecutorTruncationAndTimeout(t *testing.T) {
	execFn := defaultBashExecutor(t.TempDir(), 5*time.Second, 32, []string{"TEST_VAR=hello"})
	out := execFn(context.Background(), `printf '%s-' "$TEST_VAR"; printf 'a%.0s' {1..100}`)
	if !strings.Contains(out, "exit_code: 0") || !strings.Contains(out, "truncated") {
		t.Fatalf("expected truncated exit_code 0 output, got %q", out)
	}
}

func TestCompactRefreshesSystemPromptAfterCompletion(t *testing.T) {
	var seenCompactSys string
	client := fakeCompleter{
		fn: func(_ context.Context, req llm.ChatRequest) (llm.ChatResponse, error) {
			seenCompactSys = req.Messages[0].Content
			return llm.ChatResponse{
				Message: llm.Message{
					Role: "assistant",
					ToolCalls: []llm.ToolCall{{
						ID:       "sum_1",
						Type:     "function",
						Function: llm.FunctionCall{Name: "record_summary", Arguments: `{"summary":"compact ok"}`},
					}},
				},
			}, nil
		},
	}

	runner := NewRunner(client, "qwen-test", "sys-v1", testConfig(), nil, nil)
	runner.history = append(runner.history,
		llm.Message{Role: "user", Content: "msg-1"},
		llm.Message{Role: "assistant", Content: "msg-2"},
	)

	nextPrompt := "sys-v2"
	var refreshErr error
	runner.SetSystemPromptRefresher(func(context.Context) (string, error) {
		return nextPrompt, refreshErr
	})

	if err := runner.Compact(context.Background()); err != nil {
		t.Fatalf("Compact: %v", err)
	}
	if seenCompactSys != "sys-v2" {
		t.Fatalf("expected compaction request to carry the refreshed prompt %q, got %q", "sys-v2", seenCompactSys)
	}
	if got := runner.History()[0].Content; got != "sys-v2" {
		t.Fatalf("expected refreshed system prompt %q after compaction, got %q", "sys-v2", got)
	}

	// Refresher failure fails compaction and keeps the existing system prompt.
	refreshErr = errors.New("hive unavailable")
	nextPrompt = "sys-v3"
	if err := runner.Compact(context.Background()); !errors.Is(err, ErrAuthorizationUnverified) {
		t.Fatalf("Compact on refresher error: %v", err)
	}
	if got := runner.History()[0].Content; got != "sys-v2" {
		t.Fatalf("expected prior system prompt %q on refresher failure, got %q", "sys-v2", got)
	}
}

func TestHandleBurstBlocksUnboundedBashLoopBeforeExecution(t *testing.T) {
	executed := false
	step := 0
	client := fakeCompleter{
		fn: func(_ context.Context, _ llm.ChatRequest) (llm.ChatResponse, error) {
			step++
			if step == 1 {
				return llm.ChatResponse{
					Message: llm.Message{
						Role: "assistant",
						ToolCalls: []llm.ToolCall{{
							ID:       "bash_1",
							Type:     "function",
							Function: llm.FunctionCall{Name: "bash", Arguments: `{"command":"while true; do sleep 5; done"}`},
						}},
					},
				}, nil
			}
			return llm.ChatResponse{Message: llm.Message{Role: "assistant", Content: "acknowledged"}}, nil
		},
	}

	runner := NewRunner(client, "qwen-test", "sys", testConfig(), nil, func(context.Context, string) string {
		executed = true
		return "exit_code: 0"
	})
	reply, err := runner.HandleBurst(context.Background(), "check PR status")
	if err != nil {
		t.Fatalf("HandleBurst: %v", err)
	}
	if executed {
		t.Fatal("expected blocked loop never to reach execBash")
	}
	if reply != "acknowledged" {
		t.Fatalf("unexpected reply: %q", reply)
	}
}

func TestHandleBurstSoftRedirectBetweenToolCalls(t *testing.T) {
	var queuedSteer string
	var secondReqMsgs []llm.Message
	var thirdReqMsgs []llm.Message
	step := 0

	client := fakeCompleter{
		fn: func(_ context.Context, req llm.ChatRequest) (llm.ChatResponse, error) {
			step++
			switch step {
			case 1:
				return llm.ChatResponse{
					Message: llm.Message{
						Role: "assistant",
						ToolCalls: []llm.ToolCall{{
							ID:       "bash_1",
							Type:     "function",
							Function: llm.FunctionCall{Name: "bash", Arguments: `{"command":"echo step1"}`},
						}},
					},
				}, nil
			case 2:
				secondReqMsgs = append([]llm.Message(nil), req.Messages...)
				// Simulate another urgent mention landing while final Complete is in flight.
				queuedSteer = "[10:02] #adjutant#2 @kazw (user): also check CI logs"
				return llm.ChatResponse{Message: llm.Message{Role: "assistant", Content: "pivoting now"}}, nil
			default:
				thirdReqMsgs = append([]llm.Message(nil), req.Messages...)
				return llm.ChatResponse{Message: llm.Message{Role: "assistant", Content: "checked CI logs too"}}, nil
			}
		},
	}

	runner := NewRunner(client, "qwen-test", "sys", testConfig(), nil, func(ctx context.Context, _ string) string {
		if ctx.Err() != nil {
			t.Fatalf("expected active turn ctx not to be cancelled during soft redirect: %v", ctx.Err())
		}
		queuedSteer = "[10:01] #adjutant#1 @kazw (user): stop step 2 and pivot"
		return "step1-ok"
	})
	runner.SetSteerFunc(func() string {
		out := queuedSteer
		queuedSteer = ""
		return out
	})

	reply, err := runner.HandleBurst(context.Background(), "start long task")
	if err != nil {
		t.Fatalf("HandleBurst: %v", err)
	}
	if reply != "checked CI logs too" {
		t.Fatalf("unexpected final reply: %q", reply)
	}
	if step != 3 {
		t.Fatalf("expected 3 Complete turns, got %d", step)
	}
	if n := len(secondReqMsgs); n < 4 || secondReqMsgs[n-2].Role != "tool" || secondReqMsgs[n-1].Role != "user" {
		t.Fatalf("expected tool followed immediately by user steer before step 2, got %+v", secondReqMsgs)
	}
	if !strings.Contains(secondReqMsgs[len(secondReqMsgs)-2].Content, "step1-ok") || !strings.Contains(secondReqMsgs[len(secondReqMsgs)-1].Content, "stop step 2 and pivot") {
		t.Fatalf("unexpected step 2 tail messages: %+v", secondReqMsgs[len(secondReqMsgs)-2:])
	}
	if last := thirdReqMsgs[len(thirdReqMsgs)-1]; last.Role != "user" || !strings.Contains(last.Content, "also check CI logs") {
		t.Fatalf("expected steer queued during non-tool Complete to trigger step 3, got %+v", last)
	}
}

func TestHandleBurstAccumulatesTurnUsage(t *testing.T) {
	step := 0
	client := fakeCompleter{
		fn: func(_ context.Context, _ llm.ChatRequest) (llm.ChatResponse, error) {
			step++
			switch step {
			case 1:
				return llm.ChatResponse{
					Message: llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{{
						ID: "bash_1", Type: "function",
						Function: llm.FunctionCall{Name: "bash", Arguments: `{"command":"true"}`},
					}}},
					Usage: llm.Usage{PromptTokens: 100, CompletionTokens: 10, TotalTokens: 110},
				}, nil
			case 2:
				return llm.ChatResponse{
					Message: llm.Message{Role: "assistant", Content: "done"},
					Usage:   llm.Usage{PromptTokens: 150, CompletionTokens: 20, TotalTokens: 170},
				}, nil
			case 3:
				return llm.ChatResponse{
					Message: llm.Message{Role: "assistant", Content: "second"},
					Usage:   llm.Usage{PromptTokens: 7, CompletionTokens: 3, TotalTokens: 10},
				}, nil
			default:
				return llm.ChatResponse{}, errors.New("boom")
			}
		},
	}
	runner := NewRunner(client, "m", "sys", testConfig(), nil, func(context.Context, string) string { return "exit_code: 0" })

	if _, err := runner.HandleBurst(context.Background(), "first"); err != nil {
		t.Fatalf("HandleBurst: %v", err)
	}
	if got := runner.LastTurnUsage(); got != (llm.Usage{PromptTokens: 250, CompletionTokens: 30, TotalTokens: 280}) {
		t.Fatalf("first burst usage = %+v", got)
	}

	if _, err := runner.HandleBurst(context.Background(), "second"); err != nil {
		t.Fatalf("HandleBurst: %v", err)
	}
	if got := runner.LastTurnUsage(); got != (llm.Usage{PromptTokens: 7, CompletionTokens: 3, TotalTokens: 10}) {
		t.Fatalf("usage must reset per burst, got %+v", got)
	}

	if _, err := runner.HandleBurst(context.Background(), "third"); err == nil {
		t.Fatal("expected error")
	}
	if got := runner.LastTurnUsage(); got != (llm.Usage{}) {
		t.Fatalf("errored burst with no completions should report zero usage, got %+v", got)
	}
}

// Every model request and every tool call is reported before it starts, so
// that a long turn of many steps never looks stuck.
func TestProgressBeforeEachStep(t *testing.T) {
	var steps []string
	call := func(id string) llm.ToolCall {
		return llm.ToolCall{ID: id, Type: "function", Function: llm.FunctionCall{Name: "bash", Arguments: `{"command":"true"}`}}
	}
	requests := 0
	client := fakeCompleter{fn: func(context.Context, llm.ChatRequest) (llm.ChatResponse, error) {
		steps = append(steps, "request")
		requests++
		if requests == 1 {
			return llm.ChatResponse{Message: llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{call("1"), call("2")}}}, nil
		}
		return llm.ChatResponse{Message: llm.Message{Role: "assistant", Content: "done"}}, nil
	}}
	runner := NewRunner(client, "m", "system", testConfig(), nil, func(context.Context, string) string {
		steps = append(steps, "tool")
		return "ok"
	})
	runner.SetProgressFunc(func() { steps = append(steps, "progress") })
	if _, err := runner.HandleBurst(context.Background(), "go"); err != nil {
		t.Fatal(err)
	}
	if _, err := runner.SummarizeForHandoff(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
	want := "progress request progress tool progress tool progress request progress request"
	if got := strings.Join(steps, " "); got != want {
		t.Fatalf("steps %q, want %q", got, want)
	}
}

func TestNoticeBeforeTheNextModelCall(t *testing.T) {
	var requests [][]llm.Message
	client := fakeCompleter{
		fn: func(_ context.Context, req llm.ChatRequest) (llm.ChatResponse, error) {
			requests = append(requests, append([]llm.Message(nil), req.Messages...))
			if len(requests) < 3 {
				return llm.ChatResponse{Message: llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{{
					ID: "bash_1", Type: "function",
					Function: llm.FunctionCall{Name: "bash", Arguments: `{"command":"true"}`},
				}}}}, nil
			}
			return llm.ChatResponse{Message: llm.Message{Role: "assistant", Content: "done"}}, nil
		},
	}
	notice := "About 9 minutes left"
	runner := NewRunner(client, "m", "sys", testConfig(), nil, func(context.Context, string) string { return "ok" })
	polls := 0
	runner.SetNoticeFunc(func(completed int) string {
		if completed == 0 {
			return ""
		}
		polls++
		out := notice
		notice = ""
		return out
	})
	if _, err := runner.HandleBurst(context.Background(), "start"); err != nil {
		t.Fatal(err)
	}
	if polls != 2 {
		t.Errorf("polled %d times, want before the 2nd and 3rd request", polls)
	}
	last := requests[1][len(requests[1])-1]
	if last.Role != "user" || last.Content != "About 9 minutes left" {
		t.Fatalf("2nd request ends with %+v", last)
	}
	if strings.Count(fmt.Sprint(requests[2]), "minutes left") != 1 {
		t.Error("the notice was added twice")
	}
}

func TestRunBashHoldFunc(t *testing.T) {
	var executed []string
	runner := NewRunner(fakeCompleter{}, "qwen-test", "sys", testConfig(), nil, func(_ context.Context, cmd string) string {
		executed = append(executed, cmd)
		return "exit_code: 0"
	})
	held := true
	runner.SetHoldFunc(func(cmd string) string {
		if held && strings.Contains(cmd, "trn_df_review") {
			return "The runner held this hand-in"
		}
		return ""
	})
	const handIn = `{"command":"flow items transition wi_1 --transition trn_df_review"}`
	if got := runner.runBash(context.Background(), handIn); got != "The runner held this hand-in" || len(executed) != 0 {
		t.Fatalf("held hand-in: result %q, executed %q", got, executed)
	}
	if got := runner.runBash(context.Background(), `{"command":"go test ./..."}`); got != "exit_code: 0" {
		t.Fatalf("other command: %q", got)
	}
	held = false
	if got := runner.runBash(context.Background(), handIn); got != "exit_code: 0" || len(executed) != 2 {
		t.Fatalf("released hand-in: result %q, executed %q", got, executed)
	}
}

// Outside Flow there is still a hard cap and no checkpoint prompt or retry.
func TestTurnLimitError(t *testing.T) {
	cfg := testConfig()
	cfg.MaxTurns = 1
	calls := 0
	client := fakeCompleter{fn: func(_ context.Context, req llm.ChatRequest) (llm.ChatResponse, error) {
		calls++
		if got := req.Messages[len(req.Messages)-1].Content; got != "start" {
			t.Fatalf("prompt: %q", got)
		}
		return llm.ChatResponse{Message: llm.Message{ToolCalls: []llm.ToolCall{{ID: "tool", Type: "function", Function: llm.FunctionCall{Name: "bash", Arguments: `{"command":"true"}`}}}}}, nil
	}}
	runner := NewRunner(client, "m", "sys", cfg, nil, func(context.Context, string) string { return "ok" })
	_, err := runner.HandleBurst(context.Background(), "start")
	var limit *TurnLimitError
	if calls != 1 || !errors.As(err, &limit) || limit.Limit != 1 || err.Error() != "exceeded max turns (1) handling burst" {
		t.Fatalf("calls %d, error %v", calls, err)
	}
}

// ADJUTANT_MAX_TURNS=0 is no limit: the burst goes on until the model is done.
func TestMaxTurnsZeroIsUnlimited(t *testing.T) {
	const toolTurns = 120 // more than the default limit of 50
	cfg := testConfig()
	cfg.MaxTurns = 0
	calls := 0
	client := fakeCompleter{fn: func(context.Context, llm.ChatRequest) (llm.ChatResponse, error) {
		calls++
		if calls > toolTurns {
			return llm.ChatResponse{Message: llm.Message{Content: "done"}}, nil
		}
		return llm.ChatResponse{Message: llm.Message{ToolCalls: []llm.ToolCall{{ID: "tool", Type: "function", Function: llm.FunctionCall{Name: "bash", Arguments: `{"command":"true"}`}}}}}, nil
	}}
	runner := NewRunner(client, "m", "sys", cfg, nil, func(context.Context, string) string { return "ok" })
	answer, err := runner.HandleBurst(context.Background(), "start")
	if err != nil || answer != "done" || calls != toolTurns+1 {
		t.Fatalf("answer %q after %d calls, error %v", answer, calls, err)
	}
}
