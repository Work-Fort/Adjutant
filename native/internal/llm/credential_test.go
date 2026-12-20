// SPDX-License-Identifier: Apache-2.0

package llm_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Work-Fort/Adjutant/native/internal/config"
	"github.com/Work-Fort/Adjutant/native/internal/drain"
	"github.com/Work-Fort/Adjutant/native/internal/llm"
)

// replaceFile replaces path atomically, as the ChatGPT keeper does.
func replaceFile(t *testing.T, path, content string) {
	t.Helper()
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		t.Error(err)
		return
	}
	_, _ = tmp.WriteString(content)
	_ = tmp.Close()
	if err := os.Rename(tmp.Name(), path); err != nil {
		t.Error(err)
	}
}

// tokenServer accepts the tokens in valid and answers everything else with 401.
type tokenServer struct {
	*httptest.Server
	mu      sync.Mutex
	valid   map[string]bool
	seen    []string
	onToken func(token string) // called before the check, may change valid
	reply   func(w http.ResponseWriter) bool
}

func newTokenServer(t *testing.T, valid ...string) *tokenServer {
	s := &tokenServer{valid: map[string]bool{}}
	for _, v := range valid {
		s.valid[v] = true
	}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if s.onToken != nil {
			s.onToken(token)
		}
		s.mu.Lock()
		s.seen = append(s.seen, token)
		ok := s.valid[token]
		s.mu.Unlock()
		if !ok {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"error":{"code":"invalid_api_key","message":"no"}}`)
			return
		}
		if s.reply != nil && s.reply(w) {
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, completed(finalAnswer))
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *tokenServer) allow(tokens ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, tok := range tokens {
		s.valid[tok] = true
	}
}

func (s *tokenServer) revoke(token string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.valid, token)
}

func fileClient(t *testing.T, srv *tokenServer, keyFile string) *llm.ResponsesClient {
	t.Helper()
	c, err := llm.NewResponsesClient(llm.ResponsesOptions{
		BaseURL: srv.URL + "/v1", APIKey: "startup-key", KeyFile: keyFile,
		Retry: llm.RetryPolicy{MaxRetries: 0},
	})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

type completer interface {
	Complete(context.Context, llm.ChatRequest) (llm.ChatResponse, error)
}

func ask(c completer) error {
	_, err := c.Complete(context.Background(), llm.ChatRequest{Messages: []llm.Message{{Role: "user", Content: "hi"}}})
	return err
}

// Several agents read one access token file while the keeper renews it: all of
// them use the new token without a restart and never send a partial one.
func TestKeyFileManyReadersDuringRenewals(t *testing.T) {
	dir := t.TempDir()
	keyFile := filepath.Join(dir, "access-token")
	token := func(n int) string { return fmt.Sprintf("access-token-%03d-%s", n, strings.Repeat("x", 512)) }
	srv := newTokenServer(t, token(0))
	replaceFile(t, keyFile, token(0))

	clients := make([]*llm.ResponsesClient, 6) // one per agent VM
	for i := range clients {
		clients[i] = fileClient(t, srv, keyFile)
	}
	const renewals = 20
	var wg sync.WaitGroup
	stop := make(chan struct{})
	var failures atomic.Int32
	done := make([]atomic.Int64, len(clients)) // requests of each client
	for i, c := range clients {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				if err := ask(c); err != nil {
					failures.Add(1)
					t.Errorf("request failed during renewal: %v", err)
					return
				}
				done[i].Add(1)
			}
		}()
	}
	for n := 1; n <= renewals; n++ {
		// The previous token stays valid until it expires, as with OpenAI. A
		// request under way then is sent once more, so it must not meet two
		// renewals: the next one waits until each client has finished the
		// request it had under way, however long that takes.
		srv.allow(token(n))
		replaceFile(t, keyFile, token(n))
		srv.revoke(token(n - 1))
		for i := range done {
			for before := done[i].Load(); done[i].Load() == before && failures.Load() == 0; {
				time.Sleep(100 * time.Microsecond)
			}
		}
	}
	close(stop)
	wg.Wait()

	// After the last renewal every agent uses the last token.
	for i, c := range clients {
		if err := ask(c); err != nil {
			t.Errorf("agent %d after renewals: %v", i, err)
		}
	}
	valid := map[string]bool{}
	for n := 0; n <= renewals; n++ {
		valid[token(n)] = true
	}
	srv.mu.Lock()
	defer srv.mu.Unlock()
	for _, seen := range srv.seen {
		if !valid[seen] {
			t.Fatalf("a request carried a token that was never published (partial read?): %.40q", seen)
		}
	}
	if last := srv.seen[len(srv.seen)-1]; last != token(renewals) {
		t.Errorf("last request used %.30q, want the newest token", last)
	}
}

// A request refused at the end of a token's life is sent once more with the
// token that replaced it meanwhile.
func TestKeyFileRetriesOnceAfterRenewal(t *testing.T) {
	keyFile := filepath.Join(t.TempDir(), "access-token")
	replaceFile(t, keyFile, "old")
	srv := newTokenServer(t, "new")
	srv.onToken = func(token string) {
		if token == "old" {
			replaceFile(t, keyFile, "new") // renewed while the request was under way
		}
	}
	if err := ask(fileClient(t, srv, keyFile)); err != nil {
		t.Fatalf("got %v, want success with the renewed token", err)
	}
	if got := strings.Join(srv.seen, ","); got != "old,new" {
		t.Errorf("tokens sent %q, want old,new", got)
	}
}

// Without a renewal, a refused token is refused: no second request.
func TestKeyFileUnauthorizedWithoutRenewal(t *testing.T) {
	keyFile := filepath.Join(t.TempDir(), "access-token")
	replaceFile(t, keyFile, "revoked")
	srv := newTokenServer(t)
	err := ask(fileClient(t, srv, keyFile))
	if !errors.Is(err, llm.ErrUnauthorized) || len(srv.seen) != 1 {
		t.Fatalf("got %v after %d requests, want ErrUnauthorized after 1", err, len(srv.seen))
	}
}

// A missing or empty token file is a missing sign-in: agents wait (workers
// exit 77) and recover as soon as the keeper publishes a token.
func TestKeyFileMissingThenPublished(t *testing.T) {
	keyFile := filepath.Join(t.TempDir(), "access-token")
	srv := newTokenServer(t, "tok")
	c := fileClient(t, srv, keyFile)
	for _, content := range []*string{nil, new(string)} {
		if content != nil {
			replaceFile(t, keyFile, "  \n")
		}
		err := ask(c)
		if !errors.Is(err, llm.ErrUnauthorized) || !errors.Is(err, drain.ErrNoSignIn) {
			t.Fatalf("got %v, want ErrUnauthorized and drain.ErrNoSignIn", err)
		}
		if strings.Contains(err.Error(), keyFile) {
			t.Errorf("error names the file: %v", err)
		}
	}
	if len(srv.seen) != 0 {
		t.Errorf("requests were sent without a token: %d", len(srv.seen))
	}
	replaceFile(t, keyFile, "tok\n")
	if err := ask(c); err != nil {
		t.Fatalf("after publishing: %v", err)
	}
	if srv.seen[0] != "tok" {
		t.Errorf("sent %q, want the trimmed token", srv.seen[0])
	}
}

// The plan's usage limit reaches every agent as a rate limit (exit 80 for
// workers), not as a refused sign-in.
func TestKeyFilePlanLimitSeenByAllReaders(t *testing.T) {
	keyFile := filepath.Join(t.TempDir(), "access-token")
	replaceFile(t, keyFile, "tok")
	srv := newTokenServer(t, "tok")
	srv.reply = func(w http.ResponseWriter) bool {
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"error":{"code":"subscription_sharing_usage_limit_exceeded","message":"limit"}}`)
		return true
	}
	var wg sync.WaitGroup
	for range 4 {
		c := fileClient(t, srv, keyFile)
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := ask(c); !errors.Is(err, llm.ErrRateLimited) || errors.Is(err, llm.ErrUnauthorized) {
				t.Errorf("got %v, want ErrRateLimited", err)
			}
		}()
	}
	wg.Wait()
}

// The Chat Completions client reads its key file per request too.
func TestChatClientKeyFile(t *testing.T) {
	keyFile := filepath.Join(t.TempDir(), "key")
	replaceFile(t, keyFile, "one")
	var got []string
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		got = append(got, r.Header.Get("Authorization"))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"c","choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`)
	}))
	defer srv.Close()
	c, err := llm.NewClient(srv.URL+"/v1", "startup", config.TLSConfig{})
	if err != nil {
		t.Fatal(err)
	}
	c.SetKeyFile(keyFile)
	if err := ask(c); err != nil {
		t.Fatal(err)
	}
	replaceFile(t, keyFile, "two")
	if err := ask(c); err != nil {
		t.Fatal(err)
	}
	if strings.Join(got, ",") != "Bearer one,Bearer two" {
		t.Errorf("Authorization headers %q", got)
	}
}

// With a ChatGPT plan, a key file swapped for an OpenAI API key is refused
// before anything is sent: the plan's work is never billed as API usage. The
// agent waits as for a missing sign-in and resumes with a plan token.
func TestPlanKeyFileRefusesAPIKey(t *testing.T) {
	keyFile := filepath.Join(t.TempDir(), "access-token")
	replaceFile(t, keyFile, "sk-proj-secret")
	srv := newTokenServer(t, "sk-proj-secret", "plan-token")
	c, err := llm.NewResponsesClient(llm.ResponsesOptions{
		BaseURL: srv.URL + "/v1", KeyFile: keyFile, PlanUsage: true,
		Retry: llm.RetryPolicy{MaxRetries: 0},
	})
	if err != nil {
		t.Fatal(err)
	}
	err = ask(c)
	if !errors.Is(err, llm.ErrUnauthorized) || !errors.Is(err, drain.ErrNoSignIn) || !errors.Is(err, config.ErrNotPlanCredential) {
		t.Fatalf("got %v, want a refused sign-in", err)
	}
	if strings.Contains(err.Error(), "secret") {
		t.Errorf("error repeats the key: %v", err)
	}
	if len(srv.seen) != 0 {
		t.Fatalf("sent %d request(s) with an API key", len(srv.seen))
	}
	if _, err := llm.ReadPlanKeyFile(keyFile); !errors.Is(err, config.ErrNotPlanCredential) {
		t.Errorf("ReadPlanKeyFile: %v", err)
	}
	replaceFile(t, keyFile, "plan-token")
	if err := ask(c); err != nil || strings.Join(srv.seen, ",") != "plan-token" {
		t.Fatalf("after the plan token: %v, sent %q", err, srv.seen)
	}
	// A fixed key is checked as well.
	fixed, err := llm.NewResponsesClient(llm.ResponsesOptions{BaseURL: srv.URL + "/v1", APIKey: "sk-proj-secret", PlanUsage: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := ask(fixed); !errors.Is(err, config.ErrNotPlanCredential) || len(srv.seen) != 1 {
		t.Fatalf("fixed API key: %v after %d request(s)", err, len(srv.seen))
	}
}
