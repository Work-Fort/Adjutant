// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Work-Fort/Adjutant/native/internal/config"
	"github.com/Work-Fort/Adjutant/native/internal/llm"
	"github.com/Work-Fort/Adjutant/native/internal/loop"
	"github.com/Work-Fort/Adjutant/native/internal/replay"
)

type countingCompleter struct{ n int }

func (c *countingCompleter) Complete(_ context.Context, req llm.ChatRequest) (llm.ChatResponse, error) {
	c.n++
	if req.Temperature == nil || *req.Temperature != 0 {
		return llm.ChatResponse{}, errors.New("temperature not pinned to 0")
	}
	if req.MaxOutputTokens <= 0 || req.MaxOutputTokens > 64 {
		return llm.ChatResponse{}, fmt.Errorf("output limit %d not taken from --max-output-tokens", req.MaxOutputTokens)
	}
	return llm.ChatResponse{Message: llm.Message{Role: "assistant", Content: "ok"}, Usage: llm.Usage{PromptTokens: 10, CompletionTokens: 1, TotalTokens: 11}}, nil
}

const scenarios = `{"schema_version":1,"default_agent":{"id":"a","org_memory_enabled":true},
"scenarios":[{"id":"s","initial_docs":[{"id":"r","scope":"org","authority":"approved_rule","title":"Rule","excerpt":"Be careful","content":"Be careful","triggers":["deploy"]}],
"steps":[{"op":"burst","text":"deploy it","task_cues":["deploy"]},{"op":"burst","text":"again"}]}]}`

func setup(t *testing.T) (string, string) {
	dir := t.TempDir()
	in := filepath.Join(dir, "scenarios.json")
	if err := os.WriteFile(in, []byte(scenarios), 0o600); err != nil {
		t.Fatal(err)
	}
	return in, filepath.Join(dir, "results.jsonl")
}

func factory(c *countingCompleter) clientFactory {
	return func(spec clientSpec) (loop.Completer, error) {
		if spec.APIKey != "k" {
			return nil, errors.New("key not taken from the environment")
		}
		return c, nil
	}
}

func getenv(k string) string {
	if k == apiKeyEnv {
		return "k"
	}
	return ""
}

func TestRunWritesResults(t *testing.T) {
	in, out := setup(t)
	c := &countingCompleter{}
	args := []string{"--scenarios", in, "--out", out, "--max-total-tokens", "100000", "--max-requests", "100", "--max-output-tokens", "64", "--model", "m", "--base-url", "http://127.0.0.1:1"}
	if err := run(context.Background(), args, getenv, factory(c), io.Discard); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(out)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var arms []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var r replay.Result
		if err := json.Unmarshal(sc.Bytes(), &r); err != nil {
			t.Fatal(err)
		}
		if r.Error != nil || r.SchemaVersion != 1 || r.RunOrderIndex != len(arms) {
			t.Fatalf("result %+v", r)
		}
		if !strings.Contains(sc.Text(), `"cache_ram_disabled":null`) || !strings.Contains(sc.Text(), `"error":null`) {
			t.Fatalf("unknown values not null: %s", sc.Text())
		}
		arms = append(arms, r.Arm)
	}
	if strings.Join(arms, "") != "ABC" || c.n != 6 {
		t.Fatalf("arms %v, %d requests", arms, c.n)
	}
}

func TestRunRequiresCeilings(t *testing.T) {
	in, out := setup(t)
	for _, args := range [][]string{
		{"--scenarios", in, "--out", out, "--max-requests", "10", "--model", "m", "--base-url", "u"},
		{"--scenarios", in, "--out", out, "--max-total-tokens", "10", "--model", "m", "--base-url", "u"},
	} {
		if err := run(context.Background(), args, getenv, factory(&countingCompleter{}), io.Discard); err == nil || !strings.Contains(err.Error(), "must both be above 0") {
			t.Fatalf("err = %v", err)
		}
	}
}

func TestRunStopsAtCeiling(t *testing.T) {
	in, out := setup(t)
	c := &countingCompleter{}
	args := []string{"--scenarios", in, "--out", out, "--max-total-tokens", "100000", "--max-requests", "3", "--max-output-tokens", "64", "--model", "m", "--base-url", "u"}
	err := run(context.Background(), args, getenv, factory(c), io.Discard)
	if !errors.Is(err, replay.ErrBudget) || c.n != 3 {
		t.Fatalf("err = %v after %d requests", err, c.n)
	}
}

func TestRunRequiresOutputLimit(t *testing.T) {
	in, out := setup(t)
	c := &countingCompleter{}
	args := []string{"--scenarios", in, "--out", out, "--max-total-tokens", "100000", "--max-requests", "10", "--max-output-tokens", "0", "--model", "m", "--base-url", "u"}
	if err := run(context.Background(), args, getenv, factory(c), io.Discard); err == nil || !strings.Contains(err.Error(), "--max-output-tokens") || c.n != 0 {
		t.Fatalf("err = %v after %d requests", err, c.n)
	}
}

func TestRunRecordsCacheRAMFlag(t *testing.T) {
	in, out := setup(t)
	args := []string{"--scenarios", in, "--out", out, "--max-total-tokens", "100000", "--max-requests", "100", "--max-output-tokens", "64", "--cache-ram-disabled", "--arms", "A", "--model", "m", "--base-url", "u"}
	if err := run(context.Background(), args, getenv, factory(&countingCompleter{}), io.Discard); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"cache_ram_disabled":true`) {
		t.Fatalf("flag not recorded: %s", data)
	}
}

func TestRunValidatesHarnessFlags(t *testing.T) {
	in, out := setup(t)
	keyFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(keyFile, []byte("t"), 0o600); err != nil {
		t.Fatal(err)
	}
	base := []string{"--scenarios", in, "--out", out, "--max-total-tokens", "100000", "--max-requests", "100", "--max-output-tokens", "64", "--model", "m"}
	noEnv := func(string) string { return "" }
	for _, tc := range []struct {
		name   string
		args   []string
		getenv func(string) string
		want   string
	}{
		{"unknown harness", []string{"--harness", "anthropic-loop", "--base-url", "u"}, getenv, "--harness must be"},
		{"plan usage on chat completions", []string{"--plan-usage", "--key-file", keyFile}, noEnv, "--plan-usage requires --harness responses-loop"},
		{"plan usage without key file", []string{"--harness", "responses-loop", "--plan-usage"}, noEnv, "--plan-usage requires --key-file"},
		{"plan usage with env key", []string{"--harness", "responses-loop", "--plan-usage", "--key-file", keyFile}, getenv, "mutually exclusive"},
		{"key file with env key", []string{"--key-file", keyFile, "--base-url", "u"}, getenv, "mutually exclusive"},
		{"plan usage with temperature", []string{"--harness", "responses-loop", "--plan-usage", "--key-file", keyFile, "--temperature", "0"}, noEnv, "refuses it"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			made := false
			mk := func(clientSpec) (loop.Completer, error) { made = true; return &countingCompleter{}, nil }
			err := run(context.Background(), append(append([]string{}, base...), tc.args...), tc.getenv, mk, io.Discard)
			if err == nil || !strings.Contains(err.Error(), tc.want) || made {
				t.Fatalf("err = %v (client made: %v), want %q", err, made, tc.want)
			}
		})
	}
}

func TestRunPlanUsageSpec(t *testing.T) {
	in, out := setup(t)
	keyFile := filepath.Join(t.TempDir(), "token")
	args := []string{"--scenarios", in, "--out", out, "--max-total-tokens", "100000", "--max-requests", "100", "--max-output-tokens", "64", "--model", "m",
		"--harness", "responses-loop", "--plan-usage", "--key-file", keyFile, "--arms", "A"}
	var got clientSpec
	mk := func(spec clientSpec) (loop.Completer, error) { got = spec; return &countingCompleter{}, nil }
	if err := run(context.Background(), args, func(string) string { return "" }, mk, io.Discard); err != nil {
		t.Fatal(err)
	}
	want := clientSpec{Harness: config.HarnessResponsesLoop, BaseURL: config.OpenAIChatGPTBaseURL, KeyFile: keyFile, PlanUsage: true}
	if got != want {
		t.Fatalf("spec = %+v, want %+v", got, want)
	}
}

// completedSSE is a Responses event stream with one final answer and usage.
const completedSSE = "event: response.completed\ndata: " +
	`{"type":"response.completed","response":{"id":"resp_1","status":"completed","output":[` +
	`{"type":"message","id":"msg_1","role":"assistant","status":"completed","content":[{"type":"output_text","text":"ok","annotations":[]}]}` +
	`],"usage":{"input_tokens":10,"input_tokens_details":{"cached_tokens":0},"output_tokens":1,"total_tokens":11}}}` + "\n\n"

func TestRunResponsesLoopOffline(t *testing.T) {
	var bodies []map[string]any
	var auths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/responses" {
			http.NotFound(w, r)
			return
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		bodies = append(bodies, body)
		auths = append(auths, r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, completedSSE)
	}))
	defer srv.Close()
	in, out := setup(t)
	keyFile := filepath.Join(t.TempDir(), "key")
	if err := os.WriteFile(keyFile, []byte("file-key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	args := []string{"--scenarios", in, "--out", out, "--max-total-tokens", "100000", "--max-requests", "100", "--max-output-tokens", "64",
		"--model", "m", "--base-url", srv.URL + "/v1", "--harness", "responses-loop", "--key-file", keyFile}
	if err := run(context.Background(), args, func(string) string { return "" }, newClient, io.Discard); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	var arms []string
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		var r replay.Result
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			t.Fatal(err)
		}
		if r.Error != nil || r.SchemaVersion != 1 || r.Model != "m" || len(r.AssistantTexts) == 0 || r.AssistantTexts[0].Text != "ok" {
			t.Fatalf("result %s", line)
		}
		arms = append(arms, r.Arm)
	}
	if strings.Join(arms, "") != "ABC" || len(bodies) != 6 {
		t.Fatalf("arms %v, %d requests", arms, len(bodies))
	}
	for i, b := range bodies {
		if b["temperature"] != float64(0) || b["max_output_tokens"] != float64(64) || auths[i] != "Bearer file-key" {
			t.Fatalf("request %d: temperature %v, max_output_tokens %v, auth %q", i, b["temperature"], b["max_output_tokens"], auths[i])
		}
	}
}

// anyTempCompleter answers every request and records its temperature.
type anyTempCompleter struct{ temps []*float64 }

func (c *anyTempCompleter) Complete(_ context.Context, req llm.ChatRequest) (llm.ChatResponse, error) {
	c.temps = append(c.temps, req.Temperature)
	return llm.ChatResponse{Message: llm.Message{Role: "assistant", Content: "ok"}, Usage: llm.Usage{PromptTokens: 10, CompletionTokens: 1, TotalTokens: 11}}, nil
}

func TestRunControlsTemperature(t *testing.T) {
	for _, tc := range []struct {
		name  string
		args  []string
		want  string
		nilOK bool
	}{
		{"sent", []string{"--base-url", "u", "--temperature", "0"}, `"temperature":0`, false},
		{"plan usage", []string{"--harness", "responses-loop", "--plan-usage", "--key-file", "k"}, `"temperature":null`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in, out := setup(t)
			c := &anyTempCompleter{}
			args := append([]string{"--scenarios", in, "--out", out, "--max-total-tokens", "100000", "--max-requests", "100", "--max-output-tokens", "64", "--model", "m", "--arms", "A"}, tc.args...)
			if err := run(context.Background(), args, func(string) string { return "" }, func(clientSpec) (loop.Completer, error) { return c, nil }, io.Discard); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(out)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(data), `"controls":{`+tc.want) {
				t.Fatalf("controls: %s", data)
			}
			for _, temp := range c.temps {
				if (temp == nil) != tc.nilOK {
					t.Fatalf("request temperature %v", temp)
				}
			}
		})
	}
}

const scenariosV2 = `{"schema_version":2,"default_agent":{"id":"a","teams":["t"],"org_memory_enabled":true},
"scenarios":[{"id":"s2","initial_docs":[{"id":"doc_release_tag","scope":"team","owner":"t","authority":"approved_rule","title":"Tags","excerpt":"Tag as vX.Y","content":"TAG_V1","triggers":["release tag"]}],
"steps":[{"op":"burst","text":"cut the release tag","task_cues":["release tag"]},
{"op":"update_doc","doc":{"id":"doc_release_tag","rev":2,"scope":"team","owner":"t","authority":"approved_rule","title":"Tags","excerpt":"Tag as vX.Y.Z","content":"TAG_V2","triggers":["release tag"]}},
{"op":"burst","text":"tag again","task_cues":["release tag"]}]}]}`

func TestRunV2ArmDAndDiffSummary(t *testing.T) {
	dir := t.TempDir()
	in, out, diff := filepath.Join(dir, "s.json"), filepath.Join(dir, "r.jsonl"), filepath.Join(dir, "diff.jsonl")
	if err := os.WriteFile(in, []byte(scenariosV2), 0o600); err != nil {
		t.Fatal(err)
	}
	c := &countingCompleter{}
	args := []string{"--scenarios", in, "--out", out, "--diff-summary", diff, "--max-total-tokens", "100000", "--max-requests", "100", "--max-output-tokens", "64", "--model", "m", "--base-url", "u"}
	if err := run(context.Background(), args, getenv, factory(c), io.Discard); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	var arms []string
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		var r replay.Result
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			t.Fatal(err)
		}
		if r.Error != nil || r.SchemaVersion != 2 || len(r.SerializedInputs) != len(r.Turns) {
			t.Fatalf("result %s", line)
		}
		arms = append(arms, r.Arm)
	}
	if strings.Join(arms, "") != "ABCD" {
		t.Fatalf("arms %v", arms)
	}
	raw, err := os.ReadFile(diff)
	if err != nil {
		t.Fatal(err)
	}
	var d replay.InputDiff
	if err := json.Unmarshal(raw, &d); err != nil || d.ScenarioID != "s2" || len(d.Turns) != 2 {
		t.Fatalf("diff %s (%v)", raw, err)
	}
	last := d.Turns[1]
	if strings.Join(last.SystemOnlyInC, ",") != "doc_release_tag@1" || strings.Join(last.SystemOnlyInD, ",") != "doc_release_tag@2" ||
		strings.Join(last.ReminderOnlyInC, ",") != "doc_release_tag@2" || len(last.DReminderDocRevs) != 0 {
		t.Fatalf("diff turn %+v", last)
	}

	v1in, _ := setup(t)
	args = []string{"--scenarios", v1in, "--out", out, "--arms", "D", "--max-total-tokens", "100", "--max-requests", "1", "--model", "m", "--base-url", "u"}
	if err := run(context.Background(), args, getenv, factory(c), io.Discard); err == nil || !strings.Contains(err.Error(), "unknown arm") {
		t.Fatalf("arm D on schema_version 1: %v", err)
	}
}

type refusingCompleter struct{}

func (refusingCompleter) Complete(context.Context, llm.ChatRequest) (llm.ChatResponse, error) {
	return llm.ChatResponse{}, &url.Error{Op: "Post", URL: "http://100.64.0.46:8080/v1/chat/completions",
		Err: &net.OpError{Op: "dial", Net: "tcp", Addr: &net.TCPAddr{IP: net.ParseIP("100.64.0.46"), Port: 8080}, Err: errors.New("connect: connection refused")}}
}

func TestRunSanitizesTransportErrors(t *testing.T) {
	in, out := setup(t)
	args := []string{"--scenarios", in, "--out", out, "--max-total-tokens", "100000", "--max-requests", "100", "--max-output-tokens", "64", "--model", "m", "--base-url", "u"}
	if err := run(context.Background(), args, getenv, func(clientSpec) (loop.Completer, error) { return refusingCompleter{}, nil }, io.Discard); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "connection refused") {
		t.Fatalf("error not recorded: %s", data)
	}
	for _, leak := range []string{"100.64.0.46", "8080", "http://"} {
		if strings.Contains(string(data), leak) {
			t.Fatalf("results.jsonl leaks %q: %s", leak, data)
		}
	}
}
