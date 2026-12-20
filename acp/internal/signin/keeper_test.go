// SPDX-License-Identifier: Apache-2.0

package signin

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"filippo.io/age"
)

const (
	goodCreds   = `{"claudeAiOauth":{"accessToken":"AT-secret","refreshToken":"RT-secret","expiresAt":99999999999999}}`
	secretLink  = "SECRETLINKPART"
	goodCode    = "good-code-SECRET"
	claudeLogin = `echo "Open https://claude.ai/oauth/x?s=` + secretLink + `"
echo "Paste code here if prompted >"
read ans
[ "$ans" = "` + goodCode + `" ] || exit 1
mkdir -p "$CLAUDE_CONFIG_DIR"
printf '%s' '` + goodCreds + `' > "$CLAUDE_CONFIG_DIR/.credentials.json"
`
	agyLogin = `echo "Go to https://accounts.google.com/o/oauth2/auth?s=` + secretLink + ` and paste the code"
read ans
[ "$ans" = "` + goodCode + `" ] || exit 1
mkdir -p "$HOME/.gemini/antigravity-cli"
printf 'agy-token-SECRET' > "$HOME/.gemini/antigravity-cli/antigravity-oauth-token"
`
)

func script(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "prog")
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

type report struct {
	Account string
	State
}

type fakeHive struct {
	mu       sync.Mutex
	accounts []Account
	requests map[string]*Request
	sealed   map[string]*Sealed
	reports  []report
	listErr  error
	// putRequestLost: the first n requests are stored, but the answer is lost.
	putRequestLost int
	putRequests    int
	// conflict: status that PutRequest / PutState answer with (409).
	conflictRequest  bool
	conflictFailed   bool
	conflictOnStart  map[string]bool // PutState with StartID != "" answers 409
	removeStartOnPut bool
	// putStateErr, if set, decides the error of a PutState call.
	putStateErr   func(s State) error
	putStateCalls int
}

func newHive(a ...Account) *fakeHive {
	return &fakeHive{accounts: a, requests: map[string]*Request{}, sealed: map[string]*Sealed{}}
}

func (h *fakeHive) SignIns(context.Context) ([]Account, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.listErr != nil {
		return nil, h.listErr
	}
	return append([]Account(nil), h.accounts...), nil
}

func (h *fakeHive) PutRequest(_ context.Context, account string, r Request) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.conflictRequest {
		return &StatusError{Op: "put sign-in/request", Status: 409}
	}
	h.putRequests++
	cp := r
	h.requests[account] = &cp
	for i := range h.accounts {
		if h.accounts[i].Account == account {
			h.accounts[i].StartID = "" // opening the request uses up the start
		}
	}
	if h.putRequestLost > 0 {
		h.putRequestLost--
		return errors.New("hive put sign-in/request: the request failed")
	}
	return nil
}

func (h *fakeHive) GetSealed(_ context.Context, account string) (Sealed, bool, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if s := h.sealed[account]; s != nil {
		return *s, true, nil
	}
	return Sealed{}, false, nil
}

func (h *fakeHive) PutState(_ context.Context, account string, s State) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.putStateCalls++
	if h.putStateErr != nil {
		if err := h.putStateErr(s); err != nil {
			return err
		}
	}
	if s.StartID != "" && (h.conflictOnStart[s.State] || h.conflictOnStart["*"]) {
		return &StatusError{Op: "put sign-in/state", Status: 409}
	}
	h.reports = append(h.reports, report{account, s})
	return nil
}

func (h *fakeHive) start(account, id string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for i := range h.accounts {
		if h.accounts[i].Account == account {
			h.accounts[i].StartID = id
		}
	}
}

func (h *fakeHive) request(account string) *Request {
	h.mu.Lock()
	defer h.mu.Unlock()
	if r := h.requests[account]; r != nil {
		cp := *r
		return &cp
	}
	return nil
}

func (h *fakeHive) reportsFor(account string) []State {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []State
	for _, r := range h.reports {
		if r.Account == account {
			out = append(out, r.State)
		}
	}
	return out
}

// answer is the user's side: it seals the answer for the open request.
func (h *fakeHive) answer(t *testing.T, account, text string) {
	t.Helper()
	var r *Request
	waitFor(t, func() bool { r = h.request(account); return r != nil })
	h.deliver(t, account, r, r.RequestID, r.AccountID, r.HostID, text)
}

func (h *fakeHive) deliver(t *testing.T, account string, r *Request, requestID, accountID, hostID, text string) {
	t.Helper()
	rcpt, err := age.ParseX25519Recipient(r.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(map[string]any{"version": 1, "kind": "login-answer", "request_id": requestID, "account_id": accountID, "host_id": hostID, "answer": text})
	var buf bytes.Buffer
	w, err := age.Encrypt(&buf, rcpt)
	if err != nil {
		t.Fatal(err)
	}
	w.Write(body)
	w.Close()
	h.mu.Lock()
	h.sealed[account] = &Sealed{RequestID: requestID, Sealed: base64.StdEncoding.EncodeToString(buf.Bytes())}
	h.mu.Unlock()
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("timed out waiting")
}

type env struct {
	t      *testing.T
	hive   *fakeHive
	k      *Keeper
	share  string
	state  string
	cancel context.CancelFunc
	done   chan struct{}
	mu     sync.Mutex
	logs   []string
}

func (e *env) logText() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return strings.Join(e.logs, "\n")
}

func newEnv(t *testing.T, h *fakeHive, mod func(*Config)) *env {
	t.Helper()
	e := &env{t: t, hive: h, share: filepath.Join(t.TempDir(), "share"), state: filepath.Join(t.TempDir(), "state")}
	cfg := Config{
		API: h, ShareDir: e.share, StateDir: e.state,
		ClaudeBin: script(t, claudeLogin), AgyBin: script(t, agyLogin),
		PollInterval: 20 * time.Millisecond, RenewInterval: 40 * time.Millisecond, RetryDelay: 5 * time.Millisecond,
		LinkTimeout: 5 * time.Second, ResultTimeout: 5 * time.Second,
		Logf: func(f string, a ...any) {
			e.mu.Lock()
			e.logs = append(e.logs, fmt.Sprintf(f, a...))
			e.mu.Unlock()
		},
	}
	if mod != nil {
		mod(&cfg)
	}
	k, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	e.k = k
	return e
}

func (e *env) run() {
	ctx, cancel := context.WithCancel(context.Background())
	e.cancel, e.done = cancel, make(chan struct{})
	go func() { defer close(e.done); e.k.Run(ctx) }()
	e.t.Cleanup(e.stop)
}

func (e *env) stop() {
	if e.cancel != nil {
		e.cancel()
		<-e.done
		e.cancel = nil
	}
}

func (e *env) tempEmpty() {
	e.t.Helper()
	es, _ := os.ReadDir(e.k.tempDir())
	if len(es) != 0 {
		e.t.Fatalf("temporary homes left: %d", len(es))
	}
}

func (e *env) read(rel string) string {
	b, err := os.ReadFile(filepath.Join(e.share, rel))
	if err != nil {
		return ""
	}
	return string(b)
}

func lastState(h *fakeHive, account string) State {
	r := h.reportsFor(account)
	if len(r) == 0 {
		return State{}
	}
	return r[len(r)-1]
}

func claudeAcct(name, id string) Account {
	return Account{Account: name, Kind: KindClaude, CredentialRef: name, StartID: id}
}
func agyAcct(name, id string) Account {
	return Account{Account: name, Kind: KindAntigravity, CredentialRef: name, StartID: id}
}

// assertNoSecrets checks that nothing sensitive is in the logs or the reports.
func assertNoSecrets(t *testing.T, e *env) {
	t.Helper()
	all := e.logText()
	e.hive.mu.Lock()
	for _, r := range e.hive.reports {
		b, _ := json.Marshal(r)
		all += string(b)
	}
	e.hive.mu.Unlock()
	for _, s := range []string{secretLink, goodCode, "AT-secret", "RT-secret", "agy-token-SECRET", "AGE-SECRET-KEY"} {
		if strings.Contains(all, s) {
			t.Fatalf("secret %q in a log or report", s)
		}
	}
}

func TestClaudeRoundTrip(t *testing.T) {
	h := newHive(claudeAcct("alice", ""))
	e := newEnv(t, h, nil)
	e.run()
	h.start("alice", "s1")
	h.answer(t, "alice", goodCode)
	waitFor(t, func() bool { return lastState(h, "alice").State == StateConnected })

	req := h.request("alice")
	if req.StartID != "s1" || !req.NeedsInput || !strings.Contains(req.URL, "claude.ai") || req.HostID != e.k.HostID() {
		t.Fatalf("request %+v", req)
	}
	if exp, err := time.Parse(time.RFC3339, req.ExpiresAt); err != nil || time.Until(exp) < 14*time.Minute || time.Until(exp) > 16*time.Minute {
		t.Fatalf("expires_at %s", req.ExpiresAt)
	}
	st := lastState(h, "alice")
	if !st.Connected || st.StartID != "s1" {
		t.Fatalf("state %+v", st)
	}
	pub := e.read("alice/.credentials.json")
	if !strings.Contains(pub, "AT-secret") || strings.Contains(pub, "RT-secret") || strings.Contains(pub, "refreshToken") {
		t.Fatalf("published %q", pub)
	}
	if b, _ := os.ReadFile(e.k.privateFile(e.k.accts["alice"])); !strings.Contains(string(b), "RT-secret") {
		t.Fatal("private copy lacks the refresh token")
	}
	if info, _ := os.Stat(filepath.Join(e.share, "alice", ".credentials.json")); info.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", info.Mode())
	}
	if info, _ := os.Stat(filepath.Join(e.share, "alice")); info.Mode().Perm() != 0o700 {
		t.Fatalf("dir mode %v", info.Mode())
	}
	e.stop()
	e.tempEmpty()
	assertNoSecrets(t, e)
}

func TestAntigravityRoundTripWholeFile(t *testing.T) {
	h := newHive(agyAcct("gina", ""))
	e := newEnv(t, h, func(c *Config) { c.OutputMode = 0o640 })
	e.run()
	h.start("gina", "g1")
	h.answer(t, "gina", goodCode)
	waitFor(t, func() bool { return lastState(h, "gina").State == StateConnected })
	if got := e.read("gina/antigravity-oauth-token"); got != "agy-token-SECRET" {
		t.Fatalf("published %q", got)
	}
	if info, _ := os.Stat(filepath.Join(e.share, "gina")); info.Mode().Perm() != 0o750 {
		t.Fatalf("dir mode %v", info.Mode())
	}
	e.stop()
	e.tempEmpty()
	assertNoSecrets(t, e)
}

func TestTwoAccountsAtOnce(t *testing.T) {
	h := newHive(claudeAcct("alice", ""), agyAcct("gina", ""))
	e := newEnv(t, h, nil)
	e.run()
	h.start("alice", "s1")
	h.start("gina", "g1")
	h.answer(t, "gina", goodCode)
	h.answer(t, "alice", goodCode)
	waitFor(t, func() bool {
		return lastState(h, "alice").State == StateConnected && lastState(h, "gina").State == StateConnected
	})
	if e.read("alice/.credentials.json") == "" || e.read("gina/antigravity-oauth-token") == "" {
		t.Fatal("a folder is empty")
	}
}

func TestSecondStartStopsTheRunningOne(t *testing.T) {
	dir := t.TempDir()
	prog := script(t, `echo run >> `+dir+`/runs
echo "Open https://claude.ai/oauth/x?s=`+secretLink+`"
echo "Paste code here if prompted >"
read ans
[ "$ans" = "`+goodCode+`" ] || exit 1
mkdir -p "$CLAUDE_CONFIG_DIR"
printf '%s' '`+goodCreds+`' > "$CLAUDE_CONFIG_DIR/.credentials.json"
`)
	h := newHive(claudeAcct("alice", ""))
	e := newEnv(t, h, func(c *Config) { c.ClaudeBin = prog })
	e.run()
	h.start("alice", "s1")
	waitFor(t, func() bool { r := h.request("alice"); return r != nil && r.StartID == "s1" })
	first := h.request("alice")
	h.start("alice", "s2")
	waitFor(t, func() bool { r := h.request("alice"); return r != nil && r.StartID == "s2" })
	if h.request("alice").RequestID == first.RequestID {
		t.Fatal("the request ID was not renewed")
	}
	if b, _ := os.ReadFile(dir + "/runs"); strings.Count(string(b), "run") != 2 {
		t.Fatalf("runs: %q", b)
	}
	// An answer to the first request is ignored.
	h.deliver(t, "alice", first, first.RequestID, "alice", first.HostID, goodCode)
	time.Sleep(150 * time.Millisecond)
	if lastState(h, "alice").State == StateConnected {
		t.Fatal("the old request's answer was used")
	}
	h.answer(t, "alice", goodCode)
	waitFor(t, func() bool { return lastState(h, "alice").State == StateConnected })
	if got := lastState(h, "alice").StartID; got != "s2" {
		t.Fatalf("start_id %q", got)
	}
	e.stop()
	e.tempEmpty()
}

func TestRequestLostIsSentAgainUnchanged(t *testing.T) {
	h := newHive(claudeAcct("alice", ""))
	h.putRequestLost = 2
	e := newEnv(t, h, nil)
	e.run()
	h.start("alice", "s1")
	h.answer(t, "alice", goodCode)
	waitFor(t, func() bool { return lastState(h, "alice").State == StateConnected })
	h.mu.Lock()
	n := h.putRequests
	h.mu.Unlock()
	if n != 3 {
		t.Fatalf("requests sent: %d", n)
	}
}

func TestConflictOnRequestStopsTheProgram(t *testing.T) {
	dir := t.TempDir()
	prog := script(t, `echo $$ > `+dir+`/pid
echo "Open https://claude.ai/oauth/x?s=a"
sleep 30
`)
	h := newHive(claudeAcct("alice", ""))
	h.conflictRequest = true
	e := newEnv(t, h, func(c *Config) { c.ClaudeBin = prog })
	e.run()
	h.start("alice", "s1")
	waitFor(t, func() bool { _, err := os.Stat(dir + "/pid"); return err == nil })
	waitFor(t, func() bool {
		es, _ := os.ReadDir(e.k.tempDir())
		return len(es) == 0
	})
	if len(h.reportsFor("alice")) != 0 {
		t.Fatal("a dropped sign-in was reported")
	}
}

func TestConflictOnFailedIsDropped(t *testing.T) {
	h := newHive(claudeAcct("alice", ""))
	h.conflictOnStart = map[string]bool{StateFailed: true}
	e := newEnv(t, h, func(c *Config) { c.ClaudeBin = script(t, "exit 1\n") })
	e.run()
	h.start("alice", "s1")
	time.Sleep(300 * time.Millisecond)
	if n := len(h.reportsFor("alice")); n != 0 {
		t.Fatalf("reports: %d", n)
	}
	if _, err := os.Stat(e.k.marker("alice")); err == nil {
		t.Fatal("marker left")
	}
}

func TestConflictOnConnectedReportsRealStateWithoutStart(t *testing.T) {
	h := newHive(claudeAcct("alice", ""))
	h.conflictOnStart = map[string]bool{StateConnected: true}
	e := newEnv(t, h, nil)
	e.run()
	h.start("alice", "s1")
	h.answer(t, "alice", goodCode)
	waitFor(t, func() bool { return len(h.reportsFor("alice")) > 0 })
	st := lastState(h, "alice")
	if st.State != StateConnected || !st.Connected || st.StartID != "" {
		t.Fatalf("state %+v", st)
	}
	if e.read("alice/.credentials.json") == "" {
		t.Fatal("not stored")
	}
}

func TestFailureBeforeLinkIsReportedOnceAndNotRunAgain(t *testing.T) {
	dir := t.TempDir()
	prog := script(t, "echo run >> "+dir+"/runs\necho 'broken: "+secretLink+"'\nexit 1\n")
	h := newHive(claudeAcct("alice", "")) // Hive still lists the start
	e := newEnv(t, h, func(c *Config) { c.ClaudeBin = prog })
	e.run()
	h.start("alice", "s1")
	waitFor(t, func() bool { return len(h.reportsFor("alice")) > 0 })
	h.start("alice", "s1") // the list keeps showing it
	time.Sleep(300 * time.Millisecond)
	r := h.reportsFor("alice")
	if len(r) != 1 || r[0].State != StateFailed || r[0].StartID != "s1" || r[0].Reason == "" {
		t.Fatalf("reports %+v", r)
	}
	if b, _ := os.ReadFile(dir + "/runs"); strings.Count(string(b), "run") != 1 {
		t.Fatalf("runs: %q", b)
	}
	assertNoSecrets(t, e)
}

func TestWrongAnswerOnConnectedAccountLeavesItWorking(t *testing.T) {
	h := newHive(claudeAcct("alice", ""))
	h.accounts[0].Connected = true
	e := newEnv(t, h, nil)
	// An earlier sign-in that the keeper wrote.
	os.WriteFile(filepath.Join(e.k.dir, accountsFile), []byte(`{"alice":{"kind":"claude-acp","credential_ref":"alice","owned":true}}`), 0o600)
	old := `{"claudeAiOauth":{"accessToken":"OLD-AT","refreshToken":"OLD-RT","expiresAt":99999999999999}}`
	if err := os.MkdirAll(e.k.claudeDir("alice"), 0o700); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(e.k.claudeDir("alice"), ".credentials.json"), []byte(old), 0o600)
	os.MkdirAll(filepath.Join(e.share, "alice"), 0o700)
	os.WriteFile(filepath.Join(e.share, "alice", ".credentials.json"), []byte("PUBLISHED-OLD"), 0o600)
	e.run()
	h.start("alice", "s1")
	h.answer(t, "alice", "wrong-code")
	waitFor(t, func() bool { return lastState(h, "alice").State == StateFailed })
	st := lastState(h, "alice")
	if !st.Connected || st.StartID != "s1" {
		t.Fatalf("state %+v", st)
	}
	// The renewal keeps publishing the old sign-in; the new attempt changed nothing.
	waitFor(t, func() bool { return strings.Contains(e.read("alice/.credentials.json"), "OLD-AT") })
	if got := e.read("alice/.credentials.json"); strings.Contains(got, "AT-secret") || strings.Contains(got, "OLD-RT") {
		t.Fatalf("published %q", got)
	}
	if b, _ := os.ReadFile(filepath.Join(e.k.claudeDir("alice"), ".credentials.json")); string(b) != old {
		t.Fatal("the private sign-in was replaced")
	}
	assertNoSecrets(t, e)
}

func TestForeignFolderStaysUntilNewSignIn(t *testing.T) {
	h := newHive(claudeAcct("alice", ""))
	e := newEnv(t, h, nil)
	os.MkdirAll(filepath.Join(e.share, "alice"), 0o755)
	os.WriteFile(filepath.Join(e.share, "alice", ".credentials.json"), []byte("FOREIGN"), 0o600)
	e.run()
	time.Sleep(200 * time.Millisecond)
	if e.read("alice/.credentials.json") != "FOREIGN" {
		t.Fatal("foreign sign-in touched")
	}
	h.start("alice", "s1")
	h.answer(t, "alice", goodCode)
	waitFor(t, func() bool { return lastState(h, "alice").State == StateConnected })
	if !strings.Contains(e.read("alice/.credentials.json"), "AT-secret") {
		t.Fatal("not replaced after success")
	}
}

func TestRenewalAndNewSignInDoNotOverlap(t *testing.T) {
	h := newHive(claudeAcct("alice", ""))
	soon := fmt.Sprintf(`{"claudeAiOauth":{"accessToken":"OLD-AT","refreshToken":"OLD-RT","expiresAt":%d}}`, time.Now().Add(time.Minute).UnixMilli())
	started, release := make(chan struct{}, 1), make(chan struct{})
	e := newEnv(t, h, func(c *Config) {
		c.RefreshFunc = func(ctx context.Context, bin string, args []string, dir string) error {
			started <- struct{}{}
			<-release
			// The renewal of the old sign-in writes its result late.
			return os.WriteFile(filepath.Join(dir, ".credentials.json"), []byte(strings.Replace(soon, "OLD-AT", "RENEWED-AT", 1)), 0o600)
		}
	})
	os.MkdirAll(e.k.claudeDir("alice"), 0o700)
	os.WriteFile(filepath.Join(e.k.claudeDir("alice"), ".credentials.json"), []byte(soon), 0o600)
	e.run()
	<-started // a renewal is running
	h.start("alice", "s1")
	h.answer(t, "alice", goodCode)
	time.Sleep(400 * time.Millisecond) // the new sign-in has its result, and waits for the lock
	if lastState(h, "alice").State == StateConnected {
		t.Fatal("replaced while a renewal ran")
	}
	close(release)
	waitFor(t, func() bool { return lastState(h, "alice").State == StateConnected })
	time.Sleep(200 * time.Millisecond)
	b, _ := os.ReadFile(filepath.Join(e.k.claudeDir("alice"), ".credentials.json"))
	if !strings.Contains(string(b), "RT-secret") || strings.Contains(string(b), "RENEWED") {
		t.Fatalf("the new sign-in was overwritten: %s", b)
	}
	if !strings.Contains(e.read("alice/.credentials.json"), "AT-secret") {
		t.Fatal("published copy is not the new sign-in")
	}
}

func TestRestartInTheMiddle(t *testing.T) {
	h := newHive(claudeAcct("alice", ""))
	e := newEnv(t, h, nil)
	// What a killed keeper leaves: a marker, a temporary home, known accounts.
	e.k.writeMarker("alice", "s1", false)
	os.MkdirAll(filepath.Join(e.k.tempDir(), "adjutant-login-x", "tmp"), 0o700)
	os.WriteFile(filepath.Join(e.k.dir, accountsFile), []byte(`{"alice":{"kind":"claude-acp","credential_ref":"alice"}}`), 0o600)
	k2, err := New(Config{API: h, ShareDir: e.share, StateDir: e.state, Logf: e.k.cfg.Logf, PollInterval: 20 * time.Millisecond, RetryDelay: time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	e.k = k2
	e.tempEmpty()
	e.run()
	waitFor(t, func() bool { return len(h.reportsFor("alice")) > 0 })
	st := lastState(h, "alice")
	if st.State != StateFailed || st.StartID != "s1" || st.Reason != textRestarted {
		t.Fatalf("state %+v", st)
	}
	waitFor(t, func() bool { _, err := os.Stat(k2.marker("alice")); return err != nil })
}

func TestHiveUnreachableKeepsServingKnownAccounts(t *testing.T) {
	h := newHive()
	h.listErr = errors.New("hive get sign-ins: the request failed")
	e := newEnv(t, h, nil)
	os.WriteFile(filepath.Join(e.k.dir, accountsFile), []byte(`{"alice":{"kind":"claude-acp","credential_ref":"alice"}}`), 0o600)
	soon := fmt.Sprintf(`{"claudeAiOauth":{"accessToken":"AT","refreshToken":"RT","expiresAt":%d}}`, time.Now().Add(time.Hour).UnixMilli())
	os.MkdirAll(e.k.claudeDir("alice"), 0o700)
	os.WriteFile(filepath.Join(e.k.claudeDir("alice"), ".credentials.json"), []byte(soon), 0o600)
	e.run()
	waitFor(t, func() bool { return strings.Contains(e.read("alice/.credentials.json"), `"AT"`) })
	if _, ok := e.k.Accounts(KindClaude)["alice"]; !ok {
		t.Fatal("known account dropped")
	}
	waitFor(t, func() bool { return strings.Contains(e.logText(), "cannot read the accounts from Hive") })
}

func TestTooManyLoginsAreRejectedAtOnce(t *testing.T) {
	prog := script(t, "echo 'Open https://claude.ai/x'\nsleep 30\n")
	h := newHive(claudeAcct("a1", ""), claudeAcct("a2", ""), claudeAcct("a3", ""), claudeAcct("a4", ""))
	e := newEnv(t, h, func(c *Config) { c.ClaudeBin = prog })
	e.run()
	for _, n := range []string{"a1", "a2", "a3"} {
		h.start(n, "s-"+n)
	}
	waitFor(t, func() bool { return h.request("a3") != nil && h.request("a1") != nil && h.request("a2") != nil })
	h.start("a4", "s-a4")
	waitFor(t, func() bool { return len(h.reportsFor("a4")) > 0 })
	st := lastState(h, "a4")
	if st.State != StateFailed || st.Reason != textTooMany || st.StartID != "s-a4" {
		t.Fatalf("state %+v", st)
	}
	if h.request("a4") != nil {
		t.Fatal("queued")
	}
}

func TestOtherKindsAreSkippedAndLoggedOnce(t *testing.T) {
	h := newHive(Account{Account: "x", Kind: "chatgpt", CredentialRef: "x", StartID: "s"}, claudeAcct("alice", ""))
	e := newEnv(t, h, nil)
	e.run()
	time.Sleep(200 * time.Millisecond)
	if n := strings.Count(e.logText(), `kind "chatgpt"`); n != 1 {
		t.Fatalf("logged %d times", n)
	}
	if len(h.reportsFor("x")) != 0 || h.request("x") != nil {
		t.Fatal("a foreign kind was served")
	}
}

func TestWrongAnswerEnvelopeIsRefused(t *testing.T) {
	h := newHive(claudeAcct("alice", ""))
	e := newEnv(t, h, nil)
	e.run()
	h.start("alice", "s1")
	var r *Request
	waitFor(t, func() bool { r = h.request("alice"); return r != nil })
	h.deliver(t, "alice", r, r.RequestID, "bob", r.HostID, goodCode) // another account
	waitFor(t, func() bool { return lastState(h, "alice").State == StateFailed })
	if lastState(h, "alice").Reason != textAnswer {
		t.Fatalf("%+v", lastState(h, "alice"))
	}
	assertNoSecrets(t, e)
}
