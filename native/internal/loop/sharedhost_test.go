// SPDX-License-Identifier: Apache-2.0

package loop

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/Work-Fort/Adjutant/native/internal/llm"
)

func toolCall(id, name string, args map[string]string) llm.ToolCall {
	raw, _ := json.Marshal(args)
	return llm.ToolCall{ID: id, Type: "function", Function: llm.FunctionCall{Name: name, Arguments: string(raw)}}
}

func toolNames(tools []llm.Tool) []string {
	var names []string
	for _, t := range tools {
		names = append(names, t.Function.Name)
	}
	return names
}

func typedTool(name string) llm.Tool {
	return llm.Tool{Function: llm.ToolFunction{Name: name, Description: name, Parameters: map[string]any{"type": "object"}}}
}

func registryWith(t *testing.T, name string, handler ToolHandler) *ToolRegistry {
	t.Helper()
	g := NewToolRegistry()
	if err := g.Register(typedTool(name), handler); err != nil {
		t.Fatal(err)
	}
	return g
}

// commandObserver counts the observer calls around tools.
type commandObserver struct{ called, started, ended int }

func (o *commandObserver) Text(string)           {}
func (o *commandObserver) ToolCalled()           { o.called++ }
func (o *commandObserver) CommandStarted(string) { o.started++ }
func (o *commandObserver) CommandEnded(string)   { o.ended++ }

func TestSharedHostRejectsUnregisteredTools(t *testing.T) {
	dir := t.TempDir()
	image, marker := filepath.Join(dir, "shot.png"), filepath.Join(dir, "marker")
	if err := os.WriteFile(image, pngHeader, 0o600); err != nil {
		t.Fatal(err)
	}
	client, reqs := toolCallScript(
		toolCall("img", "view_image", map[string]string{"path": image}),
		toolCall("sh", "bash", map[string]string{"command": "touch " + marker}),
		toolCall("typed", "lookup", map[string]string{"q": "x"}),
	)
	cfg := testConfig()
	cfg.Workspace = dir
	typed := 0
	registry := registryWith(t, "lookup", func(_ context.Context, args string) llm.Message {
		typed++
		return llm.Message{Content: "found " + args}
	})
	r := NewSharedHostRunner(client, "m", "sys", cfg, registry, refresher(Authorization{}, nil))
	// Neither call may bring a bash tool to a shared host.
	r.SetBashEnv([]string{"A=b"})
	r.Reconfigure(client, "m", cfg, []string{"A=b"})
	if r.execBash != nil {
		t.Fatal("a shared-host runner has a bash executor")
	}
	executed := 0
	r.execBash = func(context.Context, string) string { executed++; return "ran" }
	obs := &commandObserver{}
	r.SetObserver(obs)

	if _, err := r.HandleBurst(context.Background(), "go"); err != nil {
		t.Fatal(err)
	}
	if len(*reqs) != 2 {
		t.Fatalf("%d requests", len(*reqs))
	}
	for _, req := range *reqs {
		if got, want := toolNames(req.Tools), []string{"save_handoff", "record_summary", "lookup"}; !slices.Equal(got, want) {
			t.Fatalf("advertised %v, want %v", got, want)
		}
	}
	results := (*reqs)[1].Messages[3:]
	for i, want := range []string{`error: unknown tool "view_image"`, `error: unknown tool "bash"`, `found {"q":"x"}`} {
		if results[i].Content != want || len(results[i].Images) != 0 {
			t.Fatalf("result %d = %+v, want %q", i, results[i], want)
		}
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the command ran: %v", err)
	}
	if executed != 0 || obs.started != 0 || obs.ended != 0 {
		t.Fatalf("executor calls %d, commands started %d, ended %d", executed, obs.started, obs.ended)
	}
	if typed != 1 || obs.called != 3 {
		t.Fatalf("typed tool ran %d times, %d calls observed", typed, obs.called)
	}
}

func TestSharedHostRevocationBeforeDispatch(t *testing.T) {
	unverifiable := errors.New("hive is unreachable")
	revoked := Authorization{SystemPrompt: "sys " + newPolicy, Revoked: true}
	for _, tc := range []struct {
		name    string
		auth    Authorization
		err     error
		want    error
		history []string // contents after the burst
	}{
		{"revoked", revoked, nil, ErrAuthorizationRevoked, []string{"sys " + newPolicy, revokedNotice}},
		{"unverifiable", Authorization{}, unverifiable, ErrAuthorizationUnverified, []string{"sys A", "task A " + revokedCanary, "", notDispatched, notDispatched}},
		{"revoked without a prompt", Authorization{Revoked: true}, nil, ErrAuthorizationUnverified, []string{"sys A", "task A " + revokedCanary, "", notDispatched, notDispatched}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Both sessions are in the middle of a turn at the same time:
			// B's model replies only after A's burst has ended.
			aReplied, aEnded := make(chan struct{}), make(chan struct{})

			var authA Authorization // changed by A's model reply, on A's goroutine
			var authErrA error
			requestsA, ranA, ranB := 0, 0, 0
			var a *Runner
			clientA := fakeCompleter{fn: func(context.Context, llm.ChatRequest) (llm.ChatResponse, error) {
				requestsA++
				authA, authErrA = tc.auth, tc.err
				a.InvalidateAuthorization()
				close(aReplied)
				return llm.ChatResponse{Message: llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{
					toolCall("a1", "act", nil), toolCall("a2", "act", nil),
				}}}, nil
			}}
			a = NewSharedHostRunner(clientA, "m", "sys A", testConfig(),
				registryWith(t, "act", func(context.Context, string) llm.Message { ranA++; return llm.Message{Content: "A"} }),
				func(context.Context) (Authorization, error) { return authA, authErrA })
			obsA := &commandObserver{}
			a.SetObserver(obsA)

			clientB, reqsB := toolCallScript(toolCall("b1", "act", nil))
			replyB := clientB.fn
			clientB.fn = func(ctx context.Context, req llm.ChatRequest) (llm.ChatResponse, error) {
				<-aEnded
				return replyB(ctx, req)
			}
			b := NewSharedHostRunner(clientB, "m", "sys B", testConfig(),
				registryWith(t, "act", func(context.Context, string) llm.Message { ranB++; return llm.Message{Content: "B"} }),
				refresher(Authorization{}, nil))
			type outcome struct {
				text string
				err  error
			}
			doneB := make(chan outcome, 1)
			go func() {
				text, err := b.HandleBurst(context.Background(), "task B")
				doneB <- outcome{text, err}
			}()

			_, err := a.HandleBurst(context.Background(), "task A "+revokedCanary)
			close(aEnded)
			gotB := <-doneB
			<-aReplied

			if !errors.Is(err, tc.want) {
				t.Fatalf("A ended with %v, want %v", err, tc.want)
			}
			if tc.err != nil && !errors.Is(err, tc.err) {
				t.Fatalf("A's error %v hides the cause", err)
			}
			if ranA != 0 || obsA.called != 0 || requestsA != 1 {
				t.Fatalf("A: tool ran %d times, %d calls observed, %d requests", ranA, obsA.called, requestsA)
			}
			var contents []string
			for _, m := range a.History() {
				contents = append(contents, m.Content)
			}
			if !slices.Equal(contents, tc.history) {
				t.Fatalf("A's history %q, want %q", contents, tc.history)
			}

			if gotB.err != nil || gotB.text != "done" || ranB != 1 {
				t.Fatalf("B ended with %+v, its tool ran %d times", gotB, ranB)
			}
			if h := b.History(); len(h) != 5 || h[0].Content != "sys B" || h[1].Content != "task B" || h[3].Content != "B" {
				t.Fatalf("B's history %+v", h)
			}
			if len(*reqsB) != 2 {
				t.Fatalf("B sent %d requests", len(*reqsB))
			}
		})
	}
}

// The fence is before every call: a revocation pushed during the first tool
// stops the second.
func TestSharedHostRevocationBetweenToolCalls(t *testing.T) {
	client, reqs := toolCallScript(toolCall("1", "act", nil), toolCall("2", "act", nil))
	ran := 0
	auth := Authorization{SystemPrompt: "sys"}
	var r *Runner
	r = NewSharedHostRunner(client, "m", "sys", testConfig(),
		registryWith(t, "act", func(context.Context, string) llm.Message {
			ran++
			auth.Revoked = true
			r.InvalidateAuthorization()
			return llm.Message{Content: revokedCanary}
		}),
		func(context.Context) (Authorization, error) { return auth, nil })
	if _, err := r.HandleBurst(context.Background(), "go"); !errors.Is(err, ErrAuthorizationRevoked) {
		t.Fatalf("err %v", err)
	}
	if ran != 1 || len(*reqs) != 1 {
		t.Fatalf("tool ran %d times, %d requests", ran, len(*reqs))
	}
	if h := r.History(); len(h) != 2 || h[1].Content != revokedNotice {
		t.Fatalf("history %+v", h)
	}
}

func TestSharedHostWithoutAuthorizerFailsClosed(t *testing.T) {
	client, _ := toolCallScript(toolCall("1", "act", nil))
	ran := 0
	r := NewSharedHostRunner(client, "m", "sys", testConfig(),
		registryWith(t, "act", func(context.Context, string) llm.Message { ran++; return llm.Message{} }), nil)
	if _, err := r.HandleBurst(context.Background(), "go"); !errors.Is(err, ErrAuthorizationUnverified) || ran != 0 {
		t.Fatalf("err %v, tool ran %d times", err, ran)
	}
}

// A standalone runner has no fence unless it is turned on.
func TestPreDispatchAuthorizationIsOptionalForStandalone(t *testing.T) {
	for _, on := range []bool{false, true} {
		client, _ := toolCallScript(toolCall("1", "bash", map[string]string{"command": "true"}))
		ran := 0
		r := NewRunner(client, "m", "sys", testConfig(), nil, func(context.Context, string) string { ran++; return "" })
		r.SetAuthorizationRefresher(refresher(Authorization{}, errors.New("down")))
		if on {
			r.SetPreDispatchAuthorization(true)
		}
		_, err := r.HandleBurst(context.Background(), "go")
		if on && (!errors.Is(err, ErrAuthorizationUnverified) || ran != 0) || !on && (err != nil || ran != 1) {
			t.Fatalf("on=%v: err %v, bash ran %d times", on, err, ran)
		}
	}
}

func TestStandaloneRunnerKeepsLocalTools(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "shot.png"), pngHeader, 0o600); err != nil {
		t.Fatal(err)
	}
	client, reqs := toolCallScript(
		toolCall("1", "bash", map[string]string{"command": "echo hi"}),
		toolCall("2", "view_image", map[string]string{"path": "shot.png"}),
		toolCall("3", "save_handoff", map[string]string{"content": "note"}),
		toolCall("4", "record_summary", map[string]string{"summary": "s"}),
		toolCall("5", "nope", nil),
		toolCall("6", "bash", map[string]string{"command": "while true; do :; done"}),
		toolCall("7", "bash", map[string]string{"command": "held"}),
	)
	cfg := testConfig()
	cfg.Workspace = dir
	r := NewRunner(client, "m", "sys", cfg, nil, nil)
	obs := &commandObserver{}
	r.SetObserver(obs)
	r.SetHandoffSaver(func(_ context.Context, content string) string { return "saved " + content })
	r.SetHoldFunc(func(command string) string {
		if command == "held" {
			return "on hold"
		}
		return ""
	})
	if _, err := r.HandleBurst(context.Background(), "go"); err != nil {
		t.Fatal(err)
	}
	if got, want := toolNames((*reqs)[0].Tools), []string{"bash", "view_image", "save_handoff", "record_summary"}; !slices.Equal(got, want) {
		t.Fatalf("advertised %v, want %v", got, want)
	}
	results := (*reqs)[1].Messages[3:]
	for i, want := range []string{"exit_code: 0\nhi\n", "Opened shot.png", "saved note", "summary recorded", `error: unknown tool "nope"`, "error: blocked by Adjutant bash guardrail", "on hold"} {
		if !strings.HasPrefix(results[i].Content, want) {
			t.Fatalf("result %d = %q, want %q", i, results[i].Content, want)
		}
	}
	if len(results[1].Images) != 1 {
		t.Fatal("view_image returned no image")
	}
	if obs.called != 7 || obs.started != 3 || obs.ended != 3 {
		t.Fatalf("observed %+v", obs)
	}
}

func TestToolRegistryRegister(t *testing.T) {
	g := NewToolRegistry()
	handler := func(context.Context, string) llm.Message { return llm.Message{} }
	for name, err := range map[string]error{
		"empty name": g.Register(typedTool(""), handler),
		"no handler": g.Register(typedTool("a"), nil),
		"duplicate":  g.Register(typedTool("record_summary"), handler),
	} {
		if err == nil {
			t.Errorf("%s: registered", name)
		}
	}

	// A runner keeps its own copy: later changes do not reach the session.
	r := NewSharedHostRunner(fakeCompleter{}, "m", "sys", testConfig(), g, nil)
	before := r.turnRequest().Tools
	if err := g.Register(typedTool("late"), handler); err != nil {
		t.Fatal(err)
	}
	if after := r.turnRequest().Tools; !reflect.DeepEqual(before, after) || len(after) != 2 {
		t.Fatalf("tools changed to %v", toolNames(after))
	}
	if got := r.runToolCall(context.Background(), toolCall("1", "late", nil)).Content; got != `error: unknown tool "late"` {
		t.Fatalf("got %q", got)
	}
}
