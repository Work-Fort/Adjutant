// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/Work-Fort/Adjutant/native/internal/auth"
	"github.com/Work-Fort/Adjutant/native/internal/catalog"
	"github.com/Work-Fort/Adjutant/native/internal/config"
)

func TestAuthKeeperModes(t *testing.T) {
	dir := keeperEnv(t, "http://127.0.0.1:1")
	t.Setenv("ADJUTANT_AUTH_KEEPER_SHARE_DIR", filepath.Join(dir, "tokens"))
	if code, logs := runLogged(t, "--auth-keeper"); code != 2 || !strings.Contains(logs, "cannot be combined") {
		t.Errorf("both modes: code %d, log %s", code, logs)
	}
	t.Setenv("ADJUTANT_AUTH_KEEPER_ACCOUNT", "")
	t.Setenv("ADJUTANT_AUTH_KEEPER_CHATGPT_OUT", "")
	t.Setenv("ADJUTANT_AUTH_KEEPER_SHARE_DIR", "")
	if code, logs := runLogged(t, "--auth-keeper"); code != 2 || !strings.Contains(logs, "ADJUTANT_AUTH_KEEPER_SHARE_DIR") {
		t.Errorf("no mode: code %d, log %s", code, logs)
	}
	t.Setenv("ADJUTANT_AUTH_KEEPER_SHARE_DIR", filepath.Join(dir, "state", "tokens"))
	if code, logs := runLogged(t, "--auth-keeper"); code != 1 || !strings.Contains(logs, "outside the private state directory") {
		t.Errorf("share in state dir: code %d, log %s", code, logs)
	}
}

func TestAuthKeeperServesAllAssignedAccounts(t *testing.T) {
	var mu sync.Mutex
	opened := map[string]bool{}
	both := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer hive-keeper-key" {
			t.Errorf("%s without the keeper's identity", r.URL.Path)
		}
		account, isRequest := strings.CutSuffix(strings.TrimPrefix(r.URL.Path, "/v1/catalog/accounts/"), "/sign-in/request")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/catalog/sign-ins":
			_, _ = io.WriteString(w, `[{"account":"one","kind":"openai-chatgpt","credential_ref":"one","state":"sign_in_required","connected":false},
				{"account":"two","kind":"openai-chatgpt","credential_ref":"two","state":"sign_in_required","connected":false}]`)
		case r.Method == http.MethodPut && isRequest:
			w.WriteHeader(http.StatusNoContent)
			if opened[account] = true; len(opened) == 2 && both != nil {
				close(both)
				both = nil
			}
		case strings.HasSuffix(r.URL.Path, "/sealed"):
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	dir := keeperEnv(t, srv.URL)
	t.Setenv("ADJUTANT_AUTH_KEEPER_ACCOUNT", "")
	t.Setenv("ADJUTANT_AUTH_KEEPER_CHATGPT_OUT", "")
	t.Setenv("ADJUTANT_AUTH_KEEPER_SHARE_DIR", filepath.Join(dir, "tokens"))
	t.Setenv("ADJUTANT_AUTH_KEEPER_OUTPUT_MODE", "0644")

	var logs bytes.Buffer
	out := &syncWriter{w: &logs}
	log.SetOutput(out)
	defer log.SetOutput(os.Stderr)
	wait, exit := both, make(chan int, 1)
	go func() { exit <- run([]string{"--auth-keeper"}, strings.NewReader(""), io.Discard) }()
	select {
	case <-wait:
	case code := <-exit:
		t.Fatalf("exited %d:\n%s", code, logs.String())
	case <-time.After(20 * time.Second):
		t.Fatal("no request for both accounts")
	}
	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case code := <-exit:
		if code != 0 {
			t.Errorf("exit code %d", code)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("still up after SIGTERM")
	}
	for _, ref := range []string{"one", "two"} {
		if info, err := os.Stat(filepath.Join(dir, "tokens", ref)); err != nil || info.Mode().Perm() != 0o755 {
			t.Errorf("folder %s: %v %v", ref, info, err)
		}
	}
}

func TestPushPlanModels(t *testing.T) {
	var path, body string
	status := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		path, body = r.Method+" "+r.URL.Path, string(b)
		w.WriteHeader(status)
	}))
	defer srv.Close()
	var seen config.Config
	orig := discoverModelsFn
	discoverModelsFn = func(_ context.Context, cfg config.Config) ([]catalog.Model, bool, error) {
		seen = cfg
		return []catalog.Model{{ID: "gpt-5.5"}, {ID: "gpt-5.5"}}, true, nil
	}
	defer func() { discoverModelsFn = orig }()
	cfg := config.Config{HiveURL: srv.URL, TLS: config.TLSConfig{CAFile: "/ca"}, OpenAIAPIKeyFile: "/other"}
	if n, err := pushPlanModels(context.Background(), cfg, "one", "plan-token"); err != nil || n != 1 {
		t.Fatalf("%d, %v", n, err)
	}
	if path != "PUT /v1/catalog/accounts/one/models" || body != `{"models":[{"id":"gpt-5.5"}],"complete":true}` {
		t.Errorf("%s %s", path, body)
	}
	if seen.Provider != config.ProviderOpenAIChatGPT || seen.OpenAIBaseURL != config.OpenAIChatGPTBaseURL ||
		seen.OpenAIAPIKey != "plan-token" || seen.OpenAIAPIKeyFile != "" || seen.OpenAITLS.CAFile != "/ca" {
		t.Errorf("discovery with %+v", seen)
	}
	status = http.StatusForbidden
	if _, err := pushPlanModels(context.Background(), cfg, "one", "plan-token"); err == nil || !strings.Contains(err.Error(), "403") {
		t.Errorf("refused push: %v", err)
	}
	if _, err := pushPlanModels(context.Background(), cfg, "one", "sk-key"); err == nil {
		t.Error("an API key was used for a plan")
	}
}

func TestPushAPIKeyModelsXAI(t *testing.T) {
	var path, body string
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		path, body = r.Method+" "+r.URL.Path, string(b)
	}))
	defer srv.Close()
	var seen []config.Config
	orig := discoverModelsFn
	discoverModelsFn = func(_ context.Context, cfg config.Config) ([]catalog.Model, bool, error) {
		seen = append(seen, cfg)
		return []catalog.Model{{ID: "grok-5"}}, true, nil
	}
	defer func() { discoverModelsFn = orig }()
	cfg := config.Config{HiveURL: srv.URL, TLS: config.TLSConfig{CAFile: "/ca"}, OpenAIAPIKeyFile: "/other"}
	for _, base := range []string{"", config.XAIBaseURL, config.XAIBaseURL + "/"} {
		seen, path, body = nil, "", ""
		if n, err := pushAPIKeyModels(context.Background(), cfg, "grok", auth.KindXAIAPI, base, "xai-key"); err != nil || n != 1 {
			t.Fatalf("base %q: %d, %v", base, n, err)
		}
		if path != "PUT /v1/catalog/accounts/grok/models" || body != `{"models":[{"id":"grok-5"}],"complete":true}` {
			t.Errorf("base %q: %s %s", base, path, body)
		}
		if got := seen[0]; got.Provider != config.ProviderXAI || strings.TrimRight(got.OpenAIBaseURL, "/") != config.XAIBaseURL ||
			got.OpenAIAPIKey != "xai-key" || got.OpenAIAPIKeyFile != "" || got.OpenAITLS.CAFile != "/ca" {
			t.Errorf("base %q: discovery with provider %q, base URL %q", base, got.Provider, got.OpenAIBaseURL)
		}
	}
	seen = nil
	if _, err := pushAPIKeyModels(context.Background(), cfg, "grok", auth.KindXAIAPI, "https://gw.example/v1", "xai-key"); err == nil || len(seen) != 0 {
		t.Errorf("the key was used at another host: %v", err)
	}
}
