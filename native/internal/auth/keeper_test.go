// SPDX-License-Identifier: Apache-2.0

package auth

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"filippo.io/age"

	"github.com/Work-Fort/Adjutant/native/internal/hive"
)

const account = "chatgpt-main"

// fakeHive is Hive's sign-in API for one account.
type fakeHive struct {
	mu        sync.Mutex
	calls     []string
	request   *hive.SignInRequest
	requests  []hive.SignInRequest
	sealed    *hive.SealedSignIn
	states    []hive.SignInState
	failState int // number of PutState calls still to fail
	failGet   bool
}

func (h *fakeHive) PutRequest(_ context.Context, r hive.SignInRequest) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.calls = append(h.calls, "put request")
	if h.sealed != nil {
		h.sealed = nil // replacing drops an uncollected delivery
	}
	cp := r
	h.request = &cp
	h.requests = append(h.requests, r)
	return nil
}

func (h *fakeHive) GetSealed(context.Context) (hive.SealedSignIn, bool, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.calls = append(h.calls, "get sealed")
	if h.failGet {
		return hive.SealedSignIn{}, false, errors.New("hive down")
	}
	if h.sealed == nil {
		return hive.SealedSignIn{}, false, nil
	}
	return *h.sealed, true, nil
}

func (h *fakeHive) PutState(_ context.Context, s hive.SignInState) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.calls = append(h.calls, "put state "+s.State)
	if h.failState > 0 {
		h.failState--
		return &hive.StatusError{Op: "put state", Status: http.StatusBadGateway}
	}
	h.states = append(h.states, s)
	if s.RequestID != "" {
		if h.sealed != nil && h.sealed.RequestID == s.RequestID {
			h.sealed = nil
		}
		if h.request != nil && h.request.RequestID == s.RequestID {
			h.request = nil
		}
	}
	return nil
}

func (h *fakeHive) open() hive.SignInRequest {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.request == nil {
		panic("no open request")
	}
	return *h.request
}

func (h *fakeHive) deliver(t *testing.T, requestID, sealed string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.sealed = &hive.SealedSignIn{RequestID: requestID, Sealed: sealed}
}

func (h *fakeHive) lastState() hive.SignInState {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.states) == 0 {
		return hive.SignInState{}
	}
	return h.states[len(h.states)-1]
}

func (h *fakeHive) takeCalls() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	c := h.calls
	h.calls = nil
	return c
}

// idToken returns an unsigned JWT with sub.
func idToken(sub string) string {
	enc := base64.RawURLEncoding.EncodeToString
	claims, _ := json.Marshal(map[string]any{"sub": sub, "iss": "https://auth.openai.com"})
	return enc([]byte(`{"alg":"RS256"}`)) + "." + enc(claims) + ".c2ln"
}

// payload is what the app encrypts for req.
func payload(req hive.SignInRequest, sub, access string) map[string]any {
	return map[string]any{
		"version":             1,
		"request_id":          req.RequestID,
		"account_id":          req.AccountID,
		"host_id":             req.HostID,
		"client_id":           "app_client_1",
		"access_token":        access,
		"refresh_token":       "refresh-" + access,
		"id_token":            idToken(sub),
		"scope":               "openid offline_access resource.invoke " + PlanScope,
		"expires_at":          time.Date(2027, 1, 1, 13, 0, 0, 0, time.UTC).Format(time.RFC3339),
		"earliest_refresh_at": nil,
		"unknown_field":       "ignored",
	}
}

// seal encrypts v for the request's public key, as the app does.
func seal(t *testing.T, publicKey string, v any) string {
	t.Helper()
	recipient, err := age.ParseX25519Recipient(publicKey)
	if err != nil {
		t.Fatal(err)
	}
	plain, _ := json.Marshal(v)
	var buf bytes.Buffer
	w, err := age.Encrypt(&buf, recipient)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = w.Write(plain)
	_ = w.Close()
	return base64.StdEncoding.EncodeToString(buf.Bytes())
}

// tokenEndpoint is OpenAI's token endpoint.
type tokenEndpoint struct {
	*httptest.Server
	mu     sync.Mutex
	forms  []url.Values
	status int
	body   string
	// onRefresh is called while the request is under way.
	onRefresh func()
}

func newTokenEndpoint(t *testing.T) *tokenEndpoint {
	e := &tokenEndpoint{status: 200}
	e.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		e.mu.Lock()
		e.forms = append(e.forms, r.PostForm)
		status, body, hook := e.status, e.body, e.onRefresh
		n := len(e.forms)
		e.mu.Unlock()
		if hook != nil {
			hook()
		}
		if body == "" {
			body = fmt.Sprintf(`{"access_token":"access-%d","refresh_token":"refresh-%d","id_token":%q,"expires_in":3600,"scope":"x"}`, n, n, idToken("user-1"))
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(e.Close)
	return e
}

type harness struct {
	t     *testing.T
	hive  *fakeHive
	token *tokenEndpoint
	dir   string
	state string
	out   string
	now   time.Time
	logs  *bytes.Buffer
	mu    sync.Mutex
}

func newHarness(t *testing.T) *harness {
	dir := t.TempDir()
	return &harness{
		t: t, hive: &fakeHive{}, token: newTokenEndpoint(t), dir: dir,
		state: filepath.Join(dir, "state"), out: filepath.Join(dir, "share", "access-token"),
		now:  time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC),
		logs: &bytes.Buffer{},
	}
}

func (h *harness) keeper() *Keeper {
	h.t.Helper()
	k, err := NewKeeper(KeeperConfig{
		Account: account, OutputPath: h.out, StateDir: h.state, Hive: h.hive,
		TokenURL: h.token.URL, HTTPClient: h.token.Client(),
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

func (h *harness) advance(d time.Duration) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.now = h.now.Add(d)
}

func (h *harness) published() string {
	data, err := os.ReadFile(h.out)
	if errors.Is(err, os.ErrNotExist) {
		return ""
	}
	if err != nil {
		h.t.Fatal(err)
	}
	return string(data)
}

// signIn runs the whole handover for the user sub and returns the keeper.
func (h *harness) signIn(k *Keeper, sub, access string) {
	h.t.Helper()
	k.Step(context.Background())
	req := h.hive.open()
	h.hive.deliver(h.t, req.RequestID, seal(h.t, req.PublicKey, payload(req, sub, access)))
	k.Step(context.Background())
	if got := h.published(); got != access {
		h.t.Fatalf("published %q, want %q; logs:\n%s", got, access, h.logs)
	}
}

func TestHostIDIsCreatedOnceAndKept(t *testing.T) {
	h := newHarness(t)
	k := h.keeper()
	id := k.HostID()
	if !strings.HasPrefix(id, "urn:uuid:") || len(id) != len("urn:uuid:")+36 || id[len("urn:uuid:")+14] != '4' {
		t.Fatalf("host ID %q is no urn:uuid v4", id)
	}
	k.Close()
	if again := h.keeper().HostID(); again != id {
		t.Errorf("host ID changed across restarts: %q -> %q", id, again)
	}
	info, err := os.Stat(h.state)
	if err != nil || info.Mode().Perm() != 0o700 {
		t.Errorf("state dir mode %v, %v", info.Mode(), err)
	}
}

func TestOnlyOneKeeperPerStateDir(t *testing.T) {
	h := newHarness(t)
	h.keeper()
	if _, err := NewKeeper(KeeperConfig{Account: account, OutputPath: h.out, StateDir: h.state, Hive: h.hive}); err == nil {
		t.Fatal("a second keeper started on the same state directory")
	}
}

func TestConfigChecks(t *testing.T) {
	dir := t.TempDir()
	for name, cfg := range map[string]KeeperConfig{
		"no account":           {OutputPath: dir + "/out", StateDir: dir + "/s", Hive: &fakeHive{}},
		"no output":            {Account: account, StateDir: dir + "/s", Hive: &fakeHive{}},
		"no hive":              {Account: account, OutputPath: dir + "/out", StateDir: dir + "/s"},
		"output is state":      {Account: account, OutputPath: dir + "/s", StateDir: dir + "/s", Hive: &fakeHive{}},
		"output in state":      {Account: account, OutputPath: dir + "/s/token", StateDir: dir + "/s", Hive: &fakeHive{}},
		"state in output":      {Account: account, OutputPath: dir + "/o", StateDir: dir + "/o/s", Hive: &fakeHive{}},
		"request TTL too long": {Account: account, OutputPath: dir + "/out", StateDir: dir + "/s", Hive: &fakeHive{}, RequestTTL: 49 * time.Hour},
	} {
		if k, err := NewKeeper(cfg); err == nil {
			k.Close()
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestFirstStepOpensARequestAfterLooking(t *testing.T) {
	h := newHarness(t)
	k := h.keeper()
	k.Step(context.Background())
	if got := strings.Join(h.hive.takeCalls(), ","); got != "get sealed,put request" {
		t.Fatalf("calls %q, want get sealed before put request", got)
	}
	req := h.hive.open()
	if req.Version != 1 || req.AccountID != account || req.HostID != k.HostID() || !strings.HasPrefix(req.PublicKey, "age1") ||
		req.ClientID != "" || req.Subject != "" || req.RequestID == "" {
		t.Errorf("request %+v", req)
	}
	if exp, err := time.Parse(time.RFC3339, req.ExpiresAt); err != nil || !exp.Equal(h.now.Add(24*time.Hour)) {
		t.Errorf("expires_at %q", req.ExpiresAt)
	}
	info, err := os.Stat(filepath.Join(h.state, requestFile))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("request file: %v %v", info, err)
	}
	// Nothing changes while the request is open.
	k.Step(context.Background())
	if got := strings.Join(h.hive.takeCalls(), ","); got != "get sealed" {
		t.Errorf("calls %q", got)
	}
	// A restart keeps the request and its key, and opens it again in Hive.
	k.Close()
	k = h.keeper()
	k.Step(context.Background())
	if again := h.hive.open(); again.RequestID != req.RequestID || again.PublicKey != req.PublicKey {
		t.Errorf("restart replaced the request: %+v", again)
	}
	if got := strings.Join(h.hive.takeCalls(), ","); got != "get sealed,put request" {
		t.Errorf("calls after restart %q", got)
	}
}

func TestSignInIsSavedPublishedAndReported(t *testing.T) {
	h := newHarness(t)
	k := h.keeper()
	k.Step(context.Background())
	req := h.hive.open()
	h.hive.takeCalls()
	h.hive.deliver(t, req.RequestID, seal(t, req.PublicKey, payload(req, "user-1", "access-a")))
	k.Step(context.Background())

	if got := strings.Join(h.hive.takeCalls(), ","); got != "get sealed,put state connected,put request" {
		t.Errorf("calls %q", got)
	}
	if st := h.hive.lastState(); st != (hive.SignInState{State: "connected", Connected: true, RequestID: req.RequestID}) {
		t.Errorf("state %+v", st)
	}
	if got := h.published(); got != "access-a" {
		t.Errorf("published %q", got)
	}
	info, _ := os.Stat(h.out)
	if info.Mode().Perm() != 0o600 {
		t.Errorf("output mode %v", info.Mode())
	}
	var saved signIn
	if found, err := loadJSON(filepath.Join(h.state, signInFile), &saved); !found || err != nil {
		t.Fatal("sign-in not saved", err)
	}
	if saved.RefreshToken != "refresh-access-a" || saved.Subject != "user-1" || saved.ClientID != "app_client_1" || !saved.ReportedConnected {
		t.Errorf("saved %+v", saved)
	}
	if info, _ := os.Stat(filepath.Join(h.state, signInFile)); info.Mode().Perm() != 0o600 {
		t.Errorf("sign-in mode %v", info.Mode())
	}
	// The next request carries the registration and the account's subject.
	next := h.hive.open()
	if next.RequestID == req.RequestID || next.PublicKey == req.PublicKey || next.ClientID != "app_client_1" || next.Subject != "user-1" {
		t.Errorf("next request %+v", next)
	}
	for _, secret := range []string{"access-a", "refresh-access-a", idToken("user-1")} {
		if strings.Contains(h.logs.String(), secret) {
			t.Errorf("the log holds a token:\n%s", h.logs)
		}
	}
}

// The keeper stopped after receiving but before saving: the delivery is still
// in Hive and is taken after the restart.
func TestCrashBeforeSaving(t *testing.T) {
	h := newHarness(t)
	k := h.keeper()
	k.Step(context.Background())
	req := h.hive.open()
	k.Close()
	h.hive.deliver(t, req.RequestID, seal(t, req.PublicKey, payload(req, "user-1", "access-a")))
	k = h.keeper()
	k.Step(context.Background())
	if h.published() != "access-a" || h.hive.lastState().State != "connected" {
		t.Fatalf("published %q, state %+v; logs:\n%s", h.published(), h.hive.lastState(), h.logs)
	}
}

// The keeper saved the sign-in but stopped before Hive took the report: the
// same delivery comes again and is only reported, not imported again.
func TestCrashAfterSavingBeforeReport(t *testing.T) {
	h := newHarness(t)
	k := h.keeper()
	k.Step(context.Background())
	req := h.hive.open()
	sealed := seal(t, req.PublicKey, payload(req, "user-1", "access-a"))
	h.hive.deliver(t, req.RequestID, sealed)
	h.hive.failState = 100
	k.Step(context.Background())
	if h.published() != "access-a" {
		t.Fatal("not published")
	}
	// Meanwhile the token is renewed.
	h.advance(56 * time.Minute)
	k.Step(context.Background())
	if h.published() != "access-1" {
		t.Fatalf("not renewed: %q; logs:\n%s", h.published(), h.logs)
	}
	k.Close()
	// The request file can still be there from before the crash.
	_ = saveJSON(filepath.Join(h.state, requestFile), pendingRequest{RequestID: req.RequestID, PrivateKey: "AGE-SECRET-KEY-1X", PublicKey: req.PublicKey, ExpiresAt: h.now.Add(time.Hour)})

	h.hive.failState = 0
	h.hive.takeCalls()
	k = h.keeper()
	k.Step(context.Background())
	if h.published() != "access-1" {
		t.Errorf("the delivery was imported again: published %q", h.published())
	}
	h.hive.mu.Lock()
	sealedLeft := h.hive.sealed
	h.hive.mu.Unlock()
	if st := h.hive.lastState(); st.State != "connected" || st.RequestID != req.RequestID || sealedLeft != nil {
		t.Errorf("state %+v, delivery left %v", st, sealedLeft)
	}
	if next := h.hive.open(); next.RequestID == req.RequestID {
		t.Error("no new request after the report")
	}
}

// Hive deletes an uncollected delivery after 10 minutes; the user can then try
// again with the same request.
func TestRetryOnTheSameRequest(t *testing.T) {
	h := newHarness(t)
	k := h.keeper()
	k.Step(context.Background())
	req := h.hive.open()
	h.advance(11 * time.Minute) // a delivery came and expired unseen
	k.Step(context.Background())
	if again := h.hive.open(); again.RequestID != req.RequestID {
		t.Fatal("the request was replaced")
	}
	h.hive.deliver(t, req.RequestID, seal(t, req.PublicKey, payload(req, "user-1", "access-a")))
	k.Step(context.Background())
	if h.published() != "access-a" {
		t.Fatalf("retry on the same request failed; logs:\n%s", h.logs)
	}
}

// A request near its end is replaced, but only after a waiting delivery was
// collected.
func TestReplacementWithADeliveryWaiting(t *testing.T) {
	h := newHarness(t)
	k := h.keeper()
	k.Step(context.Background())
	req := h.hive.open()
	h.advance(24*time.Hour - 5*time.Minute)
	p := payload(req, "user-1", "access-a")
	p["expires_at"] = h.now.Add(time.Hour).Format(time.RFC3339)
	h.hive.deliver(t, req.RequestID, seal(t, req.PublicKey, p))
	h.hive.takeCalls()
	k.Step(context.Background())
	if h.published() != "access-a" {
		t.Fatalf("the delivery was lost; logs:\n%s", h.logs)
	}
	if got := strings.Join(h.hive.takeCalls(), ","); got != "get sealed,put state connected,put request" {
		t.Errorf("calls %q", got)
	}
	// Without a delivery, a request near its end is simply replaced.
	open := h.hive.open()
	h.advance(24*time.Hour - 5*time.Minute)
	k.Step(context.Background())
	if h.hive.open().RequestID == open.RequestID {
		t.Error("the request was not replaced before it expired")
	}
}

func TestSignInWithAnotherChatGPTAccountIsRefused(t *testing.T) {
	h := newHarness(t)
	k := h.keeper()
	h.signIn(k, "user-1", "access-a")
	req := h.hive.open()
	h.hive.deliver(t, req.RequestID, seal(t, req.PublicKey, payload(req, "user-2", "access-b")))
	k.Step(context.Background())
	if st := h.hive.states[len(h.hive.states)-1]; st.State != "failed" || !st.Connected || st.RequestID != req.RequestID || !strings.Contains(st.Reason, "another ChatGPT account") {
		t.Errorf("state %+v", st)
	}
	if h.published() != "access-a" {
		t.Errorf("the old sign-in was replaced: %q", h.published())
	}
	var saved signIn
	_, _ = loadJSON(filepath.Join(h.state, signInFile), &saved)
	if saved.Subject != "user-1" || saved.AccessToken != "access-a" {
		t.Errorf("saved %+v", saved)
	}
	if next := h.hive.open(); next.RequestID == req.RequestID || next.PublicKey == req.PublicKey {
		t.Error("no new request with a new key after failed")
	}
	// The same account signs in again: accepted.
	next := h.hive.open()
	h.hive.deliver(t, next.RequestID, seal(t, next.PublicKey, payload(next, "user-1", "access-c")))
	k.Step(context.Background())
	if h.published() != "access-c" {
		t.Errorf("published %q", h.published())
	}
}

func TestBadDeliveriesAreRefused(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(req hive.SignInRequest, p map[string]any) any
		reason string
	}{
		"version 2":        {func(_ hive.SignInRequest, p map[string]any) any { p["version"] = 2; return p }, "version 2"},
		"no version":       {func(_ hive.SignInRequest, p map[string]any) any { delete(p, "version"); return p }, "no version"},
		"other request":    {func(_ hive.SignInRequest, p map[string]any) any { p["request_id"] = "other"; return p }, "another request"},
		"other account":    {func(_ hive.SignInRequest, p map[string]any) any { p["account_id"] = "other"; return p }, "another account"},
		"other host":       {func(_ hive.SignInRequest, p map[string]any) any { p["host_id"] = "urn:uuid:x"; return p }, "another host"},
		"no plan scope":    {func(_ hive.SignInRequest, p map[string]any) any { p["scope"] = "openid offline_access"; return p }, PlanScope},
		"no refresh token": {func(_ hive.SignInRequest, p map[string]any) any { delete(p, "refresh_token"); return p }, "no refresh_token"},
		"no expiry":        {func(_ hive.SignInRequest, p map[string]any) any { delete(p, "expires_at"); return p }, "expires_at"},
		"bad id token":     {func(_ hive.SignInRequest, p map[string]any) any { p["id_token"] = "x"; return p }, "subject"},
		"not json":         {func(hive.SignInRequest, map[string]any) any { return []string{"x"} }, "JSON object"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			k := h.keeper()
			k.Step(context.Background())
			req := h.hive.open()
			h.hive.deliver(t, req.RequestID, seal(t, req.PublicKey, tc.change(req, payload(req, "user-1", "access-a"))))
			k.Step(context.Background())
			st := h.hive.lastState()
			if st.State != "failed" || st.Connected || st.RequestID != req.RequestID || !strings.Contains(st.Reason, tc.reason) {
				t.Errorf("state %+v, want reason with %q", st, tc.reason)
			}
			if h.published() != "" {
				t.Error("a refused sign-in was published")
			}
			if next := h.hive.open(); next.RequestID == req.RequestID || next.PublicKey == req.PublicKey {
				t.Error("no new request with a new key after failed")
			}
			if strings.Contains(st.Reason+h.logs.String(), "access-a") {
				t.Errorf("a token leaked: %q\n%s", st.Reason, h.logs)
			}
		})
	}
}

func TestUndecryptableAndExpiredDeliveries(t *testing.T) {
	h := newHarness(t)
	k := h.keeper()
	h.signIn(k, "user-1", "access-a")

	// Encrypted for another key.
	req := h.hive.open()
	other, _ := age.GenerateX25519Identity()
	h.hive.deliver(t, req.RequestID, seal(t, other.Recipient().String(), payload(req, "user-1", "access-b")))
	k.Step(context.Background())
	if st := h.hive.lastState(); st.State != "failed" || !st.Connected || !strings.Contains(st.Reason, "decrypted") {
		t.Errorf("state %+v", st)
	}
	// Not base64.
	req = h.hive.open()
	h.hive.deliver(t, req.RequestID, "%%%")
	k.Step(context.Background())
	if st := h.hive.lastState(); st.State != "failed" || !strings.Contains(st.Reason, "base64") {
		t.Errorf("state %+v", st)
	}
	// For a request that is not the open one.
	req = h.hive.open()
	h.hive.deliver(t, "old-request", seal(t, req.PublicKey, payload(req, "user-1", "access-b")))
	k.Step(context.Background())
	if st := h.hive.lastState(); st.State != "failed" || st.RequestID != "old-request" {
		t.Errorf("state %+v", st)
	}
	if h.hive.open().RequestID != req.RequestID {
		t.Error("the open request was replaced for a delivery of another one")
	}
	// After the request expired (Hive still had it).
	h.advance(24*time.Hour + time.Minute)
	h.hive.deliver(t, req.RequestID, seal(t, req.PublicKey, payload(req, "user-1", "access-b")))
	h.token.mu.Lock()
	h.token.status, h.token.body = 500, `{}` // keep the old token as it is
	h.token.mu.Unlock()
	k.Step(context.Background())
	if st := h.hive.lastState(); st.State != "failed" || !strings.Contains(st.Reason, "expired") {
		t.Errorf("state %+v", st)
	}
}

func TestFailedReportsAreRepeated(t *testing.T) {
	h := newHarness(t)
	k := h.keeper()
	k.Step(context.Background())
	req := h.hive.open()
	h.hive.deliver(t, req.RequestID, seal(t, req.PublicKey, payload(req, "user-1", "access-a")))
	h.hive.failState = 1
	h.hive.takeCalls()
	k.Step(context.Background())
	// Saved and published, but neither report arrived: no new request yet.
	if got := strings.Join(h.hive.takeCalls(), ","); got != "get sealed,put state connected" {
		t.Errorf("calls %q", got)
	}
	if h.published() != "access-a" {
		t.Error("not published")
	}
	k.Step(context.Background())
	if got := strings.Join(h.hive.takeCalls(), ","); got != "put state connected,get sealed,put request" {
		t.Errorf("calls %q", got)
	}
	if st := h.hive.lastState(); st.State != "connected" || st.RequestID != req.RequestID {
		t.Errorf("state %+v", st)
	}
	k.Step(context.Background())
	if got := strings.Join(h.hive.takeCalls(), ","); got != "get sealed" {
		t.Errorf("the report was sent again: %q", got)
	}

	// A failed report for a refused delivery is repeated too.
	req = h.hive.open()
	h.hive.deliver(t, req.RequestID, "%%%")
	h.hive.failState = 1
	k.Step(context.Background())
	k.Step(context.Background())
	if st := h.hive.lastState(); st.State != "failed" || st.RequestID != req.RequestID || !strings.Contains(st.Reason, "base64") {
		t.Errorf("state %+v: the retry lost the reason", st)
	}
}

func TestHiveUnreachableOpensNothing(t *testing.T) {
	h := newHarness(t)
	h.hive.failGet = true
	k := h.keeper()
	k.Step(context.Background())
	k.Step(context.Background())
	if got := strings.Join(h.hive.takeCalls(), ","); got != "get sealed,get sealed" {
		t.Errorf("calls %q: a request was put without looking first", got)
	}
	if n := strings.Count(h.logs.String(), "cannot read deliveries"); n != 1 {
		t.Errorf("logged %d times", n)
	}
}

func TestRenewal(t *testing.T) {
	h := newHarness(t)
	k := h.keeper()
	h.signIn(k, "user-1", "access-a") // expires 13:00
	h.advance(50 * time.Minute)
	k.Step(context.Background())
	if len(h.token.forms) != 0 {
		t.Fatal("renewed too early")
	}
	// Five minutes before expiry; the saved file must have the new refresh
	// token before the access token is published.
	h.advance(6 * time.Minute)
	h.token.onRefresh = nil
	k.Step(context.Background())
	if len(h.token.forms) != 1 {
		t.Fatalf("%d renewals; logs:\n%s", len(h.token.forms), h.logs)
	}
	form := h.token.forms[0]
	want := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {"refresh-access-a"}, "client_id": {"app_client_1"}, "resource": {DefaultResource}}
	if form.Encode() != want.Encode() {
		t.Errorf("form %v", form)
	}
	var saved signIn
	_, _ = loadJSON(filepath.Join(h.state, signInFile), &saved)
	if saved.RefreshToken != "refresh-1" || saved.AccessToken != "access-1" || !saved.ExpiresAt.Equal(h.now.Add(time.Hour)) {
		t.Errorf("saved %+v", saved)
	}
	if h.published() != "access-1" {
		t.Errorf("published %q", h.published())
	}
	// The renewed token is used after a restart; the rotated refresh token too.
	k.Close()
	k = h.keeper()
	h.advance(56 * time.Minute)
	k.Step(context.Background())
	if got := h.token.forms[1].Get("refresh_token"); got != "refresh-1" {
		t.Errorf("second renewal used %q", got)
	}
	if strings.Contains(h.logs.String(), "refresh-1") || strings.Contains(h.logs.String(), "access-1") {
		t.Errorf("tokens in the log:\n%s", h.logs)
	}
}

func TestEarliestRefreshAtIsRespected(t *testing.T) {
	h := newHarness(t)
	k := h.keeper()
	k.Step(context.Background())
	req := h.hive.open()
	p := payload(req, "user-1", "access-a")
	p["earliest_refresh_at"] = h.now.Add(58 * time.Minute).Format(time.RFC3339)
	h.hive.deliver(t, req.RequestID, seal(t, req.PublicKey, p))
	k.Step(context.Background())
	h.advance(56 * time.Minute) // inside the lead, before earliest_refresh_at
	k.Step(context.Background())
	if len(h.token.forms) != 0 {
		t.Fatal("renewed before earliest_refresh_at")
	}
	h.advance(2 * time.Minute)
	k.Step(context.Background())
	if len(h.token.forms) != 1 {
		t.Fatal("not renewed after earliest_refresh_at")
	}
	// The answer's earliest_refresh_at counts for the next one (Unix seconds).
	h.advance(56 * time.Minute)
	h.token.body = fmt.Sprintf(`{"access_token":"access-x","refresh_token":"refresh-x","expires_in":3600,"earliest_refresh_at":%d}`, h.now.Add(59*time.Minute).Unix())
	k.Step(context.Background())
	if len(h.token.forms) != 2 {
		t.Fatal("second renewal missing")
	}
	h.advance(56 * time.Minute)
	k.Step(context.Background())
	if len(h.token.forms) != 2 {
		t.Error("renewed before the earliest_refresh_at of the renewal")
	}
}

func TestTerminalRefreshErrors(t *testing.T) {
	for _, body := range []string{
		`{"error":"invalid_grant","error_description":"secret detail refresh-access-a"}`,
		`{"error":{"code":"refresh_token_expired","message":"m"}}`,
		`{"error":{"code":"refresh_token_invalidated"}}`,
		`{"error":"invalid_grant","code":"refresh_token_reused"}`,
	} {
		h := newHarness(t)
		k := h.keeper()
		h.signIn(k, "user-1", "access-a")
		h.token.status, h.token.body = 400, body
		h.advance(56 * time.Minute)
		k.Step(context.Background())
		if h.published() != "" {
			t.Errorf("%s: the revoked token is still published", body)
		}
		st := h.hive.lastState()
		if st.State != "sign_in_required" || st.Connected || st.RequestID != "" {
			t.Errorf("%s: state %+v", body, st)
		}
		if strings.Contains(st.Reason+h.logs.String(), "refresh-access-a") || strings.Contains(st.Reason, "secret detail") {
			t.Errorf("%s: secret in reason %q or log", body, st.Reason)
		}
		// No more renewals, and the request stays open for a new sign-in.
		k.Step(context.Background())
		if len(h.token.forms) != 1 {
			t.Errorf("%s: %d renewals", body, len(h.token.forms))
		}
		req := h.hive.open()
		if req.Subject != "user-1" {
			t.Errorf("%s: request %+v", body, req)
		}
		// Recovers by signing in again; the state is kept across a restart.
		k.Close()
		k = h.keeper()
		h.hive.deliver(t, req.RequestID, seal(t, req.PublicKey, payload(req, "user-1", "access-new")))
		k.Step(context.Background())
		if h.published() != "access-new" || h.hive.lastState().State != "connected" {
			t.Errorf("%s: no recovery; published %q", body, h.published())
		}
	}
}

func TestTransientRefreshErrorsBackOff(t *testing.T) {
	h := newHarness(t)
	k := h.keeper()
	h.signIn(k, "user-1", "access-a")
	h.token.status, h.token.body = 503, `{"error":"server_error"}`
	h.advance(56 * time.Minute)
	k.Step(context.Background())
	k.Step(context.Background())
	if len(h.token.forms) != 1 {
		t.Fatalf("%d attempts without waiting", len(h.token.forms))
	}
	h.advance(31 * time.Second)
	k.Step(context.Background())
	h.advance(31 * time.Second) // the wait doubled to 60s
	k.Step(context.Background())
	if len(h.token.forms) != 2 {
		t.Fatalf("%d attempts, want 2", len(h.token.forms))
	}
	if h.published() != "access-a" || h.hive.lastState().State != "connected" {
		t.Error("a transient error ended the sign-in")
	}
	// Once the token expired, agents get no expired token.
	h.advance(10 * time.Minute)
	k.Step(context.Background())
	if h.published() != "" {
		t.Error("an expired token is still published")
	}
	h.token.status, h.token.body = 200, ""
	h.advance(15 * time.Minute)
	k.Step(context.Background())
	if !strings.HasPrefix(h.published(), "access-") || h.published() == "access-a" {
		t.Errorf("no recovery: %q", h.published())
	}
}

// Agents re-read the published file: every version they can see is a whole
// token.
func TestPublishingIsAtomicForReaders(t *testing.T) {
	h := newHarness(t)
	k := h.keeper()
	h.signIn(k, "user-1", "access-a")
	long := strings.Repeat("t", 8192)
	h.token.body = `{"access_token":"` + long + `","refresh_token":"r","expires_in":3600}`
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				data, err := os.ReadFile(h.out)
				if err == nil && string(data) != "access-a" && string(data) != long {
					t.Errorf("partial token of %d bytes", len(data))
					return
				}
			}
		}()
	}
	h.advance(56 * time.Minute)
	k.Step(context.Background())
	time.Sleep(20 * time.Millisecond)
	close(stop)
	wg.Wait()
	if h.published() != long {
		t.Error("not renewed")
	}
}

func TestErrorCode(t *testing.T) {
	for body, want := range map[string]string{
		`{"error":"invalid_grant"}`:                                "invalid_grant",
		`{"error":{"code":"refresh_token_reused"}}`:                "refresh_token_reused",
		`{"error":"invalid_grant","code":"refresh_token_expired"}`: "refresh_token_expired",
		`{"error":"has spaces and a token abc.def"}`:               "",
		`not json`: "",
	} {
		if got := errorCode([]byte(body)); got != want {
			t.Errorf("%s: %q, want %q", body, got, want)
		}
	}
}

type probeTransport func(*http.Request) (*http.Response, error)

func (f probeTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestEarlyRenewalProbe(t *testing.T) {
	for _, tc := range []struct {
		status    int
		terminal  bool
		wantToken string
	}{
		{200, false, "access-a"},
		{401, false, "access-1"},
		{401, true, ""},
		{429, false, "access-a"},
		{503, false, "access-a"},
	} {
		t.Run(fmt.Sprintf("HTTP%d/terminal=%t", tc.status, tc.terminal), func(t *testing.T) {
			h := newHarness(t)
			k := h.keeper()
			h.signIn(k, "user-1", "access-a")
			k.signIn.EarliestRefreshAt = h.now.Add(58 * time.Minute)
			if tc.terminal {
				h.token.status, h.token.body = 400, `{"error":"invalid_grant"}`
			}
			probes := 0
			transport := k.cfg.HTTPClient.Transport
			k.cfg.HTTPClient.Transport = probeTransport(func(r *http.Request) (*http.Response, error) {
				if r.URL.String() == h.token.URL {
					return transport.RoundTrip(r)
				}
				probes++
				if r.Method != "GET" || r.URL.String() != "https://api.openai.com/v1/models" || r.Header.Get("Authorization") != "Bearer access-a" {
					t.Error("unexpected models probe")
				}
				return &http.Response{StatusCode: tc.status, Body: http.NoBody}, nil
			})
			k.Step(t.Context())
			if probes != 0 {
				t.Fatal("probed with interval zero")
			}
			k.cfg.ProbeInterval = 5 * time.Minute
			k.Step(t.Context())
			h.advance(4 * time.Minute)
			k.Step(t.Context())
			want := 0
			if tc.status == 401 {
				want = 1
			}
			if probes != 1 || len(h.token.forms) != want || h.published() != tc.wantToken || strings.Count(h.logs.String(), "renewing early") != want {
				t.Fatalf("probes=%d renewals=%d; logs: %s", probes, len(h.token.forms), h.logs)
			}
			if tc.terminal && h.hive.lastState().State != "sign_in_required" {
				t.Fatal("missing sign-in required report")
			}
			if want == 0 {
				h.advance(time.Minute)
				k.Step(t.Context())
				if probes != 2 {
					t.Fatal("missing next probe")
				}
			}
		})
	}
}
