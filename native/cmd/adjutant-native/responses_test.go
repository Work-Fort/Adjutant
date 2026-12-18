// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Work-Fort/Adjutant/native/internal/usagelog"
)

// A one-shot run over the Responses API executes its tool call and records the
// tokens of each response.
func TestPromptFileOverResponses(t *testing.T) {
	n := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/responses" {
			t.Errorf("path %s", r.URL.Path)
		}
		n++
		item := `{"type":"function_call","call_id":"c1","name":"bash","arguments":"{\"command\":\"printf ok > result.txt\"}"}`
		if n == 2 {
			item = `{"type":"message","role":"assistant","content":[{"type":"output_text","text":"finished"}]}`
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, `data: {"type":"response.completed","response":{"id":"resp","status":"completed","output":[`+item+`],"usage":{"input_tokens":7,"input_tokens_details":{"cached_tokens":2},"output_tokens":3,"total_tokens":10}}}`+"\n\n")
	}))
	defer srv.Close()
	baseEnv(t, "")
	t.Setenv("ADJUTANT_HARNESS", "responses-loop")
	t.Setenv("ADJUTANT_ACCOUNT", "acct")
	t.Setenv("ADJUTANT_OPENAI_BASE_URL", srv.URL+"/v1")
	t.Setenv("ADJUTANT_OPENAI_MODEL", "m")

	var stdout bytes.Buffer
	if code := run([]string{"--prompt-file", "-"}, strings.NewReader("go"), &stdout); code != 0 || strings.TrimSpace(stdout.String()) != "finished" {
		t.Fatalf("code=%d stdout=%q", code, stdout.String())
	}
	if got := readFile(t, filepath.Join(os.Getenv("ADJUTANT_WORKSPACE"), "result.txt")); got != "ok" {
		t.Errorf("result.txt = %q", got)
	}
	files, _ := filepath.Glob(filepath.Join(os.Getenv("ADJUTANT_STATE_DIR"), usagelog.Dir, "*.jsonl"))
	if len(files) != 1 {
		t.Fatalf("usage files %v", files)
	}
	lines := strings.Split(strings.TrimSpace(readFile(t, files[0])), "\n")
	var e usagelog.Entry
	if err := json.Unmarshal([]byte(lines[0]), &e); err != nil || len(lines) != 2 {
		t.Fatalf("lines %q, err %v", lines, err)
	}
	if e.SessionID == "" || e.Account != "acct" || e.Provider != "openai-compatible" || *e.InputTokens != 7 || *e.CachedTokens != 2 || e.ReasoningTokens != nil {
		t.Errorf("entry %s", lines[0])
	}
}
