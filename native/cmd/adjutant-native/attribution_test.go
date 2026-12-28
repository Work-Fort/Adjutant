// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/Work-Fort/Adjutant/native/internal/llm"
	"github.com/Work-Fort/Adjutant/native/internal/usagelog"
)

// startWebhookSink serves a sink for the webhooks of a whole run.
func startWebhookSink(t *testing.T) (*webhookSink, string) {
	t.Helper()
	sink := &webhookSink{}
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		sink.mu.Lock()
		defer sink.mu.Unlock()
		sink.bodies = append(sink.bodies, body)
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { webhooks = nil; turnSession.Store(nil); webhookAgent.Store(nil); webhookAgentID.Store(nil) })
	return sink, srv.URL
}

// logLines returns the lines of the month files of dir in the state directory.
func logLines(t *testing.T, state, dir string) []string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(state, dir, "*.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for _, f := range files { // in the order of the months
		lines = append(lines, strings.Split(strings.TrimSpace(readFile(t, f)), "\n")...)
	}
	return lines
}

var (
	goldenTimes    = regexp.MustCompile(`"\d{4}-\d\d-\d\dT[^"]*Z"`)
	goldenDuration = regexp.MustCompile(`"duration":"[^"]*"`)
	goldenVersion  = regexp.MustCompile(`"adjutant_version":"[^"]*",?`)
)

// requireGolden compares the logs and webhooks of a run with a file in
// testdata. Each random ID becomes a name; the same ID gets the same name.
func requireGolden(t *testing.T, name, state string, sink *webhookSink) {
	t.Helper()
	var b strings.Builder
	section := func(title string, lines []string) {
		fmt.Fprintf(&b, "# %s\n", title)
		for _, l := range lines {
			fmt.Fprintln(&b, l)
		}
	}
	section("usage/*.jsonl", logLines(t, state, usagelog.Dir))
	section("limits/*.jsonl", logLines(t, state, "limits"))
	var bodies, ids []string
	for _, body := range sink.list() {
		var ev map[string]any
		if err := json.Unmarshal(body, &ev); err != nil {
			t.Fatal(err)
		}
		line, _ := json.Marshal(ev) // protojson varies its spacing
		bodies = append(bodies, string(line))
		data := ev["data"].(map[string]any)
		event := data["meta"].(map[string]any)["metadata"].(map[string]any)["event_id"]
		ids = append(ids, fmt.Sprint(data["session_id"]), "session-1", fmt.Sprint(data["turn_id"]), "turn-1", fmt.Sprint(event), "event-1")
	}
	section("webhooks", bodies)
	if len(bodies) != 1 {
		t.Fatalf("%d webhooks, want 1:\n%s", len(bodies), b.String())
	}
	got := strings.NewReplacer(ids...).Replace(b.String())
	got = goldenTimes.ReplaceAllString(got, `"2027-01-01T00:00:00Z"`)
	got = goldenDuration.ReplaceAllString(got, `"duration":"1s"`)
	got = goldenVersion.ReplaceAllString(got, "")
	if want := readFile(t, filepath.Join("testdata", name)); got != want {
		t.Errorf("%s: got\n%s\nwant\n%s", name, got, want)
	}
}

// attributionEnv is a Flow worker with Hive and a webhook sink.
func attributionEnv(t *testing.T, sinkURL string) map[string]string {
	t.Helper()
	hive := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"agent":{"id":"agent-1","name":"Example Agent","runtime":"openai"},"profile":null}`)
	}))
	t.Cleanup(hive.Close)
	return map[string]string{
		"HIVE_URL": hive.URL, "HIVE_TOKEN": "", "ADJUTANT_EXPECTED_RUNTIME": "", "ADJUTANT_HIVE_RETRY_ATTEMPTS": "1",
		"ADJUTANT_SHARKFIN_BIN": "/nonexistent/sharkfin", "ADJUTANT_AGENT_NAME": "example",
		"ADJUTANT_ACCOUNT": "example-account", "ADJUTANT_PROVIDER": "", "ADJUTANT_HARNESS": "",
		"ADJUTANT_WEBHOOK_URLS": sinkURL, "ADJUTANT_WEBHOOK_EVENTS": "", "ADJUTANT_WEBHOOK_SECRET_FILE": "",
		"FLOW_TEAM_ID": "team_1", "FLOW_PROJECT_ID": "proj_1", "FLOW_INSTANCE_ID": "ins_1", "FLOW_WORKER_RUN_ID": "run_1",
	}
}

// Every response of a turn and its turn.finished share the session, turn,
// agent and Flow IDs.
func TestAttributionOfMultiResponseTurn(t *testing.T) {
	sink, url := startWebhookSink(t)
	w, code, _, logs := runItemWorker(t, attributionEnv(t, url), func(n int, setStep func(string), w http.ResponseWriter, _ *http.Request) {
		w.Header().Set(answeredHeader, "1")
		message := `{"role":"assistant","tool_calls":[{"id":"c1","type":"function","function":{"name":"bash","arguments":"{\"command\":\"true\"}"}}]}`
		if n == 2 {
			setStep("stp_df_local_review")
			message = `{"role":"assistant","content":"done"}`
		}
		_, _ = fmt.Fprintf(w, `{"id":"resp-%d","choices":[{"message":%s}],"usage":{"prompt_tokens":%d,"completion_tokens":5,"total_tokens":%d}}`, n, message, 10*n, 10*n+5)
	})
	if code != 0 {
		t.Fatalf("exit code %d; log:\n%s", code, logs)
	}
	requireGolden(t, "attribution-multi-response.golden", filepath.Join(w.dir, "state"), sink)
}

// A plan limit on the first request leaves no usage line; the limit line still
// matches the failed turn's turn.finished.
func TestAttributionOfLimitFirstTurn(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"error":{"code":"subscription_sharing_usage_limit_exceeded","message":"limit reached"}}`)
	}))
	t.Cleanup(api.Close)
	saved := newResponsesClient
	t.Cleanup(func() { newResponsesClient = saved })
	newResponsesClient = func(o llm.ResponsesOptions) (*llm.ResponsesClient, error) {
		o.BaseURL = api.URL + "/v1"
		return saved(o)
	}
	sink, url := startWebhookSink(t)
	env := attributionEnv(t, url)
	env["ADJUTANT_OPENAI_BASE_URL"] = "https://api.openai.com/v1" // plan usage accepts no other; never contacted
	env["ADJUTANT_OPENAI_PLAN_USAGE"] = "true"
	env["ADJUTANT_OPENAI_API_KEY"], env["ADJUTANT_OPENAI_API_KEY_FILE"] = "", ""
	w, code, _, logs := runItemWorker(t, env, func(int, func(string), http.ResponseWriter, *http.Request) {
		t.Error("request to the chat completions server")
	})
	if code != 80 {
		t.Fatalf("exit code %d, want 80; log:\n%s", code, logs)
	}
	if _, err := os.Stat(filepath.Join(w.dir, "state", usagelog.Dir)); !os.IsNotExist(err) {
		t.Errorf("a limit without usage wrote a usage line: %v", err)
	}
	requireGolden(t, "attribution-limit-first.golden", filepath.Join(w.dir, "state"), sink)
}

// Without Hive and Flow, a run records only its runtime and turn.
func TestAttributionStandalone(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"done"}}]}`)
	}))
	t.Cleanup(srv.Close)
	sink, url := startWebhookSink(t)
	baseEnv(t, "")
	for _, k := range []string{"FLOW_TEAM_ID", "FLOW_PROJECT_ID", "FLOW_INSTANCE_ID", "FLOW_WORK_ITEM_ID", "FLOW_WORKER_RUN_ID", "ADJUTANT_HARNESS"} {
		t.Setenv(k, "")
	}
	t.Setenv("ADJUTANT_WORKSPACE", filepath.Join(t.TempDir(), "workspace"))
	t.Setenv("ADJUTANT_AGENT_NAME", "example")
	t.Setenv("ADJUTANT_WEBHOOK_URLS", url)
	t.Setenv("ADJUTANT_OPENAI_BASE_URL", srv.URL)
	t.Setenv("ADJUTANT_OPENAI_MODEL", "m")
	if code := run([]string{"--prompt-file", "-"}, strings.NewReader("go"), io.Discard); code != 0 {
		t.Fatalf("exit code %d", code)
	}
	requireGolden(t, "attribution-standalone.golden", os.Getenv("ADJUTANT_STATE_DIR"), sink)
}
