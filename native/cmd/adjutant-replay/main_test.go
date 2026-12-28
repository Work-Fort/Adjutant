// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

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
	return func(baseURL, apiKey string) (loop.Completer, error) {
		if apiKey != "k" {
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
