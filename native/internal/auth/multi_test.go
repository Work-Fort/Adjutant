// SPDX-License-Identifier: Apache-2.0

package auth

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Work-Fort/Adjutant/native/internal/hive"
)

// planServer is OpenAI's token endpoint for several sign-ins, told apart by
// their client ID. Renewed tokens are acc-<client>-<n>.
type planServer struct {
	*httptest.Server
	mu    sync.Mutex
	mode  map[string]string // client ID → "hang", "revoked" or "down"
	count map[string]int
	wrong []string // renewals with another sign-in's refresh token
}

func newPlanServer(t *testing.T) *planServer {
	p := &planServer{mode: map[string]string{}, count: map[string]int{}}
	p.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		client, refresh := r.PostForm.Get("client_id"), r.PostForm.Get("refresh_token")
		p.mu.Lock()
		p.count[client]++
		n, mode := p.count[client], p.mode[client]
		if !strings.HasPrefix(refresh, "refresh-acc-"+client+"-") {
			p.wrong = append(p.wrong, client)
		}
		p.mu.Unlock()
		switch mode {
		case "hang":
			<-r.Context().Done()
			return
		case "revoked":
			w.WriteHeader(400)
			_, _ = io.WriteString(w, `{"error":"invalid_grant"}`)
			return
		case "down":
			w.WriteHeader(503)
			return
		}
		fmt.Fprintf(w, `{"access_token":"acc-%s-%d","refresh_token":"refresh-acc-%s-%d","expires_in":3600}`, client, n, client, n)
	}))
	t.Cleanup(p.Close)
	return p
}

func (p *planServer) set(client, mode string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.mode[client] = mode
}

func (p *planServer) renewals(client string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.count[client]
}

// hiveAccount is Hive's sign-in API of one account; it can hang.
type hiveAccount struct {
	*fakeHive
	mu   sync.Mutex
	hang bool
}

func (h *hiveAccount) setHang(v bool) { h.mu.Lock(); defer h.mu.Unlock(); h.hang = v }

func (h *hiveAccount) GetSealed(ctx context.Context) (hive.SealedSignIn, bool, error) {
	h.mu.Lock()
	hang := h.hang
	h.mu.Unlock()
	if hang {
		<-ctx.Done()
		return hive.SealedSignIn{}, false, ctx.Err()
	}
	return h.fakeHive.GetSealed(ctx)
}

func (h *hiveAccount) sealedCalls() (n int) {
	h.fakeHive.mu.Lock()
	defer h.fakeHive.mu.Unlock()
	for _, c := range h.calls {
		if c == "get sealed" {
			n++
		}
	}
	return n
}

func (h *hiveAccount) current() *hive.SignInRequest {
	h.fakeHive.mu.Lock()
	defer h.fakeHive.mu.Unlock()
	if h.request == nil {
		return nil
	}
	cp := *h.request
	return &cp
}

// secrets matches the access and refresh tokens, ID tokens and private keys of
// these tests, and no UUID.
var secrets = regexp.MustCompile(`acc-c\d-\d|AGE-SECRET-KEY|eyJ`)

// multiHarness is a Hive, an OpenAI and a drive for one Multi.
type multiHarness struct {
	t            *testing.T
	state, share string
	plan         *planServer
	mode         os.FileMode

	mu      sync.Mutex
	now     time.Time
	logs    bytes.Buffer
	list    []hive.SignInAccount
	listErr error
	asked   int
	hives   map[string]*hiveAccount
	pushed  []string // account=token
	pushErr func(account string) error

	stop func()
}

func newMultiHarness(t *testing.T) *multiHarness {
	dir := t.TempDir()
	h := &multiHarness{
		t: t, state: filepath.Join(dir, "state"), share: filepath.Join(dir, "share"), plan: newPlanServer(t),
		now: time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC), hives: map[string]*hiveAccount{}, stop: func() {},
	}
	t.Cleanup(func() {
		h.stop()
		logs := h.log()
		if secret := secrets.FindString(logs); secret != "" {
			t.Errorf("the log holds a secret (%s):\n%s", secret, logs)
		}
		h.plan.mu.Lock()
		defer h.plan.mu.Unlock()
		if len(h.plan.wrong) > 0 {
			t.Errorf("client IDs sent with the tokens of another sign-in: %v", h.plan.wrong)
		}
	})
	return h
}

func (h *multiHarness) SignIns(context.Context) ([]hive.SignInAccount, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.asked++
	return append([]hive.SignInAccount{}, h.list...), h.listErr
}

func (h *multiHarness) hive(account string) *hiveAccount {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.hives[account] == nil {
		h.hives[account] = &hiveAccount{fakeHive: &fakeHive{}}
	}
	return h.hives[account]
}

func (h *multiHarness) config() MultiConfig {
	return MultiConfig{
		ShareDir: h.share, StateDir: h.state, Interval: 2 * time.Millisecond, OutputMode: h.mode,
		TokenURL: h.plan.URL, HTTPClient: h.plan.Client(), Accounts: h,
		SignIn: func(account string) (SignInAPI, error) { return h.hive(account), nil },
		PushModels: func(_ context.Context, account, token string) (int, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			h.pushed = append(h.pushed, account+"="+token)
			if h.pushErr != nil {
				if err := h.pushErr(account); err != nil {
					return 0, fmt.Errorf("%w for %s", err, token)
				}
			}
			return 3, nil
		},
		Now: func() time.Time { h.mu.Lock(); defer h.mu.Unlock(); return h.now },
		Logf: func(format string, args ...any) {
			h.mu.Lock()
			defer h.mu.Unlock()
			fmt.Fprintf(&h.logs, format+"\n", args...)
		},
	}
}

// start runs a Multi until stop.
func (h *multiHarness) start() *Multi {
	h.t.Helper()
	m, err := NewMulti(h.config())
	if err != nil {
		h.t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = m.Run(ctx) }()
	h.stop = func() { cancel(); <-done; h.stop = func() {} }
	return m
}

func chatGPT(account, ref string) hive.SignInAccount {
	return hive.SignInAccount{Account: account, Kind: "openai-chatgpt", CredentialRef: ref, State: "sign_in_required"}
}

func (h *multiHarness) answer(err error, list ...hive.SignInAccount) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.list, h.listErr = list, err
}

func (h *multiHarness) advance(d time.Duration) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.now = h.now.Add(d)
}

func (h *multiHarness) log() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.logs.String()
}

func (h *multiHarness) until(what string, ok func() bool) {
	h.t.Helper()
	for deadline := time.Now().Add(20 * time.Second); !ok(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			h.t.Fatalf("timed out: %s; log:\n%s", what, h.log())
		}
	}
}

// rounds waits until Hive's next answers have been handled.
func (h *multiHarness) rounds() {
	h.t.Helper()
	asked := func() int { h.mu.Lock(); defer h.mu.Unlock(); return h.asked }
	n := asked()
	h.until("more questions to Hive", func() bool { return asked() >= n+3 })
}

func (h *multiHarness) token(ref string) string {
	data, _ := os.ReadFile(filepath.Join(h.share, ref, "access-token"))
	return string(data)
}

func (h *multiHarness) untilToken(ref, want string) {
	h.t.Helper()
	h.until(fmt.Sprintf("token %q in %s", want, ref), func() bool { return h.token(ref) == want })
}

// signIn signs in to account with the client ID client and the token
// acc-<client>-0, and waits for it in folder ref.
func (h *multiHarness) signIn(account, ref, client string) {
	h.t.Helper()
	ha := h.hive(account)
	h.until("a request for "+account, func() bool { return ha.current() != nil })
	req := *ha.current()
	h.deliver(account, req, client)
	h.untilToken(ref, "acc-"+client+"-0")
	h.until("a new request for "+account, func() bool { r := ha.current(); return r != nil && r.RequestID != req.RequestID })
}

func (h *multiHarness) deliver(account string, req hive.SignInRequest, client string) {
	h.t.Helper()
	p := payload(req, "user-"+client, "acc-"+client+"-0")
	p["client_id"] = client
	h.hive(account).deliver(h.t, req.RequestID, seal(h.t, req.PublicKey, p))
}

func (h *multiHarness) signInFile(account string) string {
	return filepath.Join(h.state, accountsDir, account, signInFile)
}

func exists(path string) bool { _, err := os.Lstat(path); return err == nil }

func TestMultiServesAccountsAddedWhileRunning(t *testing.T) {
	h := newMultiHarness(t)
	h.mode = 0o640
	h.answer(nil, chatGPT("one", "one"))
	m := h.start()
	h.signIn("one", "one", "c1")
	h.answer(nil, chatGPT("one", "one"), chatGPT("two", "folder-2"), chatGPT("three", "three"))
	h.signIn("two", "folder-2", "c2")
	h.until("a folder before the sign-in", func() bool { return exists(filepath.Join(h.share, "three")) })

	for _, a := range []string{"one", "two", "three"} {
		if r := h.hive(a).current(); a != "three" && (r == nil || r.HostID != m.HostID() || r.AccountID != a) {
			t.Errorf("request of %s: %+v", a, r)
		}
	}
	if h.hive("one").current().ClientID != "c1" || h.hive("two").current().ClientID != "c2" {
		t.Error("client IDs mixed up")
	}
	for path, want := range map[string]os.FileMode{
		filepath.Join(h.share, "one"):                 0o750,
		filepath.Join(h.share, "one", "access-token"): 0o640,
		filepath.Join(h.state, accountsDir, "one"):    0o700,
		h.signInFile("one"):                           0o600,
		filepath.Join(h.state, accountsFile):          0o600,
	} {
		if info, err := os.Stat(path); err != nil || info.Mode().Perm() != want {
			t.Errorf("%s: %v %v, want %o", path, info, err, want)
		}
	}
	if !strings.Contains(h.log(), "account two: saved the sign-in") {
		t.Errorf("log lines do not name the account:\n%s", h.log())
	}
	// Both are renewed, each with its own client and tokens.
	h.advance(56 * time.Minute)
	h.untilToken("one", "acc-c1-1")
	h.untilToken("folder-2", "acc-c2-1")
}

func TestMultiAccountRemovedAndReturning(t *testing.T) {
	h := newMultiHarness(t)
	h.answer(nil, chatGPT("one", "one"), chatGPT("two", "two"))
	h.start()
	h.signIn("one", "one", "c1")
	h.signIn("two", "two", "c2")

	h.answer(nil, chatGPT("two", "two"))
	h.untilToken("one", "")
	if !exists(filepath.Join(h.share, "one")) {
		t.Error("the folder was removed")
	}
	h.rounds() // a step under way ends
	h.advance(56 * time.Minute)
	h.untilToken("two", "acc-c2-1")
	h.rounds()
	if h.plan.renewals("c1") != 0 {
		t.Error("renewed a removed account")
	}

	// Back within the hour, also after a restart: the sign-in is still there,
	// and Hive hears about it.
	h.stop()
	h.start()
	h.rounds()
	if !exists(h.signInFile("one")) {
		t.Fatal("sign-in deleted before the hour was over")
	}
	before := len(h.states("one"))
	h.answer(nil, chatGPT("one", "one"), chatGPT("two", "two"))
	h.untilToken("one", "acc-c1-1")
	h.stop()
	h.start()
	h.answer(nil, chatGPT("two", "two"))
	h.untilToken("one", "")
	h.answer(nil, chatGPT("one", "one"), chatGPT("two", "two"))
	h.untilToken("one", "acc-c1-1")
	h.until("a new report of the connected account", func() bool {
		s := h.states("one")
		return len(s) > before && s[len(s)-1] == hive.SignInState{State: hive.SignInConnected, Connected: true}
	})
	if h.token("two") != "acc-c2-1" {
		t.Errorf("the other account was affected: %q", h.token("two"))
	}
}

func (h *multiHarness) states(account string) []hive.SignInState {
	ha := h.hive(account)
	ha.fakeHive.mu.Lock()
	defer ha.fakeHive.mu.Unlock()
	return append([]hive.SignInState{}, ha.fakeHive.states...)
}

func TestMultiDeletesTheSignInAfterAnHour(t *testing.T) {
	h := newMultiHarness(t)
	h.answer(nil, chatGPT("one", "one"), chatGPT("two", "two"))
	h.start()
	h.signIn("one", "one", "c1")
	h.signIn("two", "two", "c2")
	h.answer(nil)
	h.untilToken("one", "")
	h.untilToken("two", "")
	h.stop() // the time counts across restarts

	h.advance(59 * time.Minute)
	h.start()
	h.rounds()
	if !exists(h.signInFile("one")) || !exists(h.signInFile("two")) {
		t.Fatal("deleted too early")
	}
	// No deletion without a successful answer.
	h.answer(errors.New("down"))
	h.rounds()
	h.advance(2 * time.Minute)
	h.rounds()
	if !exists(h.signInFile("one")) {
		t.Fatal("deleted while Hive was unreachable")
	}
	h.answer(nil, chatGPT("two", "two"))
	h.until("the sign-in is deleted", func() bool { return !exists(filepath.Join(h.state, accountsDir, "one")) })
	h.rounds()
	if !exists(h.signInFile("two")) {
		t.Error("the returned account lost its sign-in")
	}
	if !exists(filepath.Join(h.share, "one")) {
		t.Error("the empty folder is gone")
	}
	// The name can be used again, from nothing.
	h.hive("one").fakeHive = &fakeHive{}
	h.answer(nil, chatGPT("one", "one"), chatGPT("two", "two"))
	h.until("a fresh request", func() bool { r := h.hive("one").current(); return r != nil && r.ClientID == "" })
}

func TestMultiHiveErrorsKeepKnownAccounts(t *testing.T) {
	h := newMultiHarness(t)
	h.answer(nil, chatGPT("one", "one"))
	h.start()
	h.signIn("one", "one", "c1")
	for _, err := range []error{
		errors.New("connection refused"),
		&hive.StatusError{Op: "get sign-ins", Status: 404},
		&hive.StatusError{Op: "get sign-ins", Status: 500},
		errors.New("malformed answer"),
	} {
		h.answer(err)
		h.rounds()
		if h.token("one") != "acc-c1-0" {
			t.Fatalf("%v: token removed", err)
		}
	}
	// Also from the start, with renewals, and without a loss after an hour.
	h.stop()
	if err := os.Remove(filepath.Join(h.share, "one", "access-token")); err != nil {
		t.Fatal(err)
	}
	h.start()
	h.untilToken("one", "acc-c1-0")
	h.advance(56 * time.Minute)
	h.untilToken("one", "acc-c1-1")
	h.advance(56 * time.Minute)
	h.untilToken("one", "acc-c1-2")
	if n := strings.Count(h.log(), "malformed answer"); n != 2 { // once per process
		t.Errorf("error logged %d times", n)
	}
	// An empty list is an answer.
	h.answer(nil)
	h.untilToken("one", "")
}

func TestMultiChangedCredentialRef(t *testing.T) {
	h := newMultiHarness(t)
	h.answer(nil, chatGPT("one", "x"), chatGPT("two", "y"))
	h.start()
	h.signIn("one", "x", "c1")
	h.signIn("two", "y", "c2")
	h.answer(nil, chatGPT("one", "z"), chatGPT("two", "y"))
	h.until("the new folder has the token", func() bool { return h.token("z") == "acc-c1-0" && h.token("x") == "" })
	// Two accounts exchange folders.
	h.answer(nil, chatGPT("one", "y"), chatGPT("two", "z"))
	h.until("the exchange", func() bool { return h.token("y") == "acc-c1-0" && h.token("z") == "acc-c2-0" })
	h.rounds()
	if h.token("y") != "acc-c1-0" || h.token("z") != "acc-c2-0" {
		t.Error("the exchange did not last")
	}

	// A new folder that cannot be used: the old one is served until it can.
	if err := os.WriteFile(filepath.Join(h.share, "blocked"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	h.answer(nil, chatGPT("one", "blocked"), chatGPT("two", "z"))
	h.until("the error", func() bool {
		return strings.Contains(h.log(), "account one: cannot use its new folder, keeping folder y")
	})
	h.rounds()
	if h.token("y") != "acc-c1-0" {
		t.Error("the old token was removed before the new one was written")
	}
	h.advance(56 * time.Minute)
	h.untilToken("y", "acc-c1-1")
	h.untilToken("z", "acc-c2-1")
	// Also after a restart, and when the keeper stops in between.
	h.stop()
	h.start()
	h.rounds()
	if h.token("y") != "acc-c1-1" {
		t.Error("the old token was removed after a restart")
	}
	h.stop()
	if err := os.Remove(filepath.Join(h.share, "blocked")); err != nil {
		t.Fatal(err)
	}
	h.answer(errors.New("down"))
	h.start()
	h.until("the move is completed", func() bool { return h.token("blocked") == "acc-c1-1" && h.token("y") == "" })
}

func TestMultiSlowAccountDelaysNobody(t *testing.T) {
	h := newMultiHarness(t)
	h.answer(nil, chatGPT("slow", "slow"), chatGPT("slower", "slower"), chatGPT("good", "good"))
	h.start()
	h.signIn("slow", "slow", "c1")
	h.signIn("slower", "slower", "c2")
	h.signIn("good", "good", "c3")
	h.plan.set("c1", "hang")
	h.hive("slower").setHang(true)
	h.advance(56 * time.Minute)
	h.until("the hanging renewal", func() bool { return h.plan.renewals("c1") == 1 })
	h.untilToken("good", "acc-c3-1")
	// A new account is served, and the token of a hanging one ends in time.
	h.answer(nil, chatGPT("slow", "slow"), chatGPT("slower", "slower"), chatGPT("good", "good"), chatGPT("new", "new"))
	h.signIn("new", "new", "c4")
	h.advance(3 * time.Minute)
	h.rounds()
	if h.token("slow") != "acc-c1-0" {
		t.Error("a valid token was removed")
	}
	h.advance(2 * time.Minute)
	h.untilToken("slow", "")
	if n := h.plan.renewals("c1"); n != 1 {
		t.Errorf("%d renewals at once", n)
	}
	// Removing it works at once, too.
	h.answer(nil, chatGPT("slow", "slow"), chatGPT("good", "good"))
	h.untilToken("slower", "")
	h.untilToken("good", "acc-c3-1")
}

func TestMultiLostSignInOfOneAccount(t *testing.T) {
	h := newMultiHarness(t)
	h.answer(nil, chatGPT("one", "one"), chatGPT("two", "two"))
	h.start()
	h.signIn("one", "one", "c1")
	h.signIn("two", "two", "c2")
	h.plan.set("c1", "revoked")
	h.advance(56 * time.Minute)
	h.untilToken("two", "acc-c2-1")
	h.untilToken("one", "")
	h.until("the report", func() bool { return h.hive("one").lastState().State == hive.SignInRequired })
	if s := h.hive("two").lastState(); s.State != hive.SignInConnected {
		t.Errorf("state of the other account: %+v", s)
	}
	h.plan.set("c1", "")
	h.advance(-56 * time.Minute) // the payload's expiry is fixed
	h.signIn("one", "one", "c1")
}

func TestMultiRefusesTheDeliveryOfAnotherAccount(t *testing.T) {
	h := newMultiHarness(t)
	h.answer(nil, chatGPT("one", "one"), chatGPT("two", "two"))
	h.start()
	h.signIn("two", "two", "c2")
	one, two := h.hive("one"), h.hive("two")
	h.until("a request", func() bool { return one.current() != nil })
	req := *one.current()

	// The delivery for "one" as it is.
	h.deliver("two", req, "c1")
	h.until("the refusal", func() bool { return two.lastState().State == hive.SignInFailed })
	// And made for the request of "two", but naming "one".
	h.until("a request", func() bool { return two.current() != nil })
	mixed := *two.current()
	mixed.AccountID = "one"
	n := len(h.states("two"))
	h.deliver("two", mixed, "c1")
	h.until("the second refusal", func() bool { return len(h.states("two")) > n })
	if s := two.lastState(); s.State != hive.SignInFailed || !s.Connected || !strings.Contains(s.Reason, "another account") {
		t.Errorf("state %+v", s)
	}
	if h.token("two") != "acc-c2-0" || h.token("one") != "" {
		t.Errorf("tokens %q, %q", h.token("one"), h.token("two"))
	}
	h.signIn("one", "one", "c1")
}

func TestMultiSkipsWhatItCannotServe(t *testing.T) {
	h := newMultiHarness(t)
	other := chatGPT("claude", "claude")
	other.Kind = "claude"
	h.answer(nil, chatGPT("good", "good"), other, chatGPT("../evil", "evil"), chatGPT("bad-ref", "../../x"), chatGPT("dup1", "dup"), chatGPT("dup2", "dup"))
	h.start()
	h.signIn("good", "good", "c1")
	h.rounds()
	// A third one wants the folder of the served account.
	h.answer(nil, chatGPT("good", "good"), chatGPT("late", "good"))
	h.rounds()
	if h.token("good") != "acc-c1-0" {
		t.Error("the served account lost its folder to a duplicate")
	}
	entries, _ := os.ReadDir(h.share)
	if len(entries) != 1 {
		t.Errorf("folders %v", entries)
	}
	if entries, _ = os.ReadDir(filepath.Join(h.state, accountsDir)); len(entries) != 1 {
		t.Errorf("account directories %v", entries)
	}
	for _, line := range []string{`account "claude": skipped`, `account "../evil": skipped`, `account "bad-ref": credential_ref`, `account "dup1": credential_ref`, `account "dup2": credential_ref`, `account "late": credential_ref`} {
		if n := strings.Count(h.log(), line); n != 1 {
			t.Errorf("%s logged %d times:\n%s", line, n, h.log())
		}
	}
}

func TestAssignFolders(t *testing.T) {
	for name, tc := range map[string]struct {
		current map[string]string
		listed  []hive.SignInAccount
		want    map[string]string
	}{
		"new":                         {nil, []hive.SignInAccount{chatGPT("a", "a")}, map[string]string{"a": "a"}},
		"two new with one name":       {nil, []hive.SignInAccount{chatGPT("a", "x"), chatGPT("b", "x")}, map[string]string{}},
		"one served":                  {map[string]string{"b": "x"}, []hive.SignInAccount{chatGPT("a", "x"), chatGPT("b", "x")}, map[string]string{"b": "x"}},
		"change to a taken name":      {map[string]string{"a": "a", "b": "b"}, []hive.SignInAccount{chatGPT("a", "b"), chatGPT("b", "b")}, map[string]string{"a": "a", "b": "b"}},
		"and the old one is taken":    {map[string]string{"a": "a", "b": "b"}, []hive.SignInAccount{chatGPT("a", "b"), chatGPT("b", "b"), chatGPT("c", "a")}, map[string]string{"b": "b", "c": "a"}},
		"invalid new name":            {map[string]string{"a": "a"}, []hive.SignInAccount{chatGPT("a", "A/b")}, map[string]string{"a": "a"}},
		"name of a missing account":   {map[string]string{"a": "x"}, []hive.SignInAccount{chatGPT("b", "x")}, map[string]string{"b": "x"}},
		"other kind with the name":    {nil, []hive.SignInAccount{chatGPT("a", "x"), {Account: "b", Kind: "claude", CredentialRef: "x"}}, map[string]string{}},
		"served, then of other kind":  {map[string]string{"a": "a"}, []hive.SignInAccount{{Account: "a", Kind: "claude", CredentialRef: "a"}}, map[string]string{}},
		"returned without its folder": {map[string]string{"a": ""}, []hive.SignInAccount{chatGPT("a", "a")}, map[string]string{"a": "a"}},
	} {
		if next, _ := assignFolders(tc.current, tc.listed); !maps.Equal(next, tc.want) {
			t.Errorf("%s: %v, want %v", name, next, tc.want)
		}
	}
}

func TestMultiModels(t *testing.T) {
	h := newMultiHarness(t)
	refused := true
	h.pushErr = func(account string) error { // called under h.mu
		if account == "one" && refused {
			return errors.New("HTTP 403")
		}
		return nil
	}
	pushes := func(account string) (n int) {
		h.mu.Lock()
		defer h.mu.Unlock()
		for _, p := range h.pushed {
			if strings.HasPrefix(p, account+"=acc-") {
				n++
			}
		}
		return n
	}
	h.answer(nil, chatGPT("one", "one"), chatGPT("two", "two"))
	h.start()
	h.rounds()
	if pushes("one")+pushes("two") != 0 {
		t.Fatal("models read without a sign-in")
	}
	h.signIn("one", "one", "c1")
	h.signIn("two", "two", "c2")
	h.until("both pushes", func() bool { return pushes("one") == 1 && pushes("two") == 1 })
	h.until("the refusal in the log", func() bool { return strings.Contains(h.log(), "account one: cannot send the model list") })
	h.rounds()
	if pushes("one") != 1 || h.token("one") != "acc-c1-0" || h.hive("one").lastState().State != hive.SignInConnected {
		t.Error("the refusal was repeated at once or touched the sign-in")
	}
	h.advance(time.Minute)
	h.until("the first retry", func() bool { return pushes("one") == 2 })
	h.rounds()
	h.mu.Lock()
	refused = false
	h.mu.Unlock()
	h.advance(time.Minute) // the wait has doubled
	h.rounds()
	if pushes("one") != 2 {
		t.Error("no backoff")
	}
	h.advance(time.Minute)
	h.until("the second retry", func() bool { return pushes("one") == 3 })
	if n := strings.Count(h.log(), "cannot send the model list"); n != 1 {
		t.Errorf("logged %d times", n)
	}
	h.rounds()
	if pushes("two") != 1 {
		t.Error("pushed more than once a day")
	}
	h.advance(24 * time.Hour)
	h.until("the next day", func() bool { return pushes("one") == 4 && pushes("two") == 2 })
}

func TestMultiConfigChecks(t *testing.T) {
	h := newMultiHarness(t)
	base := filepath.Dir(h.state)
	if err := os.Mkdir(filepath.Join(base, "real"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(base, "real"), filepath.Join(base, "link")); err != nil {
		t.Fatal(err)
	}
	for name, dirs := range map[string][2]string{
		"no share":       {"", h.state},
		"no state":       {h.share, ""},
		"same":           {h.state, h.state},
		"share in state": {filepath.Join(h.state, "share"), h.state},
		"state in share": {h.share, filepath.Join(h.share, "state")},
		"same by a link": {filepath.Join(base, "link"), filepath.Join(base, "real")},
	} {
		cfg := h.config()
		cfg.ShareDir, cfg.StateDir = dirs[0], dirs[1]
		if m, err := NewMulti(cfg); err == nil {
			m.close()
			t.Errorf("%s: accepted", name)
		}
	}
	h.start()
	if _, err := NewMulti(h.config()); err == nil || !strings.Contains(err.Error(), "another keeper") {
		t.Errorf("second keeper: %v", err)
	}
}

// oldState makes the state directory of the single-account mode, with a
// sign-in for "main", and returns its host ID and the open request.
func (h *multiHarness) oldState(signedIn bool) (string, *pendingRequest) {
	h.t.Helper()
	ha := h.hive("main")
	cfg := h.config()
	k, err := NewKeeper(KeeperConfig{
		Account: "main", OutputPath: filepath.Join(h.share, "main", "access-token"), StateDir: h.state, Hive: ha,
		TokenURL: cfg.TokenURL, HTTPClient: cfg.HTTPClient, Now: cfg.Now, Logf: cfg.Logf,
	})
	if err != nil {
		h.t.Fatal(err)
	}
	defer k.Close()
	k.Step(context.Background())
	if signedIn {
		h.deliver("main", *ha.current(), "c1")
		k.Step(context.Background())
		if h.token("main") != "acc-c1-0" {
			h.t.Fatal("no sign-in")
		}
	}
	return k.HostID(), k.request
}

func TestMultiTakesOverTheSingleAccountState(t *testing.T) {
	for name, crash := range map[string]func(t *testing.T, h *multiHarness){
		"whole": func(*testing.T, *multiHarness) {},
		"stopped after creating the directory": func(t *testing.T, h *multiHarness) {
			if err := os.MkdirAll(filepath.Dir(h.signInFile("main")), 0o700); err != nil {
				t.Fatal(err)
			}
		},
		"stopped after moving the request": func(t *testing.T, h *multiHarness) {
			dir := filepath.Dir(h.signInFile("main"))
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(filepath.Join(h.state, requestFile), filepath.Join(dir, requestFile)); err != nil {
				t.Fatal(err)
			}
		},
		"stopped after moving both": func(t *testing.T, h *multiHarness) {
			if err := os.Mkdir(filepath.Join(h.state, accountsDir), 0o700); err != nil {
				t.Fatal(err)
			}
			if _, err := migrate(h.state, hostOf(t, h), func(string, ...any) {}); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newMultiHarness(t)
			hostID, req := h.oldState(true)
			crash(t, h)
			h.answer(nil, chatGPT("main", "main"), chatGPT("two", "two"))
			m := h.start()
			if m.HostID() != hostID {
				t.Errorf("host ID %s, want %s", m.HostID(), hostID)
			}
			h.signIn("two", "two", "c2")
			h.untilToken("main", "acc-c1-0")
			if r := h.hive("main").current(); r == nil || r.RequestID != req.RequestID {
				t.Errorf("open request replaced: %+v", r)
			}
			for _, f := range []string{signInFile, requestFile} {
				if exists(filepath.Join(h.state, f)) {
					t.Errorf("%s is still in the old place", f)
				}
			}
			h.advance(56 * time.Minute)
			h.untilToken("main", "acc-c1-1")
		})
	}
}

func hostOf(t *testing.T, h *multiHarness) string {
	id, created, err := loadHostID(h.state)
	if err != nil || created {
		t.Fatalf("host ID: created %v, %v", created, err)
	}
	return id
}

// The single-account mode was used again after a migration: there are two
// sign-ins, and none is lost, wherever the keeper stops.
func TestMigrationWithTwoSignIns(t *testing.T) {
	for _, newerAtRoot := range []bool{true, false} {
		for _, crashed := range []bool{false, true} {
			h := newMultiHarness(t)
			h.oldState(true)
			host := hostOf(t, h)
			target := h.signInFile("main")
			var s signIn
			if _, err := loadJSON(filepath.Join(h.state, signInFile), &s); err != nil {
				t.Fatal(err)
			}
			s.RefreshToken = "refresh-acc-c1-other"
			s.ExpiresAt = s.ExpiresAt.Add(map[bool]time.Duration{true: -time.Minute, false: time.Minute}[newerAtRoot])
			if err := saveJSON(target, s); err != nil {
				t.Fatal(err)
			}
			if crashed && newerAtRoot { // between its two renames
				if err := os.Rename(target, target+".old-1"); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := migrate(h.state, host, func(string, ...any) {}); err != nil {
				t.Fatal(err)
			}
			var used, kept signIn
			_, err1 := loadJSON(target, &used)
			_, err2 := loadJSON(target+".old-1", &kept)
			want, other := "refresh-acc-c1-0", "refresh-acc-c1-other"
			if !newerAtRoot {
				want, other = other, want
			}
			if err1 != nil || err2 != nil || used.RefreshToken != want || kept.RefreshToken != other {
				t.Errorf("newer at root %v, crashed %v: used %q, kept %q, %v, %v", newerAtRoot, crashed, used.RefreshToken, kept.RefreshToken, err1, err2)
			}
		}
	}
}

// An open request without a sign-in does not name its account: the delivery
// that it opens does.
func TestMigrationOfAnOpenRequest(t *testing.T) {
	h := newMultiHarness(t)
	h.oldState(false)
	h.deliver("main", *h.hive("main").current(), "c1") // waits in Hive
	h.answer(nil, chatGPT("other", "other"), chatGPT("main", "main"))
	h.start()
	h.untilToken("main", "acc-c1-0")
	h.until("the request is gone", func() bool { return !exists(filepath.Join(h.state, requestFile)) })

	// Nobody used it: it goes when it has expired.
	h = newMultiHarness(t)
	h.oldState(false)
	h.start()
	h.rounds()
	if !exists(filepath.Join(h.state, requestFile)) {
		t.Error("dropped an open request")
	}
	h.advance(25 * time.Hour)
	h.until("the expired request is gone", func() bool { return !exists(filepath.Join(h.state, requestFile)) })
}

func TestMigrationKeepsAnUnreadableSignIn(t *testing.T) {
	h := newMultiHarness(t)
	h.oldState(true)
	path := filepath.Join(h.state, signInFile)
	if err := os.WriteFile(path, []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	if m, err := NewMulti(h.config()); err == nil {
		m.close()
		t.Error("started")
	}
	if data, _ := os.ReadFile(path); string(data) != "{broken" {
		t.Error("the file was changed")
	}
}

// One account whose saved sign-in cannot be read does not stop the others.
func TestMultiUnreadableSignInOfOneAccount(t *testing.T) {
	h := newMultiHarness(t)
	h.answer(nil, chatGPT("one", "one"), chatGPT("two", "two"))
	h.start()
	h.signIn("one", "one", "c1")
	h.signIn("two", "two", "c2")
	h.stop()
	good, _ := os.ReadFile(h.signInFile("one"))
	if err := os.WriteFile(h.signInFile("one"), []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	h.start()
	h.rounds()
	if data, _ := os.ReadFile(h.signInFile("one")); string(data) != "{broken" || h.token("two") != "acc-c2-0" {
		t.Errorf("file %q, other token %q", data, h.token("two"))
	}
	if n := strings.Count(h.log(), "account one: cannot serve it"); n != 1 {
		t.Errorf("logged %d times", n)
	}
	if err := os.WriteFile(h.signInFile("one"), good, 0o600); err != nil {
		t.Fatal(err)
	}
	h.untilToken("one", "acc-c1-0")
}

// The share also holds the sign-ins of other programs.
func TestMultiLeavesFoldersOfOthersAlone(t *testing.T) {
	h := newMultiHarness(t)
	write := func(path, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	claude := filepath.Join(h.share, "claude", ".credentials.json")
	both := filepath.Join(h.share, "gemini", "antigravity-oauth-token")
	write(claude, "claude sign-in")
	write(both, "gemini sign-in")
	write(filepath.Join(h.share, "gemini", "access-token"), "not ours")
	elsewhere := filepath.Join(filepath.Dir(h.share), "elsewhere")
	write(filepath.Join(elsewhere, "access-token"), "not ours either")
	if err := os.Symlink(elsewhere, filepath.Join(h.share, "link")); err != nil {
		t.Fatal(err)
	}
	unchanged := func(when string) {
		t.Helper()
		for path, want := range map[string]string{
			claude: "claude sign-in", both: "gemini sign-in",
			filepath.Join(h.share, "gemini", "access-token"): "not ours",
			filepath.Join(elsewhere, "access-token"):         "not ours either",
		} {
			if data, err := os.ReadFile(path); err != nil || string(data) != want {
				t.Errorf("%s: %s: %q %v", when, path, data, err)
			}
		}
		for dir, want := range map[string]int{filepath.Join(h.share, "claude"): 1, filepath.Join(h.share, "gemini"): 2, elsewhere: 1} {
			if entries, _ := os.ReadDir(dir); len(entries) != want {
				t.Errorf("%s: %s holds %v", when, dir, entries)
			}
		}
	}

	all := []hive.SignInAccount{chatGPT("good", "good"), chatGPT("claude", "claude"), chatGPT("gemini", "gemini"), chatGPT("link", "link")}
	h.answer(nil, all...)
	h.start()
	h.signIn("good", "good", "c1")
	h.rounds()
	for _, account := range []string{"claude", "gemini", "link"} {
		if h.hive(account).current() != nil {
			t.Errorf("a sign-in was opened for %s", account)
		}
		if n := strings.Count(h.log(), "account "+account+": not served"); n != 1 {
			t.Errorf("%s logged %d times:\n%s", account, n, h.log())
		}
	}
	unchanged("while listed")
	h.stop()
	h.start()
	h.rounds()
	unchanged("after a restart")
	h.answer(nil, all[0])
	h.rounds()
	h.advance(2 * time.Hour)
	h.rounds()
	unchanged("after the accounts are gone")

	// Once the folder is free, the account is served without a restart.
	h.answer(nil, all...)
	if err := os.RemoveAll(filepath.Dir(claude)); err != nil {
		t.Fatal(err)
	}
	h.until("a request for claude", func() bool { return h.hive("claude").current() != nil })
	h.deliver("claude", *h.hive("claude").current(), "c2")
	h.untilToken("claude", "acc-c2-1") // the delivered token has expired by now
}

// The folder of the single-account mode holds only its access token.
func TestMultiTakesOverATokenFolder(t *testing.T) {
	h := newMultiHarness(t)
	dir := filepath.Join(h.share, "one")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "access-token"), []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	h.answer(nil, chatGPT("one", "one"))
	h.start()
	h.signIn("one", "one", "c1")
}

// A link that takes the place of a folder in use is not followed.
func TestMultiFolderReplacedByALink(t *testing.T) {
	h := newMultiHarness(t)
	h.answer(nil, chatGPT("one", "one"))
	h.start()
	h.signIn("one", "one", "c1")
	elsewhere := filepath.Join(filepath.Dir(h.share), "elsewhere")
	if err := os.Mkdir(elsewhere, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(elsewhere, "access-token"), []byte("not ours"), 0o600); err != nil {
		t.Fatal(err)
	}
	h.stop()
	if err := os.RemoveAll(filepath.Join(h.share, "one")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(elsewhere, filepath.Join(h.share, "one")); err != nil {
		t.Fatal(err)
	}
	h.start()
	h.rounds()
	h.answer(nil)
	h.rounds()
	if data, _ := os.ReadFile(filepath.Join(elsewhere, "access-token")); string(data) != "not ours" {
		t.Errorf("followed the link: %q", data)
	}
}
