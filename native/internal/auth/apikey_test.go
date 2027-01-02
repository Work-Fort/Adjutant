// SPDX-License-Identifier: Apache-2.0

package auth

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Work-Fort/Adjutant/native/internal/config"
	"github.com/Work-Fort/Adjutant/native/internal/hive"
)

const (
	keyOne = "sk-test-key-one-0001"
	keyTwo = "sk-test-key-two-0002"
)

// keyPayload is what the app encrypts for req: an API key.
func keyPayload(req hive.SignInRequest, key string) map[string]any {
	return map[string]any{
		"version": 1, "kind": "api-key", "request_id": req.RequestID,
		"account_id": req.AccountID, "host_id": req.HostID, "api_key": key,
	}
}

// checkLog records the checks of keys.
type checkLog struct {
	mu    sync.Mutex
	calls []string // kind|base|key
	err   map[string]error
	block chan struct{} // when set, a check waits for it
}

func (c *checkLog) check(ctx context.Context, kind, base, key string) error {
	c.mu.Lock()
	c.calls = append(c.calls, kind+"|"+base+"|"+key)
	err, block := c.err[key], c.block
	c.mu.Unlock()
	if block != nil {
		select {
		case <-block:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return err
}

func (c *checkLog) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.calls)
}

// apiKeeper is a single keeper of an API account of kind.
func (h *harness) apiKeeper(kind, base string, c *checkLog) *Keeper {
	h.t.Helper()
	k, err := NewKeeper(KeeperConfig{
		Account: account, OutputPath: h.out, StateDir: h.state, Hive: h.hive,
		TokenURL: h.token.URL, HTTPClient: h.token.Client(), CheckKey: c.check,
		kind: kind, baseURL: base,
		Now: func() time.Time { h.mu.Lock(); defer h.mu.Unlock(); return h.now },
		Logf: func(format string, args ...any) {
			h.mu.Lock()
			defer h.mu.Unlock()
			fmt.Fprintf(h.logs, format+"\n", args...)
		},
	})
	if err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(k.Close)
	return k
}

func (h *harness) deliverKey(p map[string]any) {
	h.t.Helper()
	req := h.hive.open()
	h.hive.deliver(h.t, req.RequestID, seal(h.t, req.PublicKey, p))
}

func (h *harness) noSecretsLogged(secrets ...string) {
	h.t.Helper()
	h.mu.Lock()
	logs := h.logs.String()
	h.mu.Unlock()
	h.hive.mu.Lock()
	states, _ := json.Marshal(h.hive.states)
	h.hive.mu.Unlock()
	for _, s := range secrets {
		if strings.Contains(logs, s) || bytes.Contains(states, []byte(s)) {
			h.t.Errorf("%q is in the log or a report:\n%s\n%s", s, logs, states)
		}
	}
}

func TestAPIKeyIsStoredPublishedAndReported(t *testing.T) {
	for _, kind := range []string{KindAnthropicAPI, KindGoogleAPI, KindOpenAICompat, KindXAIAPI} {
		t.Run(kind, func(t *testing.T) {
			h := newHarness(t)
			c := &checkLog{}
			k := h.apiKeeper(kind, "https://gw.example/v1", c)
			ctx := context.Background()
			k.Step(ctx)
			if req := h.hive.open(); req.ClientID != "" || req.Subject != "" {
				t.Fatalf("a request for an API key has client_id/subject: %+v", req)
			}
			h.deliverKey(keyPayload(h.hive.open(), keyOne))
			k.Step(ctx)
			if got := h.published(); got != keyOne {
				t.Fatalf("published %q", got)
			}
			if info, _ := os.Stat(h.out); info.Mode().Perm() != 0o600 {
				t.Errorf("mode %o", info.Mode().Perm())
			}
			st := h.hive.lastState()
			if st.State != hive.SignInConnected || !st.Connected {
				t.Errorf("state %+v", st)
			}
			if len(c.calls) != 1 || c.calls[0] != kind+"|https://gw.example/v1|"+keyOne {
				t.Errorf("checks %v", c.calls)
			}
			// There is no renewal and no expiry, however long it takes.
			h.advance(30 * 24 * time.Hour)
			k.Step(ctx)
			if h.published() != keyOne || len(h.token.forms) != 0 {
				t.Errorf("published %q, %d token calls", h.published(), len(h.token.forms))
			}
			h.noSecretsLogged(keyOne)
		})
	}
}

func TestAPIKeyDeliveryRefusals(t *testing.T) {
	good := func(req hive.SignInRequest) map[string]any { return keyPayload(req, keyOne) }
	with := func(f func(p map[string]any)) func(hive.SignInRequest) map[string]any {
		return func(req hive.SignInRequest) map[string]any { p := good(req); f(p); return p }
	}
	cases := []struct {
		name string
		p    func(hive.SignInRequest) map[string]any
		want string
	}{
		{"wrong version", with(func(p map[string]any) { p["version"] = 2 }), "version 2"},
		{"no version", with(func(p map[string]any) { delete(p, "version") }), "no version"},
		{"wrong kind", with(func(p map[string]any) { p["kind"] = "oauth" }), "kind"},
		{"no kind", with(func(p map[string]any) { delete(p, "kind") }), "kind"},
		{"wrong request", with(func(p map[string]any) { p["request_id"] = "other" }), "another request"},
		{"wrong account", with(func(p map[string]any) { p["account_id"] = "other" }), "another account"},
		{"wrong host", with(func(p map[string]any) { p["host_id"] = "urn:uuid:other" }), "another host"},
		{"empty key", with(func(p map[string]any) { p["api_key"] = "  " }), "no api_key"},
		{"missing key", with(func(p map[string]any) { delete(p, "api_key") }), "no api_key"},
		{"space inside", with(func(p map[string]any) { p["api_key"] = "sk-aa bb" }), "spaces"},
		{"line break inside", with(func(p map[string]any) { p["api_key"] = "sk-aa\nbb" }), "spaces"},
		{"control inside", with(func(p map[string]any) { p["api_key"] = "sk-aa\x01bb" }), "control"},
		{"ChatGPT delivery", func(req hive.SignInRequest) map[string]any { return payload(req, "u", "acc-1") }, "ChatGPT"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			c := &checkLog{}
			k := h.apiKeeper(KindAnthropicAPI, "", c)
			ctx := context.Background()
			k.Step(ctx)
			first := h.hive.open()
			h.deliverKey(tc.p(first))
			k.Step(ctx)
			st := h.hive.lastState()
			if st.State != hive.SignInFailed || !strings.Contains(st.Reason, tc.want) || st.Connected {
				t.Fatalf("state %+v, want a reason with %q", st, tc.want)
			}
			if h.published() != "" || exists(filepath.Join(h.state, signInFile)) || c.count() != 0 {
				t.Errorf("something was stored or checked: %q", h.published())
			}
			k.Step(ctx)
			if h.hive.open().RequestID == first.RequestID {
				t.Error("the refused request stays open")
			}
			h.noSecretsLogged(keyOne, "sk-aa")
		})
	}
}

func TestAPIDeliveryToChatGPTAccountIsRefused(t *testing.T) {
	h := newHarness(t)
	k := h.keeper()
	ctx := context.Background()
	k.Step(ctx)
	h.deliverKey(keyPayload(h.hive.open(), keyOne))
	k.Step(ctx)
	if st := h.hive.lastState(); st.State != hive.SignInFailed || !strings.Contains(st.Reason, "API key") {
		t.Fatalf("state %+v", st)
	}
	if h.published() != "" {
		t.Error("published")
	}
	h.noSecretsLogged(keyOne)
}

func TestReplacingAKey(t *testing.T) {
	h := newHarness(t)
	c := &checkLog{}
	k := h.apiKeeper(KindGoogleAPI, "", c)
	ctx := context.Background()
	k.Step(ctx)
	h.deliverKey(keyPayload(h.hive.open(), keyOne))
	k.Step(ctx)
	if h.published() != keyOne {
		t.Fatal("first key")
	}

	// The check is under way: the old key stays in use.
	c.mu.Lock()
	c.block = make(chan struct{})
	c.mu.Unlock()
	k.Step(ctx) // opens the next request
	h.deliverKey(keyPayload(h.hive.open(), keyTwo))
	done := make(chan struct{})
	go func() { defer close(done); k.Step(ctx) }()
	for deadline := time.Now().Add(5 * time.Second); c.count() < 2 && time.Now().Before(deadline); time.Sleep(time.Millisecond) {
	}
	if h.published() != keyOne {
		t.Errorf("during the check %q is published", h.published())
	}
	close(c.block)
	<-done
	if h.published() != keyTwo {
		t.Errorf("after the check %q is published", h.published())
	}
	h.noSecretsLogged(keyOne, keyTwo)
}

func TestRefusedNewKeyKeepsTheOldOne(t *testing.T) {
	h := newHarness(t)
	c := &checkLog{err: map[string]error{keyTwo: &keyRefusedError{401}}}
	k := h.apiKeeper(KindAnthropicAPI, "", c)
	ctx := context.Background()
	k.Step(ctx)
	h.deliverKey(keyPayload(h.hive.open(), keyOne))
	k.Step(ctx)
	k.Step(ctx)
	h.deliverKey(keyPayload(h.hive.open(), keyTwo))
	k.Step(ctx)
	st := h.hive.lastState()
	if st.State != hive.SignInFailed || !st.Connected || !strings.Contains(st.Reason, "401") || strings.Contains(st.Reason, keyTwo) {
		t.Fatalf("state %+v", st)
	}
	if h.published() != keyOne {
		t.Errorf("published %q", h.published())
	}
	var saved signIn
	if _, err := loadJSON(filepath.Join(h.state, signInFile), &saved); err != nil || saved.APIKey != keyOne {
		t.Errorf("saved key %q, %v", saved.APIKey, err)
	}
	h.noSecretsLogged(keyOne, keyTwo)
}

func TestUncheckableKeysAreStored(t *testing.T) {
	for name, err := range map[string]error{
		"server error":  errors.New("model list request: HTTP 500"),
		"timeout":       context.DeadlineExceeded,
		"no model list": errors.New("model list request: HTTP 404"),
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			c := &checkLog{err: map[string]error{keyOne: fmt.Errorf("%w (key %s)", err, keyOne)}}
			k := h.apiKeeper(KindOpenAICompat, "https://gw.example", c)
			ctx := context.Background()
			k.Step(ctx)
			h.deliverKey(keyPayload(h.hive.open(), keyOne))
			k.Step(ctx)
			if h.published() != keyOne || h.hive.lastState().State != hive.SignInConnected {
				t.Errorf("published %q, state %+v", h.published(), h.hive.lastState())
			}
			h.noSecretsLogged(keyOne)
		})
	}
}

func TestCompatibleWithoutBaseURLIsStoredUnchecked(t *testing.T) {
	h := newHarness(t)
	c := &checkLog{}
	k := h.apiKeeper(KindOpenAICompat, "", c)
	ctx := context.Background()
	k.Step(ctx)
	h.deliverKey(keyPayload(h.hive.open(), keyOne))
	k.Step(ctx)
	if h.published() != keyOne || c.count() != 0 {
		t.Errorf("published %q, %d checks", h.published(), c.count())
	}
	if !strings.Contains(h.logs.String(), "no base_url") {
		t.Errorf("no note in the log: %s", h.logs.String())
	}
}

func TestCrashBetweenSavingAndReportingAKey(t *testing.T) {
	h := newHarness(t)
	c := &checkLog{}
	k := h.apiKeeper(KindAnthropicAPI, "", c)
	ctx := context.Background()
	k.Step(ctx)
	h.deliverKey(keyPayload(h.hive.open(), keyOne))
	h.hive.mu.Lock()
	h.hive.failState = 100
	h.hive.mu.Unlock()
	k.Step(ctx)
	if h.published() != keyOne {
		t.Fatalf("published %q", h.published())
	}
	k.Close()
	h.hive.mu.Lock()
	h.hive.failState = 0
	h.hive.mu.Unlock()
	k2 := h.apiKeeper(KindAnthropicAPI, "", c)
	k2.Step(ctx)
	if st := h.hive.lastState(); st.State != hive.SignInConnected || h.published() != keyOne {
		t.Errorf("state %+v, published %q", st, h.published())
	}
	if c.count() != 1 {
		t.Errorf("the saved key was checked again: %d", c.count())
	}
}

func TestCredentialOfAnotherKindIsNeverPublished(t *testing.T) {
	h := newHarness(t)
	c := &checkLog{}
	k := h.apiKeeper(KindAnthropicAPI, "", c)
	ctx := context.Background()
	k.Step(ctx)
	h.deliverKey(keyPayload(h.hive.open(), keyOne))
	k.Step(ctx)
	k.Close()
	// The account is now of another kind: the key is not published for it.
	k2 := h.apiKeeper(KindGoogleAPI, "", c)
	k2.Step(ctx)
	if h.published() != "" {
		t.Errorf("published %q under the new kind", h.published())
	}
	// And a ChatGPT keeper does not take it either.
	k2.Close()
	k3 := h.keeper()
	k3.Step(ctx)
	if h.published() != "" {
		t.Errorf("published %q for a ChatGPT account", h.published())
	}
}

func TestOneAccountModeIsChatGPTOnly(t *testing.T) {
	h := newHarness(t)
	k := h.keeper()
	if k.api() || k.accountKind() != KindChatGPT {
		t.Fatal("the single-account keeper is not ChatGPT")
	}
}

// --- the check against a server ---

func TestHTTPKeyCheck(t *testing.T) {
	var gotAuth, gotAnthropic atomic.Value
	status := 200
	hang := false
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		st, hg := status, hang
		mu.Unlock()
		gotAuth.Store(r.Header.Get("Authorization"))
		gotAnthropic.Store(r.Header.Get("x-api-key") + "|" + r.URL.Path)
		if hg {
			<-r.Context().Done()
			return
		}
		w.WriteHeader(st)
		_, _ = fmt.Fprintf(w, `{"error":"echo %s"}`, r.Header.Get("Authorization"))
	}))
	defer srv.Close()
	check := httpKeyCheck(srv.Client())
	ctx := context.Background()
	set := func(s int) { mu.Lock(); status = s; mu.Unlock() }

	if err := check(ctx, KindOpenAICompat, srv.URL+"/v1", keyOne); err != nil || gotAuth.Load() != "Bearer "+keyOne {
		t.Errorf("accepted: %v %v", err, gotAuth.Load())
	}
	if err := check(ctx, KindAnthropicAPI, srv.URL, keyOne); err != nil || gotAnthropic.Load() != keyOne+"|/v1/models" {
		t.Errorf("anthropic: %v %v", err, gotAnthropic.Load())
	}
	for _, s := range []int{401, 403} {
		set(s)
		var re *keyRefusedError
		if err := check(ctx, KindOpenAICompat, srv.URL, keyOne); !errors.As(err, &re) || re.status != s || strings.Contains(err.Error(), keyOne) {
			t.Errorf("%d: %v", s, err)
		}
	}
	for _, s := range []int{404, 500} {
		set(s)
		err := check(ctx, KindOpenAICompat, srv.URL, keyOne)
		var re *keyRefusedError
		if err == nil || errors.As(err, &re) || strings.Contains(err.Error(), keyOne) {
			t.Errorf("%d: %v", s, err)
		}
	}
	mu.Lock()
	hang = true
	mu.Unlock()
	tctx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	if err := check(tctx, KindOpenAICompat, srv.URL, keyOne); err == nil || strings.Contains(err.Error(), keyOne) {
		t.Errorf("timeout: %v", err)
	}
}

// Google answers a wrong key with 400 INVALID_ARGUMENT (seen live on
// 2026-12-20), not with 401.
func TestHTTPKeyCheckGoogleWrongKey(t *testing.T) {
	const wrongKey = `{"error":{"code":400,"message":"Please pass a valid API key","status":"INVALID_ARGUMENT"}}`
	const location = `{"error":{"code":400,"message":"User location is not supported","status":"FAILED_PRECONDITION"}}`
	for _, tc := range []struct {
		name, kind, body string
		refused          bool
	}{
		{"wrong key", KindGoogleAPI, wrongKey, true},
		{"wrong key, in a list", KindGoogleAPI, "[" + wrongKey + "]", true},
		{"unsupported location", KindGoogleAPI, location, false},
		{"not JSON", KindGoogleAPI, "bad request", false},
		{"another provider", KindOpenAICompat, wrongKey, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			err := httpKeyCheck(srv.Client())(context.Background(), tc.kind, srv.URL, keyOne)
			var re *keyRefusedError
			if err == nil || errors.As(err, &re) != tc.refused {
				t.Errorf("err = %v, want refused: %v", err, tc.refused)
			}
		})
	}
}

// roundTrip is an http.RoundTripper made of a function.
type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestHTTPKeyCheckXAI(t *testing.T) {
	const wrongKey = `{"code":"invalid-argument","error":"Incorrect API key provided. You can obtain an API key from https://console.x.ai."}`
	for _, tc := range []struct {
		name, base, body string
		status           int
		asked, ok        bool
		refused          bool
	}{
		{name: "accepted", status: 200, body: `{"data":[]}`, asked: true, ok: true},
		{name: "own address", base: config.XAIBaseURL + "/", status: 200, asked: true, ok: true},
		{name: "wrong key", status: 400, body: wrongKey, asked: true, refused: true},
		{name: "blocked key", status: 403, asked: true, refused: true},
		{name: "another 400", status: 400, body: `{"code":"invalid-argument","error":"bad request"}`, asked: true},
		{name: "another 400, not JSON", status: 400, body: "bad request", asked: true},
		{name: "server error", status: 500, body: wrongKey, asked: true},
		{name: "another host", base: "https://gw.example/v1", status: 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var asked []string
			client := &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
				asked = append(asked, r.URL.String()+"|"+r.Header.Get("Authorization"))
				return &http.Response{StatusCode: tc.status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(tc.body)), Request: r}, nil
			})}
			err := httpKeyCheck(client)(context.Background(), KindXAIAPI, tc.base, keyOne)
			var re *keyRefusedError
			if (err == nil) != tc.ok || errors.As(err, &re) != tc.refused {
				t.Errorf("err = %v, want ok: %v, refused: %v", err, tc.ok, tc.refused)
			}
			if err != nil && strings.Contains(err.Error(), keyOne) {
				t.Error("the key is in the error")
			}
			if tc.asked != (len(asked) == 1) || (tc.asked && asked[0] != "https://api.x.ai/v1/models|Bearer "+keyOne) {
				t.Errorf("requests %q", asked)
			}
		})
	}
}

func TestHTTPKeyCheckDoesNotFollowRedirectsToAnotherHost(t *testing.T) {
	var hits atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
	}))
	defer other.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/models", http.StatusTemporaryRedirect)
	}))
	defer srv.Close()
	for _, kind := range []string{KindAnthropicAPI, KindOpenAICompat} {
		err := httpKeyCheck(http.DefaultClient)(context.Background(), kind, srv.URL, keyOne)
		var re *keyRefusedError
		if err == nil || errors.As(err, &re) {
			t.Errorf("%s: %v", kind, err)
		}
	}
	if hits.Load() != 0 {
		t.Errorf("the other host got %d requests", hits.Load())
	}
}

// --- Multi ---

func apiAccount(account, kind, ref, base string) hive.SignInAccount {
	return hive.SignInAccount{Account: account, Kind: kind, CredentialRef: ref, BaseURL: base, State: "sign_in_required"}
}

type apiPush struct {
	account, kind, base, key string
}

// startAPI runs a Multi with a recorded key check and model push.
func (h *multiHarness) startAPI(c *checkLog, pushed *[]apiPush, pushMu *sync.Mutex) *Multi {
	h.t.Helper()
	cfg := h.config()
	cfg.CheckKey = c.check
	cfg.PushAPIModels = func(_ context.Context, account, kind, base, key string) (int, error) {
		pushMu.Lock()
		defer pushMu.Unlock()
		*pushed = append(*pushed, apiPush{account, kind, base, key})
		return 2, fmt.Errorf("provider said no to %s", key)
	}
	m, err := NewMulti(cfg)
	if err != nil {
		h.t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = m.Run(ctx) }()
	h.stop = func() { cancel(); <-done; h.stop = func() {} }
	return m
}

func (h *multiHarness) apiKey(ref string) string {
	data, _ := os.ReadFile(filepath.Join(h.share, ref, "api-key"))
	return string(data)
}

func (h *multiHarness) untilKey(ref, want string) {
	h.t.Helper()
	h.until(fmt.Sprintf("api key %q in %s", want, ref), func() bool { return h.apiKey(ref) == want })
}

func (h *multiHarness) deliverAPIKey(account, key string) { h.deliverAPIKeyAfter(account, key, "") }

// deliverAPIKeyAfter answers the open request, which is not the one named old.
func (h *multiHarness) deliverAPIKeyAfter(account, key, old string) {
	h.t.Helper()
	ha := h.hive(account)
	h.until("a request for "+account, func() bool { r := ha.current(); return r != nil && r.RequestID != old })
	req := *ha.current()
	ha.deliver(h.t, req.RequestID, seal(h.t, req.PublicKey, keyPayload(req, key)))
}

func TestMultiServesBothKindsAtOnce(t *testing.T) {
	h := newMultiHarness(t)
	h.mode = 0o640
	c := &checkLog{}
	var pushed []apiPush
	var pm sync.Mutex
	h.answer(nil, chatGPT("plan", "plan"), apiAccount("claude", KindAnthropicAPI, "claude-key", ""))
	h.startAPI(c, &pushed, &pm)
	h.signIn("plan", "plan", "c1")
	h.deliverAPIKey("claude", keyOne)
	h.untilKey("claude-key", keyOne)

	if info, err := os.Stat(filepath.Join(h.share, "claude-key", "api-key")); err != nil || info.Mode().Perm() != 0o640 {
		t.Errorf("api-key: %v %v", info, err)
	}
	if exists(filepath.Join(h.share, "claude-key", "access-token")) || exists(filepath.Join(h.share, "plan", "api-key")) {
		t.Error("a folder holds both files")
	}
	// The ChatGPT sign-in is renewed; the key is not touched.
	h.advance(56 * time.Minute)
	h.untilToken("plan", "acc-c1-1")
	h.untilKey("claude-key", keyOne)
	if h.plan.renewals("") != 0 {
		t.Error("a renewal for the API account")
	}
	// The models are read after the new key.
	h.until("a model push", func() bool { pm.Lock(); defer pm.Unlock(); return len(pushed) > 0 })
	pm.Lock()
	if pushed[0] != (apiPush{"claude", KindAnthropicAPI, "", keyOne}) {
		t.Errorf("push %+v", pushed[0])
	}
	pm.Unlock()
	h.stop()
	for _, text := range []string{h.log(), fmt.Sprint(h.hive("claude").states)} {
		if strings.Contains(text, keyOne) {
			t.Errorf("the key is in the log or a report:\n%s", text)
		}
	}
}

func TestMultiReplacingAKeyAndRefusal(t *testing.T) {
	h := newMultiHarness(t)
	c := &checkLog{err: map[string]error{"sk-bad": &keyRefusedError{403}}}
	var pushed []apiPush
	var pm sync.Mutex
	h.answer(nil, apiAccount("g", KindGoogleAPI, "g", ""))
	h.startAPI(c, &pushed, &pm)
	h.until("a request", func() bool { return h.hive("g").current() != nil })
	first := h.hive("g").current().RequestID
	h.deliverAPIKey("g", keyOne)
	h.untilKey("g", keyOne)
	h.deliverAPIKeyAfter("g", "sk-bad", first)
	h.until("a refusal", func() bool {
		st := h.hive("g").lastState()
		return st.State == hive.SignInFailed && strings.Contains(st.Reason, "403")
	})
	if h.apiKey("g") != keyOne {
		t.Errorf("the key is %q", h.apiKey("g"))
	}
	second := h.hive("g").lastState().RequestID
	h.deliverAPIKeyAfter("g", keyTwo, second)
	h.untilKey("g", keyTwo)
}

func TestMultiBaseURLChangeAppliesWithoutRestart(t *testing.T) {
	h := newMultiHarness(t)
	c := &checkLog{}
	var pushed []apiPush
	var pm sync.Mutex
	h.answer(nil, apiAccount("gw", KindOpenAICompat, "gw", "https://one.example/v1/"))
	h.startAPI(c, &pushed, &pm)
	h.deliverAPIKey("gw", keyOne)
	h.untilKey("gw", keyOne)
	h.until("a push to the first endpoint", func() bool { pm.Lock(); defer pm.Unlock(); return len(pushed) > 0 })
	h.answer(nil, apiAccount("gw", KindOpenAICompat, "gw", "https://two.example/v1"))
	h.until("a push to the second endpoint", func() bool {
		pm.Lock()
		defer pm.Unlock()
		return pushed[len(pushed)-1].base == "https://two.example/v1"
	})
	pm.Lock()
	if pushed[0].base != "https://one.example/v1" {
		t.Errorf("the base URL has no trailing slash: %q", pushed[0].base)
	}
	pm.Unlock()
	c.mu.Lock()
	if len(c.calls) != 1 || !strings.Contains(c.calls[0], "https://one.example/v1|") {
		t.Errorf("checks %v", c.calls)
	}
	c.mu.Unlock()
}

func TestMultiCompatibleWithoutBaseURLReadsNoModels(t *testing.T) {
	h := newMultiHarness(t)
	c := &checkLog{}
	var pushed []apiPush
	var pm sync.Mutex
	h.answer(nil, apiAccount("gw", KindOpenAICompat, "gw", ""))
	h.startAPI(c, &pushed, &pm)
	h.deliverAPIKey("gw", keyOne)
	h.untilKey("gw", keyOne)
	h.until("the note", func() bool { return strings.Contains(h.log(), "no model list is read") })
	pm.Lock()
	defer pm.Unlock()
	if len(pushed) != 0 || c.count() != 0 {
		t.Errorf("pushed %v, checks %d", pushed, c.count())
	}
}

func TestMultiKindChangeNeverPublishesTheOldCredential(t *testing.T) {
	h := newMultiHarness(t)
	c := &checkLog{}
	var pushed []apiPush
	var pm sync.Mutex
	h.answer(nil, chatGPT("acct", "shared"))
	h.startAPI(c, &pushed, &pm)
	h.signIn("acct", "shared", "c1")
	oldRequest := h.hive("acct").current().RequestID
	h.answer(nil, apiAccount("acct", KindAnthropicAPI, "shared", ""))
	h.until("the token is gone", func() bool { return !exists(filepath.Join(h.share, "shared", "access-token")) })
	h.rounds()
	if h.apiKey("shared") != "" || exists(filepath.Join(h.share, "shared", "access-token")) {
		t.Error("the old credential is published under the new kind")
	}
	h.deliverAPIKeyAfter("acct", keyOne, oldRequest)
	h.untilKey("shared", keyOne)
	if exists(filepath.Join(h.share, "shared", "access-token")) {
		t.Error("a folder holds both files")
	}
	// Between two API kinds the key is not carried over either.
	h.answer(nil, apiAccount("acct", KindGoogleAPI, "shared", ""))
	h.until("the key is gone", func() bool { return h.apiKey("shared") == "" })
	h.rounds()
	if h.apiKey("shared") != "" {
		t.Error("the key of another provider is published")
	}
}

func TestMultiAPIAccountGoneAndBack(t *testing.T) {
	h := newMultiHarness(t)
	c := &checkLog{}
	var pushed []apiPush
	var pm sync.Mutex
	h.answer(nil, apiAccount("k", KindAnthropicAPI, "k", ""))
	h.startAPI(c, &pushed, &pm)
	h.deliverAPIKey("k", keyOne)
	h.untilKey("k", keyOne)
	h.answer(nil)
	h.until("the file is gone at once", func() bool { return !exists(filepath.Join(h.share, "k", "api-key")) })
	if !exists(h.signInFile("k")) {
		t.Error("the private copy went at once")
	}
	// Back within the hour: the key is served again.
	h.answer(nil, apiAccount("k", KindAnthropicAPI, "k", ""))
	h.untilKey("k", keyOne)
	h.answer(nil)
	h.until("gone again", func() bool { return !exists(filepath.Join(h.share, "k", "api-key")) })
	h.advance(2 * time.Hour)
	h.until("the private copy is deleted", func() bool { return !exists(h.signInFile("k")) })
}

func TestMultiChangedCredentialRefMovesTheKey(t *testing.T) {
	h := newMultiHarness(t)
	c := &checkLog{}
	var pushed []apiPush
	var pm sync.Mutex
	h.answer(nil, apiAccount("k", KindAnthropicAPI, "old-ref", ""))
	h.startAPI(c, &pushed, &pm)
	h.deliverAPIKey("k", keyOne)
	h.untilKey("old-ref", keyOne)
	h.answer(nil, apiAccount("k", KindAnthropicAPI, "new-ref", ""))
	h.untilKey("new-ref", keyOne)
	h.until("the old folder is empty", func() bool { return !exists(filepath.Join(h.share, "old-ref", "api-key")) })
}

func TestMultiFoldersOfOtherPrograms(t *testing.T) {
	h := newMultiHarness(t)
	for _, name := range []string{"credentials.json", "access.json"} {
		dir := filepath.Join(h.share, "claude-sub")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte("theirs"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// A folder with both of the keeper's file names is not "empty" for another
	// kind either, but a single leftover of the keeper's own is taken over.
	if err := os.MkdirAll(filepath.Join(h.share, "left"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(h.share, "left", "access-token"), []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	c := &checkLog{}
	var pushed []apiPush
	var pm sync.Mutex
	h.answer(nil, apiAccount("a", KindAnthropicAPI, "claude-sub", ""), apiAccount("b", KindGoogleAPI, "left", ""))
	h.startAPI(c, &pushed, &pm)
	h.deliverAPIKey("b", keyOne)
	h.untilKey("left", keyOne)
	if exists(filepath.Join(h.share, "left", "access-token")) {
		t.Error("the leftover token stays beside the key")
	}
	if exists(filepath.Join(h.share, "claude-sub", "api-key")) {
		t.Error("a key was written into another program's folder")
	}
	if data, _ := os.ReadFile(filepath.Join(h.share, "claude-sub", "credentials.json")); string(data) != "theirs" {
		t.Error("the other program's file changed")
	}
}

func TestAssignFoldersServesAllAPIKinds(t *testing.T) {
	next, skipped := assignFolders(map[string]string{}, []hive.SignInAccount{
		apiAccount("a", KindAnthropicAPI, "a", ""), apiAccount("b", KindGoogleAPI, "b", ""),
		apiAccount("c", KindOpenAICompat, "c", ""), chatGPT("d", "d"),
		{Account: "e", Kind: "github-copilot", CredentialRef: "e"},
		apiAccount("f", KindXAIAPI, "f", ""),
	})
	if len(next) != 5 || next["f"] != "f" || next["e"] != "" || !strings.Contains(skipped["e"], "does not serve kind") {
		t.Errorf("next %v skipped %v", next, skipped)
	}
}

// An xai-api account beside a ChatGPT one and one of another API kind: its key
// is saved, published and deleted in its own folder only, never as an access
// token, and never logged.
func TestMultiServesXAIKey(t *testing.T) {
	h := newMultiHarness(t)
	c := &checkLog{}
	var pushed []apiPush
	var pm sync.Mutex
	plan, claude := chatGPT("plan", "plan"), apiAccount("claude", KindAnthropicAPI, "claude", "")
	h.answer(nil, plan, claude, apiAccount("grok", KindXAIAPI, "grok", ""))
	h.startAPI(c, &pushed, &pm)
	h.signIn("plan", "plan", "c1")
	h.deliverAPIKey("claude", keyOne)
	h.untilKey("claude", keyOne)
	h.deliverAPIKey("grok", keyTwo)
	h.untilKey("grok", keyTwo)
	h.until("a model push", func() bool {
		pm.Lock()
		defer pm.Unlock()
		return slices.Contains(pushed, apiPush{"grok", KindXAIAPI, "", keyTwo})
	})
	c.mu.Lock()
	if !slices.Contains(c.calls, KindXAIAPI+"||"+keyTwo) {
		t.Errorf("checks %v", c.calls)
	}
	c.mu.Unlock()
	if data, err := os.ReadFile(h.signInFile("grok")); err != nil || !strings.Contains(string(data), keyTwo) {
		t.Errorf("the private copy does not hold the key (%v)", err)
	}
	// keyFiles are the files of the share that hold the xAI key.
	keyFiles := func() (found []string) {
		err := filepath.WalkDir(h.share, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			data, err := os.ReadFile(path)
			if strings.Contains(string(data), keyTwo) {
				rel, _ := filepath.Rel(h.share, path)
				found = append(found, rel)
			}
			return err
		})
		if err != nil {
			t.Error(err)
		}
		return found
	}
	if got := keyFiles(); !slices.Equal(got, []string{filepath.Join("grok", "api-key")}) {
		t.Errorf("the key is in %v", got)
	}

	// The account is deleted: its key goes, the others stay.
	h.answer(nil, plan, claude)
	h.until("the key is gone", func() bool { return !exists(filepath.Join(h.share, "grok", "api-key")) })
	h.rounds()
	if got := keyFiles(); len(got) != 0 {
		t.Errorf("the deleted key is in %v", got)
	}
	if h.apiKey("claude") != keyOne || !exists(filepath.Join(h.share, "plan", "access-token")) {
		t.Error("another account lost its credential")
	}
	h.advance(2 * time.Hour)
	h.until("the private copy is deleted", func() bool { return !exists(h.signInFile("grok")) })
	h.stop()
	for _, text := range []string{h.log(), fmt.Sprint(h.hive("grok").states)} {
		if strings.Contains(text, keyTwo) {
			t.Error("the key is in the log or a report")
		}
	}
}

func TestMultiXAIKeyIsNotCarriedToOrFromAnotherKind(t *testing.T) {
	h := newMultiHarness(t)
	c := &checkLog{}
	var pushed []apiPush
	var pm sync.Mutex
	noToken := func() {
		t.Helper()
		if exists(filepath.Join(h.share, "shared", "access-token")) {
			t.Error("there is an access-token file")
		}
	}
	h.answer(nil, apiAccount("acct", KindOpenAICompat, "shared", "https://gw.example/v1"))
	h.startAPI(c, &pushed, &pm)
	h.until("a request", func() bool { return h.hive("acct").current() != nil })
	first := h.hive("acct").current().RequestID
	h.deliverAPIKey("acct", keyOne)
	h.untilKey("shared", keyOne)
	// The next request of the old kind is dropped with the change of kind.
	var old string
	h.until("the next request", func() bool {
		if r := h.hive("acct").current(); r != nil && r.RequestID != first {
			old = r.RequestID
		}
		return old != ""
	})
	h.answer(nil, apiAccount("acct", KindXAIAPI, "shared", ""))
	h.until("the key of the other kind is gone", func() bool { return h.apiKey("shared") == "" })
	h.rounds()
	if h.apiKey("shared") != "" {
		t.Error("the key of another provider is published for xai-api")
	}
	h.deliverAPIKeyAfter("acct", keyTwo, old)
	h.untilKey("shared", keyTwo)
	noToken()
	h.answer(nil, chatGPT("acct", "shared"))
	h.until("the xAI key is gone", func() bool { return h.apiKey("shared") == "" })
	h.rounds()
	noToken()
}
