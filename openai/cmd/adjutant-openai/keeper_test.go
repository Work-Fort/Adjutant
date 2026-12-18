// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"encoding/json"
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

	"github.com/Work-Fort/Adjutant/openai/internal/livez"
)

func keeperEnv(t *testing.T, hiveURL string) string {
	t.Helper()
	baseEnv(t, hiveURL)
	dir := t.TempDir()
	t.Setenv("FLOW_WORK_ITEM_ID", "")
	t.Setenv("HIVE_TOKEN", "hive-keeper-key")
	t.Setenv("ADJUTANT_AUTH_KEEPER", "")
	t.Setenv("ADJUTANT_AUTH_KEEPER_ACCOUNT", "chatgpt-main")
	t.Setenv("ADJUTANT_AUTH_KEEPER_CHATGPT_OUT", filepath.Join(dir, "share", "access-token"))
	t.Setenv("ADJUTANT_AUTH_KEEPER_STATE_DIR", filepath.Join(dir, "state"))
	t.Setenv("ADJUTANT_AUTH_KEEPER_INTERVAL", "")
	// A key file of an agent does not matter to the keeper.
	t.Setenv("ADJUTANT_OPENAI_API_KEY_FILE", filepath.Join(dir, "missing"))
	return dir
}

func runLogged(t *testing.T, args ...string) (int, string) {
	t.Helper()
	var logs bytes.Buffer
	log.SetOutput(&logs)
	defer log.SetOutput(os.Stderr)
	code := run(args, strings.NewReader(""), io.Discard)
	return code, logs.String()
}

func TestAuthKeeperConfigurationErrors(t *testing.T) {
	keeperEnv(t, "")
	if code, logs := runLogged(t, "--auth-keeper"); code != 2 || !strings.Contains(logs, "HIVE_URL is required") {
		t.Errorf("without Hive: code %d, log %s", code, logs)
	}
	keeperEnv(t, "http://127.0.0.1:1")
	t.Setenv("ADJUTANT_AUTH_KEEPER_ACCOUNT", "")
	if code, logs := runLogged(t, "--auth-keeper"); code != 1 || !strings.Contains(logs, "ADJUTANT_AUTH_KEEPER_ACCOUNT") {
		t.Errorf("without account: code %d, log %s", code, logs)
	}
	keeperEnv(t, "http://127.0.0.1:1")
	t.Setenv("ADJUTANT_AUTH_KEEPER", "true")
	t.Setenv("ADJUTANT_AUTH_KEEPER_INTERVAL", "often")
	if code, logs := runLogged(t); code != 2 || !strings.Contains(logs, "ADJUTANT_AUTH_KEEPER_INTERVAL") {
		t.Errorf("bad interval: code %d, log %s", code, logs)
	}
	dir := keeperEnv(t, "http://127.0.0.1:1")
	t.Setenv("ADJUTANT_AUTH_KEEPER_CHATGPT_OUT", filepath.Join(dir, "state", "token"))
	if code, logs := runLogged(t, "--auth-keeper"); code != 1 || !strings.Contains(logs, "outside the private state directory") {
		t.Errorf("output in state dir: code %d, log %s", code, logs)
	}
}

// The keeper opens a sign-in request in Hive with its own key and runs until
// SIGTERM, without Sharkfin, /livez or a model.
func TestAuthKeeperOpensARequestInHive(t *testing.T) {
	var (
		mu    sync.Mutex
		calls []string
		body  map[string]any
	)
	put := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		calls = append(calls, r.Method+" "+r.URL.Path+" "+r.Header.Get("Authorization"))
		switch r.Method + " " + r.URL.Path {
		case "GET /v1/catalog/accounts/chatgpt-main/sign-in/sealed":
			w.WriteHeader(http.StatusNoContent)
		case "PUT /v1/catalog/accounts/chatgpt-main/sign-in/request":
			_ = json.NewDecoder(r.Body).Decode(&body)
			w.WriteHeader(http.StatusNoContent)
			select {
			case put <- struct{}{}:
			default:
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	dir := keeperEnv(t, srv.URL)
	t.Setenv("ADJUTANT_AUTH_KEEPER", "true")
	t.Setenv(livez.AddrEnv, "127.0.0.1:0")
	t.Setenv("ADJUTANT_SHARKFIN_BIN", filepath.Join(dir, "no-sharkfin"))

	exit := make(chan int, 1)
	var logs bytes.Buffer
	log.SetOutput(&syncWriter{w: &logs})
	defer log.SetOutput(os.Stderr)
	go func() { exit <- run(nil, strings.NewReader(""), io.Discard) }()
	select {
	case <-put:
	case code := <-exit:
		t.Fatalf("exited %d before opening a request:\n%s", code, logs.String())
	case <-time.After(10 * time.Second):
		t.Fatal("no request in Hive")
	}
	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case code := <-exit:
		if code != 0 {
			t.Errorf("exit code %d", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("still up after SIGTERM")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(calls) < 2 || !strings.HasPrefix(calls[0], "GET ") || calls[0] != "GET /v1/catalog/accounts/chatgpt-main/sign-in/sealed Bearer hive-keeper-key" {
		t.Errorf("calls %q", calls)
	}
	if body["account_id"] != "chatgpt-main" || !strings.HasPrefix(body["host_id"].(string), "urn:uuid:") || !strings.HasPrefix(body["public_key"].(string), "age1") {
		t.Errorf("request %v", body)
	}
	if _, err := os.Stat(filepath.Join(dir, "state", "host_id")); err != nil {
		t.Errorf("host ID not saved: %v", err)
	}
	if strings.Contains(logs.String(), "watch") || strings.Contains(logs.String(), "health endpoint") {
		t.Errorf("the keeper started agent parts:\n%s", logs.String())
	}
}

type syncWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (s *syncWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.w.Write(p)
}
