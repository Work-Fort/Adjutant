// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Work-Fort/Adjutant/native/internal/catalog"
	"github.com/Work-Fort/Adjutant/native/internal/check"
	"github.com/Work-Fort/Adjutant/native/internal/config"
	"github.com/Work-Fort/Adjutant/native/internal/hive"
	"github.com/Work-Fort/Adjutant/native/internal/llm"
	"github.com/Work-Fort/Adjutant/native/internal/network"
	"github.com/Work-Fort/Adjutant/native/internal/network/networktest"
)

func TestCompanyProxyTLS12(t *testing.T) { companyProxy(t, tls.VersionTLS12) }
func TestCompanyProxyTLS13(t *testing.T) { companyProxy(t, tls.VersionTLS13) }

// companyProxy checks a run and every provider client behind a proxy that needs
// a password and inspects traffic. The WorkFort services are reached directly.
func companyProxy(t *testing.T, version uint16) {
	out := networktest.InChild(t, func() {
		turn := 0
		company, workfort := networktest.NewCA(t, "company"), networktest.NewCA(t, "workfort")
		proxy := networktest.NewProxy(t, company, version, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1/responses" {
				_, _ = io.WriteString(w, "{}")
				return
			}
			turn++
			item := `{"type":"function_call","call_id":"c1","name":"bash","arguments":"{\"command\":\"curl -fsS https://tool.example/x > result.txt\"}"}`
			if turn == 2 {
				item = `{"type":"message","role":"assistant","content":[{"type":"output_text","text":"finished"}]}`
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, `data: {"type":"response.completed","response":{"id":"resp","status":"completed","output":[`+item+`]}}`+"\n\n")
		})
		service := networktest.NewServer(t, workfort)
		baseEnv(t, "")
		t.Setenv("FLOW_WORK_ITEM_ID", "")
		t.Setenv("ADJUTANT_HARNESS", "responses-loop")
		t.Setenv("ADJUTANT_OPENAI_BASE_URL", "https://llm.example/v1")
		t.Setenv("ADJUTANT_OPENAI_MODEL", "m")
		t.Setenv("ADJUTANT_TLS_CA", "")
		t.Setenv(network.ExtraCAFileEnv, company.File)
		t.Setenv(network.ProxyFileEnv, networktest.WriteFile(t, "HTTPS_PROXY="+proxy.URL+"\n"))

		var stdout bytes.Buffer
		if code := run([]string{"--prompt-file", "-"}, strings.NewReader("go"), &stdout); code != 0 || strings.TrimSpace(stdout.String()) != "finished" {
			t.Fatalf("code=%d stdout=%q", code, stdout.String())
		}
		name := tls.VersionName(version) + " https://"
		llmCall, toolCall := name+"llm.example/v1/responses", name+"tool.example/x"
		if got := proxy.Requests(); !slices.Equal(got, []string{llmCall, toolCall, llmCall}) {
			t.Errorf("requests %q", got)
		}
		if got := readFile(t, filepath.Join(os.Getenv("ADJUTANT_WORKSPACE"), "result.txt")); got != "{}" {
			t.Errorf("result.txt = %q", got)
		}

		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		// Also with a CA file of its own, which used to require TLS 1.3.
		for _, tlsCfg := range []config.TLSConfig{{}, {CAFile: workfort.File}} {
			for _, tc := range []struct{ provider, harness, chat, models string }{
				{config.ProviderOpenAICompatible, config.HarnessOpenAILoop, "/v1/chat/completions", "/v1/models"},
				{config.ProviderGoogle, config.HarnessOpenAILoop, "/v1/chat/completions", "/v1/models"},
				{config.ProviderOpenAICompatible, config.HarnessResponsesLoop, "/v1/responses", "/v1/models"},
				{config.ProviderAnthropic, config.HarnessAnthropicLoop, "/v1/messages", "/v1/models"},
				{config.ProviderOpenAIChatGPT, config.HarnessResponsesLoop, "/v1/responses", "/v1/models"},
			} {
				base := "https://llm.example/v1"
				if tc.harness == config.HarnessAnthropicLoop {
					base = "https://llm.example"
				}
				// The base URL is set directly: Finalize pins openai-chatgpt to
				// the official one, which no test may reach.
				cfg := config.Config{Provider: tc.provider, Harness: tc.harness, OpenAIBaseURL: base, OpenAITLS: tlsCfg,
					PlanUsage: tc.provider == config.ProviderOpenAIChatGPT}
				c, err := newCompleter(cfg)
				if err != nil {
					t.Fatal(err)
				}
				// The answers are empty; only the way to the provider matters.
				_, err = c.Complete(ctx, llm.ChatRequest{Model: "m", Messages: []llm.Message{{Role: "user", Content: "hi"}}})
				if got := proxy.Requests(); !slices.Contains(got, name+"llm.example"+tc.chat) {
					t.Errorf("%s %s: requests %q, error %v", tc.provider, tc.harness, got, err)
				}
				_, _, err = discoverModels(ctx, cfg)
				if got := proxy.Requests(); !slices.Contains(got, name+"llm.example"+tc.models) {
					t.Errorf("%s %s models: requests %q, error %v", tc.provider, tc.harness, got, err)
				}
			}
		}

		// Hive never goes through the proxy, whether or not it is on loopback.
		hiveTLS := config.TLSConfig{CAFile: workfort.File}
		_, _ = hive.FetchProvisioning(ctx, service.URL, "token", hiveTLS, 1, time.Millisecond, "")
		if err := hive.PushModels(ctx, service.URL, "token", hiveTLS, "acct", []catalog.Model{{ID: "m"}}, false); err != nil {
			t.Error(err)
		}
		if got := service.Requests(); len(got) != 2 {
			t.Errorf("Hive requests %q", got)
		}
		if err := hive.PushModels(ctx, "https://hive.invalid", "token", hiveTLS, "acct", []catalog.Model{{ID: "m"}}, false); err == nil {
			t.Error("no error for a Hive that does not exist")
		}
		if got := proxy.Requests(); len(got) != 0 {
			t.Errorf("Hive requests through the proxy: %q", got)
		}

		// The provider test goes the same way and leaves nothing behind.
		checkRun := func(wantCode int, want check.Result) {
			t.Helper()
			t.Setenv("ADJUTANT_STATE_DIR", t.TempDir())
			t.Setenv("TMPDIR", t.TempDir())
			t.Setenv("SSL_CERT_FILE", "")
			turn = 1
			stdout.Reset()
			code := run([]string{"--check"}, nil, &stdout)
			var report check.Report
			if err := json.Unmarshal(stdout.Bytes(), &report); err != nil || code != wantCode || report.Result != want {
				t.Errorf("check: code %d, output %s", code, stdout.String())
			}
			for _, name := range []string{"ADJUTANT_STATE_DIR", "TMPDIR"} {
				if left, _ := os.ReadDir(os.Getenv(name)); len(left) != 0 {
					t.Errorf("check left %v in %s", left, name)
				}
			}
		}
		checkRun(0, check.OK)
		if got := proxy.Requests(); !slices.Equal(got, []string{llmCall}) {
			t.Errorf("check requests %q", got)
		}

		// A failed run logs neither the address nor the password.
		proxy.Close()
		checkRun(79, check.Unreachable)
		if code := run([]string{"--prompt-file", "-"}, strings.NewReader("go"), &stdout); code != 1 {
			t.Errorf("code=%d without the proxy", code)
		}
		log.Printf("git: could not reach %s", proxy.URL)
	})
	for _, want := range []string{"check: unreachable (provider=openai-compatible, harness=responses-loop, model=m): could not connect to the proxy: connection refused",
		"one-shot turn failed", "git: could not reach [proxy]"} {
		if !strings.Contains(out, want) {
			t.Errorf("the log does not contain %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "127.0.0.1") || strings.Contains(out, "s3cret") {
		t.Errorf("the log names the proxy:\n%s", out)
	}
}

func TestBadNetworkFilesStopTheRunner(t *testing.T) {
	for _, variable := range []string{network.ProxyFileEnv, network.ExtraCAFileEnv} {
		for _, args := range [][]string{nil, {"models"}, {"--check"}, {"--prompt-file", "-"}, {"--auth-keeper"}} {
			baseEnv(t, "")
			t.Setenv(network.ProxyFileEnv, "")
			t.Setenv(network.ExtraCAFileEnv, "")
			t.Setenv(variable, filepath.Join(t.TempDir(), "missing"))
			var logs bytes.Buffer
			log.SetOutput(&logs)
			var stdout bytes.Buffer
			code := run(args, strings.NewReader("go"), &stdout)
			log.SetOutput(os.Stderr)
			if code != 2 || !strings.Contains(logs.String(), "network settings: "+variable+": ") {
				t.Errorf("%s %v: code %d, log %s", variable, args, code, logs.String())
			}
			if checks := slices.Contains(args, "--check"); checks != strings.Contains(stdout.String(), `"result":"failed"`) {
				t.Errorf("%s %v: output %s", variable, args, stdout.String())
			}
		}
	}
}
