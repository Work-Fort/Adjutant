// SPDX-License-Identifier: Apache-2.0

package worker

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeFlow writes a flow stub. getScript handles `items get`; history and
// instance responses are fixed. Every invocation's argv is appended to log.
func fakeFlow(t *testing.T, getScript, history, instance string) (bin, log string) {
	t.Helper()
	dir := t.TempDir()
	bin = filepath.Join(dir, "flow")
	log = filepath.Join(dir, "calls.log")
	counter := filepath.Join(dir, "count")
	script := `#!/usr/bin/env bash
echo "$*" >> ` + quote(log) + `
COUNT_FILE=` + quote(counter) + `
shift 2 # -l disabled
case "$1 $2" in
  "items get")
` + getScript + `
    ;;
  "items history")
` + history + `
    ;;
  "instances get")
` + instance + `
    ;;
esac
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin, log
}

func quote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

const itemJSON = `cat <<'J'
{"id":"wi_1","instance_id":"ins_9","title":"Do the thing","description":"Spec body here.","current_step_id":"stp_df_in_progress","priority":"high","fields":{"base_branch":"main","combine_branch":"feat/x","n":3}}
J`

const instanceJSON = `cat <<'J'
{"id":"ins_9","name":"adjutant-sdlc","template_id":"tpl_dual","status":"active","integration_configs":[{"adapter_type":"combine","config":{"repo":"adjutant"}},{"adapter_type":"runtime","config":{"node_url":"https://node.internal.example:8443"}}]}
J`

func TestFetchContextHappyPathAndPrompt(t *testing.T) {
	bin, log := fakeFlow(t, itemJSON, `echo '[]'`, instanceJSON)
	c, err := FetchContext(context.Background(), Options{FlowBin: bin, WorkItemID: "wi_1", Attempts: 3, Interval: time.Millisecond})
	if err != nil {
		t.Fatalf("FetchContext: %v", err)
	}
	if c.Item.Title != "Do the thing" || c.Instance == nil || c.Instance.Name != "adjutant-sdlc" {
		t.Fatalf("unexpected context: %+v", c)
	}
	calls, _ := os.ReadFile(log)
	for _, want := range []string{"-l disabled items get wi_1 --json", "-l disabled items history wi_1 --json", "-l disabled instances get ins_9 --json"} {
		if !strings.Contains(string(calls), want+"\n") {
			t.Errorf("missing call %q in %q", want, calls)
		}
	}

	p := FormatPrompt(c)
	for _, want := range []string{
		"- **Work item:** `wi_1`",
		"- **Instance:** `ins_9`",
		"- **Combine repo:** `adjutant`",
		"- **Title:** Do the thing",
		"- **Priority:** `high`",
		"- **Current step:** `stp_df_in_progress`",
		"- `base_branch`: `main`",
		"- `combine_branch`: `feat/x`",
		"- `n`: `3`",
		"Spec body here.",
		"Do NOT run `sharkfin watch`",
		"check out `feat/x` if it exists on `origin` (rework), otherwise create it from `origin/main`",
		"`flow items update wi_1 --fields-patch '{\"combine_branch\":\"<branch>\"}'`",
		"`flow items transition wi_1 --transition trn_df_review`",
		"Never approve your own `publish_gate`",
	} {
		if !strings.Contains(p, want) {
			t.Errorf("prompt missing %q\n%s", want, p)
		}
	}
	if strings.Contains(p, "node.internal.example") {
		t.Error("prompt must not leak runtime integration hostnames")
	}
	if strings.Contains(p, "Recent Transitions") {
		t.Error("empty history should not render a section")
	}
}

func TestFetchContextReworkHistoryAndInstanceOverride(t *testing.T) {
	history := `cat <<'J'
[{"from_step_id":"stp_df_triage","to_step_id":"stp_df_in_progress","transition_id":"trn_df_start","triggered_by":"lead","timestamp":"t1"},
 {"from_step_id":"stp_df_in_progress","to_step_id":"stp_df_local_review","transition_id":"trn_df_review","triggered_by":"worker","timestamp":"t1b"},
 {"from_step_id":"stp_df_local_review","to_step_id":"stp_df_in_progress","transition_id":"trn_df_rework","triggered_by":"reviewer","reason":"tests missing for SIGTERM","timestamp":"t2"}]
J`
	bin, log := fakeFlow(t, itemJSON, history, `echo '{"id":"ins_override","name":"other"}'`)
	c, err := FetchContext(context.Background(), Options{FlowBin: bin, WorkItemID: "wi_1", InstanceID: "ins_override"})
	if err != nil {
		t.Fatal(err)
	}
	calls, _ := os.ReadFile(log)
	if !strings.Contains(string(calls), "instances get ins_override --json") {
		t.Fatalf("instance override not used: %q", calls)
	}
	p := FormatPrompt(c)
	for _, want := range []string{
		"## Recent Transitions",
		"`trn_df_rework` (stp_df_local_review -> stp_df_in_progress) by reviewer: tests missing for SIGTERM",
		"sent back for rework",
		"- **Instance:** `ins_override`",
	} {
		if !strings.Contains(p, want) {
			t.Errorf("prompt missing %q\n%s", want, p)
		}
	}
}

func TestFetchContextTransientRetryThenSuccess(t *testing.T) {
	get := `n=$(cat "$COUNT_FILE" 2>/dev/null || echo 0); n=$((n+1)); echo $n > "$COUNT_FILE"
if [ "$n" -lt 3 ]; then
  if [ "$n" -eq 1 ]; then echo 'Error: request GET /v1/items/wi_1: dial tcp: connect: connection refused' >&2; else echo 'Error: API 503: unavailable' >&2; fi
  exit 1
fi
` + itemJSON
	// History and instance fail: best-effort only.
	bin, log := fakeFlow(t, get, `echo 'Error: API 500: boom' >&2; exit 1`, `echo 'not json'`)
	var logs []string
	c, err := FetchContext(context.Background(), Options{
		FlowBin: bin, WorkItemID: "wi_1", Attempts: 5, Interval: time.Millisecond,
		Logf: func(f string, a ...any) { logs = append(logs, f) },
	})
	if err != nil {
		t.Fatalf("expected success after transient retries: %v", err)
	}
	if c.Item.ID != "wi_1" || c.History != nil || c.Instance != nil {
		t.Fatalf("unexpected context: %+v", c)
	}
	calls, _ := os.ReadFile(log)
	if n := strings.Count(string(calls), "items get wi_1"); n != 3 {
		t.Fatalf("expected 3 get attempts, got %d", n)
	}
	if len(logs) < 4 {
		t.Fatalf("expected retry + best-effort diagnostics, got %v", logs)
	}
}

func TestFetchContextHardFailures(t *testing.T) {
	// 4xx is permanent: no retry.
	bin, log := fakeFlow(t, `echo 'Error: API 403: permission denied' >&2; exit 1`, `echo '[]'`, `echo '{}'`)
	_, err := FetchContext(context.Background(), Options{FlowBin: bin, WorkItemID: "wi_1", Attempts: 5, Interval: time.Millisecond})
	if err == nil || !strings.Contains(err.Error(), "API 403") {
		t.Fatalf("expected 403 error, got %v", err)
	}
	calls, _ := os.ReadFile(log)
	if n := strings.Count(string(calls), "items get"); n != 1 {
		t.Fatalf("expected no retry on 403, got %d calls", n)
	}

	// Persistent transient failure exhausts attempts.
	bin, log = fakeFlow(t, `echo 'Error: API 502: bad gateway' >&2; exit 1`, `echo '[]'`, `echo '{}'`)
	if _, err := FetchContext(context.Background(), Options{FlowBin: bin, WorkItemID: "wi_1", Attempts: 3, Interval: time.Millisecond}); err == nil {
		t.Fatal("expected error after exhausting attempts")
	}
	calls, _ = os.ReadFile(log)
	if n := strings.Count(string(calls), "items get"); n != 3 {
		t.Fatalf("expected 3 attempts, got %d", n)
	}

	// Invalid JSON fails fast.
	bin, _ = fakeFlow(t, `echo 'garbage'`, `echo '[]'`, `echo '{}'`)
	if _, err := FetchContext(context.Background(), Options{FlowBin: bin, WorkItemID: "wi_1", Attempts: 3}); !errors.Is(err, ErrInvalidResponse) {
		t.Fatalf("expected ErrInvalidResponse, got %v", err)
	}

	// Missing binary is not retried.
	if _, err := FetchContext(context.Background(), Options{FlowBin: filepath.Join(t.TempDir(), "nope"), WorkItemID: "wi_1", Attempts: 3, Interval: time.Second}); err == nil {
		t.Fatal("expected error for missing binary")
	}

	// Empty id.
	if _, err := FetchContext(context.Background(), Options{FlowBin: bin}); err == nil {
		t.Fatal("expected error for empty work item id")
	}
}

func TestReportBeforeHandIn(t *testing.T) {
	for _, tpl := range []Template{{}, {NoGit: true}} {
		for _, prompt := range []string{FormatPrompt(Context{Template: tpl}), tpl.ContinuePrompt("wi_1", "step", 1, 3, nil)} {
			before, _, found := strings.Cut(prompt, "flow items transition")
			if !found || !strings.Contains(before, "BEFORE the hand-in command, as text of its own. Nothing written after the hand-in is kept.") {
				t.Errorf("missing report instruction: %s", prompt)
			}
		}
	}
}

func TestWorkItemDeadline(t *testing.T) {
	start := time.Date(2026, 12, 23, 4, 0, 0, 0, time.UTC)
	at := func(d time.Duration) time.Time { return start.Add(d) }
	for _, tc := range []struct {
		name    string
		item    WorkItem
		want    time.Time
		ignored int
	}{
		{"none", WorkItem{}, time.Time{}, 0},
		{"due_at", WorkItem{DueAt: "2026-12-23T04:30:00Z"}, at(30 * time.Minute), 0},
		{"due_at with zone", WorkItem{DueAt: "2026-12-22T23:20:00-05:00"}, at(20 * time.Minute), 0},
		{"due_at field", WorkItem{Fields: map[string]any{"due_at": "2026-12-23T05:00:00Z"}}, at(time.Hour), 0},
		{"time_budget duration", WorkItem{Fields: map[string]any{"time_budget": "1h30m"}}, at(90 * time.Minute), 0},
		{"time_budget minutes", WorkItem{Fields: map[string]any{"time_budget": float64(25)}}, at(25 * time.Minute), 0},
		{"time_budget minutes text", WorkItem{Fields: map[string]any{"time_budget": "40"}}, at(40 * time.Minute), 0},
		{"earlier of both", WorkItem{DueAt: "2026-12-23T05:00:00Z", Fields: map[string]any{"time_budget": "20m"}}, at(20 * time.Minute), 0},
		{"earlier due_at", WorkItem{DueAt: "2026-12-23T04:10:00Z", Fields: map[string]any{"time_budget": "20m"}}, at(10 * time.Minute), 0},
		{"bad values", WorkItem{DueAt: "tomorrow", Fields: map[string]any{"time_budget": "-5m"}}, time.Time{}, 2},
		{"bad type", WorkItem{Fields: map[string]any{"time_budget": true}}, time.Time{}, 1},
		{"null budget", WorkItem{Fields: map[string]any{"time_budget": nil}}, time.Time{}, 0},
	} {
		got, ignored := tc.item.Deadline(start)
		if !got.Equal(tc.want) || len(ignored) != tc.ignored {
			t.Errorf("%s: %v %q, want %v and %d ignored", tc.name, got, ignored, tc.want, tc.ignored)
		}
	}
}

func TestWorkItemDueAtDecodedAndShown(t *testing.T) {
	var it WorkItem
	if err := json.Unmarshal([]byte(`{"id":"wi_1","current_step_id":"s","due_at":"2026-12-23T04:30:00Z"}`), &it); err != nil {
		t.Fatal(err)
	}
	if it.DueAt != "2026-12-23T04:30:00Z" {
		t.Fatalf("due_at %q", it.DueAt)
	}
	if p := FormatPrompt(Context{Item: it}); !strings.Contains(p, "- **Due at:** `2026-12-23T04:30:00Z`\n") {
		t.Fatalf("prompt without due_at:\n%s", p)
	}
}
