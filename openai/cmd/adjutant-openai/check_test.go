// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/Work-Fort/Adjutant/openai/internal/tlstest"
)

const (
	checkKey  = "sk-check-SECRET-key"
	checkLeak = "PROVIDER-OUTPUT"
)

// checkAPI is a harness with the answers of its provider.
type checkAPI struct {
	provider, harness, path string
	ok, cutOff              string // event streams
	refused, noModel, limit string // error bodies for 401, 404 and 429
}

var checkAPIs = []checkAPI{
	{
		provider: "openai-compatible", harness: "openai-loop", path: "/v1/chat/completions",
		ok:      `data: {"id":"1","choices":[{"delta":{"content":"` + checkLeak + `"},"finish_reason":"stop"}]}` + "\n\ndata: [DONE]\n\n",
		cutOff:  `data: {"id":"1","choices":[{"delta":{},"finish_reason":"length"}]}` + "\n\ndata: [DONE]\n\n",
		refused: `{"error":{"message":"` + checkLeak + ` ` + checkKey + `","code":"invalid_api_key"}}`,
		noModel: `{"error":{"message":"` + checkLeak + `","code":"model_not_found"}}`,
		limit:   `{"error":{"message":"` + checkLeak + `","code":"insufficient_quota"}}`,
	},
	{
		provider: "openai-compatible", harness: "responses-loop", path: "/v1/responses",
		ok:      `data: {"type":"response.completed","response":{"id":"1","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"` + checkLeak + `"}]},{"type":"` + checkLeak + `"}]}}` + "\n\n",
		cutOff:  `data: {"type":"response.incomplete","response":{"id":"1","incomplete_details":{"reason":"max_output_tokens"}}}` + "\n\n",
		refused: `{"error":{"message":"` + checkLeak + `","code":"invalid_api_key"}}`,
		noModel: `{"error":{"message":"` + checkLeak + `","code":"model_not_found"}}`,
		limit:   `{"error":{"message":"` + checkLeak + `","code":"rate_limit_exceeded"}}`,
	},
	{
		provider: "google", harness: "openai-loop", path: "/v1/chat/completions",
		ok:      `data: {"choices":[{"delta":{"content":"` + checkLeak + `"},"finish_reason":"stop"}]}` + "\n\n",
		cutOff:  `data: {"id":"1","choices":[{"delta":{},"finish_reason":"length"}]}` + "\n\n",
		refused: `[{"error":{"message":"` + checkLeak + `","code":401,"status":"UNAUTHENTICATED"}}]`,
		noModel: `[{"error":{"message":"models/x is not found for API version v1main, ` + checkLeak + `","code":404,"status":"NOT_FOUND"}}]`,
		limit:   `[{"error":{"message":"` + checkLeak + `","code":429,"status":"RESOURCE_EXHAUSTED"}}]`,
	},
	{
		provider: "anthropic", harness: "anthropic-loop", path: "/v1/messages",
		ok:      anthropicStream(`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":"`+checkLeak+`"}}`, "end_turn"),
		cutOff:  anthropicStream(`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`, "max_tokens"),
		refused: `{"type":"error","error":{"type":"authentication_error","message":"` + checkLeak + `"}}`,
		noModel: `{"type":"error","error":{"type":"not_found_error","message":"model: ` + checkLeak + `"}}`,
		limit:   `{"type":"error","error":{"type":"rate_limit_error","message":"` + checkLeak + `"}}`,
	},
}

func anthropicStream(block, stop string) string {
	var b strings.Builder
	for _, e := range []string{
		`{"type":"message_start","message":{"id":"m","type":"message","role":"assistant","model":"x","content":[],"stop_reason":null,"usage":{"input_tokens":1,"output_tokens":1}}}`,
		block,
		`{"type":"content_block_stop","index":0}`,
		`{"type":"message_delta","delta":{"stop_reason":"` + stop + `"},"usage":{"output_tokens":2}}`,
		`{"type":"message_stop"}`,
	} {
		var p struct{ Type string }
		_ = json.Unmarshal([]byte(e), &p)
		fmt.Fprintf(&b, "event: %s\ndata: %s\n\n", p.Type, e)
	}
	return b.String()
}

// setEnv configures the harness with url as its provider. Variables that a
// check ignores are set to values that would fail.
func (a checkAPI) setEnv(t *testing.T, url string) {
	t.Helper()
	baseEnv(t, "")
	key := filepath.Join(t.TempDir(), "key")
	if err := os.WriteFile(key, []byte(checkKey+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for k, v := range map[string]string{
		"ADJUTANT_PROVIDER":               a.provider,
		"ADJUTANT_HARNESS":                a.harness,
		"ADJUTANT_OPENAI_API_KEY_FILE":    key,
		"ADJUTANT_OPENAI_BASE_URL":        url + strings.TrimSuffix(strings.TrimSuffix(strings.TrimSuffix(a.path, "/chat/completions"), "/responses"), "/v1/messages"),
		"ADJUTANT_ANTHROPIC_BASE_URL":     "",
		"ADJUTANT_ANTHROPIC_API_KEY":      "",
		"ADJUTANT_ANTHROPIC_API_KEY_FILE": "",
		"ADJUTANT_GOOGLE_API_KEY_FILE":    "",
		"ADJUTANT_OPENAI_MODEL":           "the-model",
		"ADJUTANT_REASONING_EFFORT":       "high",
		"ADJUTANT_STATE_DIR":              "/nonexistent/state",
		"ADJUTANT_WORKSPACE":              "/nonexistent/workspace",
		"ADJUTANT_SHARKFIN_BIN":           "/nonexistent/sharkfin",
		"ADJUTANT_GIT_REPO":               "/nonexistent/repo",
		"HIVE_TOKEN_FILE":                 "/nonexistent/token",
		"FLOW_WORK_ITEM_ID":               "wi_1",
	} {
		t.Setenv(k, v)
	}
}

// checkRun runs --check and returns the exit code, the report and the log. It
// fails if anything else than the report is printed, or anything secret.
func checkRun(t *testing.T, args ...string) (int, map[string]string, string) {
	t.Helper()
	var stdout, logs bytes.Buffer
	log.SetOutput(&logs)
	defer log.SetOutput(os.Stderr)
	code := run(append([]string{"--check"}, args...), strings.NewReader(""), &stdout)
	var report map[string]string
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil || strings.Count(stdout.String(), "\n") != 1 || len(report) != 4 {
		t.Fatalf("stdout %q is not one report (%v); log:\n%s", stdout.String(), err, logs.String())
	}
	for _, secret := range []string{checkKey, checkLeak} {
		if strings.Contains(stdout.String()+logs.String(), secret) {
			t.Errorf("%q was printed; stdout %s, log:\n%s", secret, stdout.String(), logs.String())
		}
	}
	if strings.Contains(stdout.String(), "://") {
		t.Errorf("stdout has a URL: %s", stdout.String())
	}
	return code, report, logs.String()
}

func requireCheck(t *testing.T, code int, result string, args ...string) map[string]string {
	t.Helper()
	got, report, logs := checkRun(t, args...)
	if got != code || report["result"] != result {
		t.Fatalf("exit code %d, report %v; want %d, %s; log:\n%s", got, report, code, result, logs)
	}
	return report
}

func TestCheckResults(t *testing.T) {
	for _, api := range checkAPIs {
		for _, tc := range []struct {
			name   string
			status int
			body   string
			code   int
			result string
		}{
			{"ok", 200, api.ok, 0, "ok"},
			{"output limit", 200, api.cutOff, 0, "ok"},
			{"key refused", 401, api.refused, 77, "sign_in_rejected"},
			{"unknown model", 404, api.noModel, 78, "model_not_found"},
			{"limit", 429, api.limit, 80, "limit_reached"},
			{"no credit", 402, `{"error":{"type":"billing_error","message":"` + checkLeak + `"}}`, 80, "limit_reached"},
			{"wrong path", 404, "404 page not found", 1, "failed"},
			{"no tool support", 400, `{"error":{"type":"invalid_request_error","message":"` + checkLeak + ` model does not support tools"}}`, 1, "failed"},
			{"server error", 500, `{"error":{"message":"` + checkLeak + `"}}`, 1, "failed"},
			{"web page", 200, "<html>" + checkLeak + "</html>", 1, "failed"},
		} {
			t.Run(api.provider+"/"+api.harness+"/"+tc.name, func(t *testing.T) {
				var requests []map[string]any
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					var body map[string]any
					_ = json.NewDecoder(r.Body).Decode(&body)
					requests = append(requests, body)
					if r.URL.Path != api.path {
						t.Errorf("path %s, want %s", r.URL.Path, api.path)
					}
					w.Header().Set("Content-Type", "text/event-stream")
					w.Header().Set("Retry-After", "1")
					w.WriteHeader(tc.status)
					_, _ = io.WriteString(w, tc.body)
				}))
				defer srv.Close()
				api.setEnv(t, srv.URL)
				report := requireCheck(t, tc.code, tc.result)
				if report["provider"] != api.provider || report["harness"] != api.harness || report["model"] != "the-model" {
					t.Errorf("report %v", report)
				}
				if len(requests) != 1 {
					t.Fatalf("%d requests, want 1", len(requests))
				}
				if tools, _ := requests[0]["tools"].([]any); len(tools) != 2 {
					t.Errorf("the request has not the tools of a turn: %v", requests[0])
				}
				if body := fmt.Sprint(requests[0]); api.harness != "anthropic-loop" && !strings.Contains(body, "high") {
					t.Errorf("the request has no reasoning effort: %v", body)
				}
			})
		}
	}
}

// Endpoints without an error code for an unknown model.
func TestCheckModelNotFoundByText(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   string
		result string
	}{
		{404, `{"error":{"message":"model \"x\" not found, try pulling it first","type":"api_error","code":null}}`, "model_not_found"},
		{404, `{"object":"error","message":"The model ` + "`org/x-1.5`" + ` does not exist.","type":"NotFoundError","code":404}`, "model_not_found"},
		{400, `{"error":{"message":"Model Not Exist","type":"invalid_request_error","code":"invalid_request_error"}}`, "model_not_found"},
		{400, `{"error":{"message":"foo is not a valid model ID","code":400}}`, "model_not_found"},
		{404, `{"error":{"message":"Invalid URL (POST /v1/v1/chat/completions)","type":"invalid_request_error","code":null}}`, "failed"},
		{404, `{"error":{"message":"No endpoints found that support tool use.","code":404}}`, "failed"},
		{400, `{"error":{"message":"registry.local/x does not support tools","type":7}}`, "failed"},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(tc.status)
			_, _ = io.WriteString(w, tc.body)
		}))
		checkAPIs[0].setEnv(t, srv.URL)
		if _, report, logs := checkRun(t); report["result"] != tc.result {
			t.Errorf("%s: %s, want %s; log:\n%s", tc.body, report["result"], tc.result, logs)
		}
		srv.Close()
	}
}

func TestCheckUnreachable(t *testing.T) {
	closed, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	refusedURL := "http://" + closed.Addr().String()
	_ = closed.Close()
	plain := httptest.NewServer(http.NotFoundHandler())
	defer plain.Close()
	hangUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		conn, _, _ := w.(http.Hijacker).Hijack()
		_ = conn.Close()
	}))
	defer hangUp.Close()
	for _, api := range checkAPIs {
		for name, url := range map[string]string{
			"refused":       refusedURL,
			"unknown host":  "http://adjutant-check.invalid",
			"not trusted":   tlstest.NewServer(t, "other").URL,
			"no TLS":        strings.Replace(plain.URL, "http:", "https:", 1),
			"hangs up":      hangUp.URL,
			"rewritten URL": strings.Replace(refusedURL, "127.0.0.1", "localhost", 1),
		} {
			t.Run(api.provider+"/"+api.harness+"/"+name, func(t *testing.T) {
				api.setEnv(t, url)
				if name == "rewritten URL" {
					t.Setenv("ADJUTANT_LOCAL_MODE", "gateway.invalid")
				}
				requireCheck(t, 79, "unreachable")
			})
		}
	}
}

// hangingProvider accepts requests and never answers.
func hangingProvider(t *testing.T, onRequest func()) string {
	release := make(chan struct{})
	var once sync.Once
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		once.Do(onRequest)
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(func() { close(release); srv.Close() })
	return srv.URL
}

func TestCheckTimeoutAndSignal(t *testing.T) {
	for _, api := range checkAPIs {
		t.Run(api.provider+"/"+api.harness, func(t *testing.T) {
			api.setEnv(t, hangingProvider(t, func() {}))
			started := time.Now()
			requireCheck(t, 82, "timeout", "--check-timeout", "300ms")
			if d := time.Since(started); d > 5*time.Second {
				t.Errorf("took %s", d)
			}
			api.setEnv(t, hangingProvider(t, func() { _ = syscall.Kill(os.Getpid(), syscall.SIGTERM) }))
			started = time.Now()
			requireCheck(t, 1, "failed")
			if d := time.Since(started); d > 5*time.Second {
				t.Errorf("ended %s after the signal", d)
			}
		})
	}
}

func TestCheckConfiguration(t *testing.T) {
	compatible, google, native := checkAPIs[0], checkAPIs[2], checkAPIs[3]
	for _, tc := range []struct {
		name   string
		api    checkAPI
		env    map[string]string
		args   []string
		code   int
		result string
	}{
		{"missing key file", compatible, map[string]string{"ADJUTANT_OPENAI_API_KEY_FILE": "/nonexistent/key"}, nil, 77, "sign_in_rejected"},
		{"missing key file for google", google, map[string]string{"ADJUTANT_OPENAI_API_KEY_FILE": "/nonexistent/key"}, nil, 77, "sign_in_rejected"},
		{"missing key file for anthropic", native, map[string]string{"ADJUTANT_OPENAI_API_KEY_FILE": "/nonexistent/key"}, nil, 77, "sign_in_rejected"},
		{"missing credential_ref", compatible, map[string]string{"ADJUTANT_SECRETS_DIR": "/nonexistent", "ADJUTANT_CREDENTIAL_REF": "ref"}, nil, 77, "sign_in_rejected"},
		{"no key for google", google, map[string]string{"ADJUTANT_OPENAI_API_KEY_FILE": ""}, nil, 77, "sign_in_rejected"},
		{"no model", compatible, map[string]string{"ADJUTANT_OPENAI_MODEL": ""}, nil, 2, "failed"},
		{"no base URL", compatible, map[string]string{"ADJUTANT_OPENAI_BASE_URL": ""}, nil, 2, "failed"},
		{"unknown provider", compatible, map[string]string{"ADJUTANT_PROVIDER": "nobody"}, nil, 2, "failed"},
		{"missing CA file", compatible, map[string]string{"ADJUTANT_OPENAI_TLS_CA": "/nonexistent/ca"}, nil, 2, "failed"},
		{"unknown flag", compatible, nil, []string{"--bogus"}, 2, "failed"},
		{"argument", compatible, nil, []string{"now"}, 2, "failed"},
		{"no time", compatible, nil, []string{"--check-timeout", "0"}, 2, "failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.api.setEnv(t, "http://127.0.0.1:1")
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			report := requireCheck(t, tc.code, tc.result, tc.args...)
			if tc.code == 77 && (report["provider"] != tc.api.provider || report["harness"] != tc.api.harness || report["model"] != "the-model") {
				t.Errorf("report %v", report)
			}
		})
	}
}

func TestCheckUsesHiveProfile(t *testing.T) {
	native := checkAPIs[3]
	var key string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key = r.Header.Get("X-Api-Key")
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, native.ok)
	}))
	defer srv.Close()
	secrets := t.TempDir()
	if err := os.WriteFile(filepath.Join(secrets, "ref"), []byte(checkKey), 0o600); err != nil {
		t.Fatal(err)
	}
	profile := func(runtime, ref string) string {
		return fmt.Sprintf(`{"runtime":%q,"provider":"anthropic","model":"from-hive","base_url":%q,"credential_ref":%q,"profile_revision":3}`, runtime, srv.URL, ref)
	}
	for _, tc := range []struct {
		name, profile, result string
		code                  int
	}{
		{"ok", profile("adjutant-openai", "ref"), "ok", 0},
		{"missing key", profile("adjutant-openai", "gone"), "sign_in_rejected", 77},
		{"other runtime", profile("adjutant-acp", "ref"), "failed", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var pushes []string
			hive := fakeHive(t, tc.profile, &pushes)
			checkAPIs[0].setEnv(t, "http://127.0.0.1:1")
			t.Setenv("ADJUTANT_HARNESS", "")
			t.Setenv("HIVE_URL", hive.URL)
			t.Setenv("HIVE_TOKEN_FILE", "")
			t.Setenv("ADJUTANT_SECRETS_DIR", secrets)
			report := requireCheck(t, tc.code, tc.result)
			if tc.code != 2 && (report["provider"] != "anthropic" || report["harness"] != "anthropic-loop" || report["model"] != "from-hive") {
				t.Errorf("report %v", report)
			}
		})
	}
	if key != checkKey {
		t.Error("the key of the profile was not used")
	}

	t.Run("no Hive", func(t *testing.T) {
		checkAPIs[0].setEnv(t, srv.URL)
		t.Setenv("HIVE_URL", "http://127.0.0.1:1")
		t.Setenv("HIVE_TOKEN_FILE", "")
		t.Setenv("ADJUTANT_HIVE_RETRY_INTERVAL", "10ms")
		requireCheck(t, 1, "failed")
	})
}
