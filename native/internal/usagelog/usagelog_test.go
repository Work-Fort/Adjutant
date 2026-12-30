// SPDX-License-Identifier: Apache-2.0

package usagelog

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Work-Fort/Adjutant/native/internal/llm"
)

func TestAppend(t *testing.T) {
	state := t.TempDir()
	l := New(state, "openai-compatible", "acct", "m", t.Errorf)
	l.base.SessionID = "s"
	// Already January in UTC.
	now := time.Date(2026, 12, 31, 23, 30, 0, 0, time.FixedZone("", -3600))
	l.now = func() time.Time { return now }
	cached, reasoning := 0, 4
	l.Append(llm.ChatResponse{ID: "r1", Usage: llm.Usage{PromptTokens: 10, CompletionTokens: 5, CachedTokens: &cached, ReasoningTokens: &reasoning, Reported: true}})
	l.base.Account = ""
	l.Append(llm.ChatResponse{})

	path := filepath.Join(state, "usage", "2027-01.jsonl")
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"time":"2027-01-01T00:30:00Z","response_id":"r1","session_id":"s","provider":"openai-compatible","account":"acct","model":"m","input_tokens":10,"cached_input_tokens":0,"output_tokens":5,"reasoning_tokens":4}
{"time":"2027-01-01T00:30:00Z","session_id":"s","provider":"openai-compatible","model":"m"}
`
	if string(got) != want {
		t.Errorf("got %s\nwant %s", got, want)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("mode %v, err %v", info.Mode(), err)
	}
}

func TestWriteErrorIsLogged(t *testing.T) {
	state := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(state, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	logged := ""
	New(state, "p", "", "m", func(format string, _ ...any) { logged = format }).Append(llm.ChatResponse{})
	if !strings.Contains(logged, "not recorded") {
		t.Errorf("logged %q", logged)
	}
}

func TestRetarget(t *testing.T) {
	state := t.TempDir()
	l := New(state, "openai-compatible", "acct", "m", t.Errorf)
	session := l.SessionID()
	l.Retarget("anthropic", "other", "m2")
	if l.SessionID() != session || l.base.Provider != "anthropic" || l.base.Account != "other" || l.base.Model != "m2" {
		t.Fatalf("base = %+v", l.base)
	}
}

func TestPlanLimitLog(t *testing.T) {
	state := t.TempDir()
	l := New(state, "other", "old", "old", t.Errorf)
	l.Retarget("openai-chatgpt", "acct", "m")
	l.base.SessionID = "s"
	l.now = func() time.Time { return time.Date(2026, 12, 31, 23, 30, 0, 0, time.FixedZone("", -3600)) }
	limit := &llm.PlanLimit{ErrorCode: "subscription_sharing_usage_limit_exceeded", RetryAfter: "0"}
	l.Append(llm.ChatResponse{PlanLimit: limit})
	usage := filepath.Join(state, Dir, "2027-01.jsonl")
	if _, err := os.Stat(usage); !os.IsNotExist(err) {
		t.Fatalf("limit without usage wrote token record: %v", err)
	}
	limit.RetryAfter = ""
	l.Append(llm.ChatResponse{PlanLimit: limit, Usage: llm.Usage{Reported: true, PromptTokens: 4, CompletionTokens: 1}})
	resetsIn := int64(3600)
	l.Append(llm.ChatResponse{PlanLimit: &llm.PlanLimit{ErrorCode: limit.ErrorCode, RetryAfter: "60", ResetsInSeconds: &resetsIn, ResetsAt: "2027-01-01T01:30:00Z"}})
	path := filepath.Join(state, "limits", "2027-01.jsonl")
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("mode %v err %v", info, err)
	}
	const base = `{"time":"2027-01-01T00:30:00Z","session_id":"s","provider":"openai-chatgpt","account":"acct","model":"m"`
	const event = base + `,"error_code":"subscription_sharing_usage_limit_exceeded"`
	for file, want := range map[string]string{
		path: event + `,"retry_after":"0"}` + "\n" + event + "}\n" +
			event + `,"retry_after":"60","resets_in_seconds":3600,"resets_at":"2027-01-01T01:30:00Z"}` + "\n",
		usage: base + `,"input_tokens":4,"output_tokens":1}` + "\n",
	} {
		if got, err := os.ReadFile(file); err != nil || string(got) != want {
			t.Errorf("%s = %s, err %v; want %s", file, got, err, want)
		}
	}
}

// Golden lines of both logs: a turn with two responses and a plan limit, a
// call outside a turn, and a new agent ID, which only later lines carry.
func TestAttribution(t *testing.T) {
	env := map[string]string{
		"FLOW_TEAM_ID": " team_1 ", "FLOW_PROJECT_ID": "proj_1", "FLOW_INSTANCE_ID": "ins_1",
		"FLOW_WORK_ITEM_ID": "wi_1", "FLOW_WORKER_RUN_ID": "run_1",
	}
	const (
		base = `{"time":"2027-01-01T00:00:00Z","session_id":"s","provider":"p","account":"acct","model":"m"`
		flow = `,"runtime":"adjutant-native","flow_team_id":"team_1","flow_project_id":"proj_1","flow_instance_id":"ins_1","flow_work_item_id":"wi_1","flow_worker_run_id":"run_1"`
	)
	state := t.TempDir()
	l := New(state, "p", "acct", "m", t.Errorf)
	l.base.SessionID = "s"
	l.now = func() time.Time { return time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC) }
	l.SetAttribution(AttributionFromEnv("adjutant-native", func(k string) string { return env[k] }))
	limit := llm.ChatResponse{PlanLimit: &llm.PlanLimit{ErrorCode: "limit"}}

	l.SetAgentID("agent-1")
	l.SetTurnID("turn-1")
	l.Append(llm.ChatResponse{})
	l.Append(llm.ChatResponse{})
	l.Append(limit)
	l.SetTurnID("")
	l.Append(llm.ChatResponse{})
	l.SetTurnID("turn-2")
	l.SetAgentID(" agent-2 ")
	l.Append(llm.ChatResponse{})
	l.Append(limit)
	l.SetAgentID("")
	l.Append(llm.ChatResponse{})

	turn1 := base + `,"agent_id":"agent-1"` + flow + `,"turn_id":"turn-1"`
	turn2 := base + `,"agent_id":"agent-2"` + flow + `,"turn_id":"turn-2"`
	for dir, want := range map[string][]string{
		Dir:      {turn1, turn1, base + `,"agent_id":"agent-1"` + flow, turn2, base + flow + `,"turn_id":"turn-2"`},
		"limits": {turn1 + `,"error_code":"limit"`, turn2 + `,"error_code":"limit"`},
	} {
		got, err := os.ReadFile(filepath.Join(state, dir, "2027-01.jsonl"))
		if w := strings.Join(want, "}\n") + "}\n"; err != nil || string(got) != w {
			t.Errorf("%s (%v):\n%s\nwant\n%s", dir, err, got, w)
		}
	}
}

// Standalone, only the runtime is known.
func TestAttributionStandalone(t *testing.T) {
	want := Attribution{Runtime: "adjutant-native"}
	if got := AttributionFromEnv("adjutant-native", func(string) string { return " " }); got != want {
		t.Errorf("attribution %+v, want %+v", got, want)
	}
}
