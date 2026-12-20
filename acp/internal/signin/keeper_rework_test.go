// SPDX-License-Identifier: Apache-2.0

package signin

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Work-Fort/Adjutant/acp/internal/login"
)

func (h *fakeHive) setAccounts(a ...Account) {
	h.mu.Lock()
	h.accounts = a
	h.mu.Unlock()
}

func (h *fakeHive) calls() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.putStateCalls
}

func credsExpiring(access string, at time.Time) string {
	return fmt.Sprintf(`{"claudeAiOauth":{"accessToken":%q,"refreshToken":"RT","expiresAt":%d}}`, access, at.UnixMilli())
}

func netErr() error { return errors.New("hive put sign-in/state: the request failed") }

// A final report that Hive does not take is sent again on every poll.
func TestLostFinalReportIsSentAgain(t *testing.T) {
	h := newHive(claudeAcct("alice", ""))
	down := true
	h.putStateErr = func(State) error {
		if down {
			return netErr()
		}
		return nil
	}
	e := newEnv(t, h, nil)
	e.run()
	h.start("alice", "s1")
	h.answer(t, "alice", goodCode)
	waitFor(t, func() bool { return h.calls() >= 4 })
	h.mu.Lock()
	down = false
	h.mu.Unlock()
	waitFor(t, func() bool { return lastState(h, "alice").State == StateConnected })
	if st := lastState(h, "alice"); !st.Connected || st.StartID != "s1" {
		t.Fatalf("state %+v", st)
	}
	n := h.calls()
	time.Sleep(150 * time.Millisecond)
	if h.calls() != n {
		t.Fatal("a taken report is sent again")
	}
}

// ... also over a restart.
func TestLostFinalReportSurvivesARestart(t *testing.T) {
	h := newHive(claudeAcct("alice", ""))
	h.putStateErr = func(State) error { return netErr() }
	e := newEnv(t, h, nil)
	e.run()
	h.start("alice", "s1")
	h.answer(t, "alice", goodCode)
	waitFor(t, func() bool { return h.calls() >= 2 })
	e.stop()
	h.mu.Lock()
	h.putStateErr = nil
	h.mu.Unlock()
	k2, err := New(Config{API: h, ShareDir: e.share, StateDir: e.state, Logf: e.k.cfg.Logf, PollInterval: 20 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	e.k = k2
	e.run()
	waitFor(t, func() bool { return lastState(h, "alice").State == StateConnected })
	if st := lastState(h, "alice"); !st.Connected || st.StartID != "s1" {
		t.Fatalf("state %+v", st)
	}
}

// A restart after the sign-in was stored reports connected, not "restarted".
func TestRestartAfterStoredSignInReportsConnected(t *testing.T) {
	h := newHive(claudeAcct("alice", ""))
	e := newEnv(t, h, nil)
	e.k.writeMarker("alice", "s1", true)
	os.WriteFile(filepath.Join(e.k.dir, accountsFile), []byte(`{"alice":{"kind":"claude-acp","credential_ref":"alice"}}`), 0o600)
	e.run()
	waitFor(t, func() bool { return len(h.reportsFor("alice")) > 0 })
	st := h.reportsFor("alice")[0]
	if st.State != StateConnected || !st.Connected || st.StartID != "s1" || st.Reason != "" {
		t.Fatalf("state %+v", st)
	}
}

// The start that a restart interrupted is reported, and not run again.
func TestInterruptedStartIsNotRunAgain(t *testing.T) {
	dir := t.TempDir()
	prog := script(t, "echo run >> "+dir+"/runs\nexit 1\n")
	h := newHive(claudeAcct("alice", "s1")) // Hive still lists it
	e := newEnv(t, h, func(c *Config) { c.ClaudeBin = prog })
	e.k.writeMarker("alice", "s1", false)
	os.WriteFile(filepath.Join(e.k.dir, accountsFile), []byte(`{"alice":{"kind":"claude-acp","credential_ref":"alice"}}`), 0o600)
	e.run()
	waitFor(t, func() bool { return len(h.reportsFor("alice")) > 0 })
	time.Sleep(200 * time.Millisecond)
	if _, err := os.Stat(dir + "/runs"); err == nil {
		t.Fatal("the interrupted start ran again")
	}
	if r := h.reportsFor("alice"); len(r) != 1 || r[0].Reason != textRestarted {
		t.Fatalf("reports %+v", r)
	}
}

// A report that Hive refuses for good is given up.
func TestRefusedReportIsGivenUp(t *testing.T) {
	h := newHive(claudeAcct("alice", ""))
	h.putStateErr = func(State) error { return &StatusError{Op: "put sign-in/state", Status: 404} }
	e := newEnv(t, h, nil)
	e.k.writeMarker("alice", "s1", false)
	e.run()
	waitFor(t, func() bool { return h.calls() >= 1 })
	time.Sleep(300 * time.Millisecond)
	if h.calls() != 1 {
		t.Fatalf("calls: %d", h.calls())
	}
	if _, err := os.Stat(e.k.marker("alice")); err == nil {
		t.Fatal("marker left")
	}
}

// A kept sign-in whose token expired and cannot be renewed is not "connected".
func TestUnrenewableSignInIsReportedOnceAndRecovers(t *testing.T) {
	h := newHive(claudeAcct("alice", ""))
	h.accounts[0].Connected = true
	fail := true
	e := newEnv(t, h, func(c *Config) {
		c.RefreshFunc = func(context.Context, string, []string, string) error {
			if fail {
				return errors.New("refresh failed with SECRETDETAIL")
			}
			return nil
		}
	})
	os.WriteFile(filepath.Join(e.k.dir, accountsFile), []byte(`{"alice":{"kind":"claude-acp","credential_ref":"alice","owned":true}}`), 0o600)
	os.MkdirAll(e.k.claudeDir("alice"), 0o700)
	priv := filepath.Join(e.k.claudeDir("alice"), ".credentials.json")
	os.WriteFile(priv, []byte(credsExpiring("OLD-AT", time.Now().Add(-time.Hour))), 0o600)
	e.run()
	waitFor(t, func() bool { return len(h.reportsFor("alice")) > 0 })
	time.Sleep(300 * time.Millisecond) // many tries, one report
	r := h.reportsFor("alice")
	if len(r) != 1 || r[0].State != StateFailed || r[0].Connected || r[0].StartID != "" || r[0].Reason != textRenew {
		t.Fatalf("reports %+v", r)
	}
	if e.k.connectedNow(e.k.accts["alice"]) {
		t.Fatal("connectedNow is true for an expired sign-in")
	}
	os.WriteFile(priv, []byte(credsExpiring("NEW-AT", time.Now().Add(time.Hour))), 0o600)
	waitFor(t, func() bool { return lastState(h, "alice").State == StateConnected })
	if st := lastState(h, "alice"); !st.Connected || st.StartID != "" {
		t.Fatalf("state %+v", st)
	}
	assertNoSecretsText(t, e, "SECRETDETAIL")
}

func assertNoSecretsText(t *testing.T, e *env, s string) {
	t.Helper()
	all := e.logText()
	e.hive.mu.Lock()
	for _, r := range e.hive.reports {
		all += fmt.Sprintf("%+v", r)
	}
	e.hive.mu.Unlock()
	if strings.Contains(all, s) {
		t.Fatalf("%q in a log or report", s)
	}
}

func TestValidSignInReportsNothing(t *testing.T) {
	h := newHive(claudeAcct("alice", ""))
	h.accounts[0].Connected = true
	e := newEnv(t, h, nil)
	os.WriteFile(filepath.Join(e.k.dir, accountsFile), []byte(`{"alice":{"kind":"claude-acp","credential_ref":"alice","owned":true}}`), 0o600)
	os.MkdirAll(e.k.claudeDir("alice"), 0o700)
	os.WriteFile(filepath.Join(e.k.claudeDir("alice"), ".credentials.json"), []byte(credsExpiring("AT", time.Now().Add(time.Hour))), 0o600)
	e.run()
	waitFor(t, func() bool { return strings.Contains(e.read("alice/.credentials.json"), `"AT"`) })
	time.Sleep(200 * time.Millisecond)
	if n := len(h.reportsFor("alice")); n != 0 {
		t.Fatalf("reports: %d", n)
	}
}

// A changed credential_ref moves the published sign-in, for both kinds.
func TestChangedCredentialRefMovesTheSignIn(t *testing.T) {
	for _, tc := range []struct {
		acct         func(string, string) Account
		file, secret string
	}{
		{claudeAcct, ".credentials.json", "AT-secret"},
		{agyAcct, "antigravity-oauth-token", "agy-token-SECRET"},
	} {
		h := newHive(tc.acct("alice", ""))
		e := newEnv(t, h, nil)
		e.run()
		h.start("alice", "s1")
		h.answer(t, "alice", goodCode)
		waitFor(t, func() bool { return lastState(h, "alice").State == StateConnected })
		if !strings.Contains(e.read("alice/"+tc.file), tc.secret) {
			t.Fatal("not published")
		}
		moved := tc.acct("alice", "")
		moved.CredentialRef = "elsewhere"
		h.setAccounts(moved)
		waitFor(t, func() bool { return strings.Contains(e.read("elsewhere/"+tc.file), tc.secret) })
		waitFor(t, func() bool { _, err := os.Stat(filepath.Join(e.share, "alice", tc.file)); return err != nil })
		e.stop()
	}
}

// A running login of an account whose folder changed is stopped.
func TestChangedFolderStopsTheRunningLogin(t *testing.T) {
	prog := script(t, "echo 'Open https://claude.ai/x'\nsleep 30\n")
	h := newHive(claudeAcct("alice", ""))
	e := newEnv(t, h, func(c *Config) { c.ClaudeBin = prog })
	e.run()
	h.start("alice", "s1")
	waitFor(t, func() bool { return h.request("alice") != nil })
	moved := claudeAcct("alice", "")
	moved.CredentialRef = "elsewhere"
	h.setAccounts(moved)
	waitFor(t, func() bool {
		es, _ := os.ReadDir(e.k.tempDir())
		return len(es) == 0
	})
}

// A missing Antigravity file is published again from the private copy.
func TestAntigravityIsPublishedAgainWhenMissing(t *testing.T) {
	h := newHive(agyAcct("gina", ""))
	e := newEnv(t, h, nil)
	e.run()
	h.start("gina", "g1")
	h.answer(t, "gina", goodCode)
	waitFor(t, func() bool { return lastState(h, "gina").State == StateConnected })
	os.Remove(filepath.Join(e.share, "gina", "antigravity-oauth-token"))
	waitFor(t, func() bool { return e.read("gina/antigravity-oauth-token") == "agy-token-SECRET" })
	// At the start, too: restore from the private copy after a restart.
	e.stop()
	os.RemoveAll(filepath.Join(e.share, "gina"))
	k2, err := New(Config{API: h, ShareDir: e.share, StateDir: e.state, Logf: e.k.cfg.Logf, PollInterval: 20 * time.Millisecond, RenewInterval: 20 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	e.k = k2
	e.run()
	waitFor(t, func() bool { return e.read("gina/antigravity-oauth-token") == "agy-token-SECRET" })
}

// The renewal does not overwrite a sign-in that the keeper didn't write.
func TestRenewalLeavesForeignSignInAlone(t *testing.T) {
	h := newHive(claudeAcct("alice", ""))
	e := newEnv(t, h, nil)
	os.MkdirAll(e.k.claudeDir("alice"), 0o700)
	os.WriteFile(filepath.Join(e.k.claudeDir("alice"), ".credentials.json"), []byte(credsExpiring("AT", time.Now().Add(time.Hour))), 0o600)
	os.MkdirAll(filepath.Join(e.share, "alice"), 0o755)
	os.WriteFile(filepath.Join(e.share, "alice", ".credentials.json"), []byte("FOREIGN"), 0o600)
	e.run()
	time.Sleep(300 * time.Millisecond)
	if e.read("alice/.credentials.json") != "FOREIGN" {
		t.Fatal("foreign sign-in overwritten by a renewal")
	}
	h.start("alice", "s1")
	h.answer(t, "alice", goodCode)
	waitFor(t, func() bool { return lastState(h, "alice").State == StateConnected })
	if !strings.Contains(e.read("alice/.credentials.json"), "AT-secret") {
		t.Fatal("not replaced after the new sign-in")
	}
}

// An account that Hive no longer lists: our file goes, the private copy goes
// after the retention time, a foreign file is never deleted.
func TestRemovedAccountIsCleanedUp(t *testing.T) {
	h := newHive(claudeAcct("alice", ""), claudeAcct("bob", ""))
	var offset atomic.Int64
	now := func() time.Time { return time.Now().Add(time.Duration(offset.Load())) }
	e := newEnv(t, h, func(c *Config) { c.Now = now })
	e.run()
	h.start("alice", "s1")
	h.answer(t, "alice", goodCode)
	waitFor(t, func() bool { return lastState(h, "alice").State == StateConnected })
	os.MkdirAll(filepath.Join(e.share, "bob"), 0o755)
	os.WriteFile(filepath.Join(e.share, "bob", ".credentials.json"), []byte("FOREIGN"), 0o600)
	h.setAccounts()
	waitFor(t, func() bool {
		_, err := os.Stat(filepath.Join(e.share, "alice", ".credentials.json"))
		return err != nil
	})
	if e.read("bob/.credentials.json") != "FOREIGN" {
		t.Fatal("a foreign file was deleted")
	}
	if _, err := os.Stat(e.k.privateFile(&acct{name: "alice", kind: KindClaude})); err != nil {
		t.Fatal("private copy deleted at once")
	}
	offset.Store(int64(signInRetention + time.Minute))
	waitFor(t, func() bool { _, err := os.Stat(e.k.acctDir("alice")); return err != nil })
	if e.read("bob/.credentials.json") != "FOREIGN" {
		t.Fatal("a foreign file was deleted")
	}
}

// An unclear answer is not an empty list.
func TestUnclearAnswerRemovesNothing(t *testing.T) {
	h := newHive(claudeAcct("alice", ""))
	e := newEnv(t, h, nil)
	e.run()
	h.start("alice", "s1")
	h.answer(t, "alice", goodCode)
	waitFor(t, func() bool { return lastState(h, "alice").State == StateConnected })
	h.mu.Lock()
	h.listErr = errors.New("hive get sign-ins: the request failed")
	h.mu.Unlock()
	time.Sleep(200 * time.Millisecond)
	if e.read("alice/.credentials.json") == "" {
		t.Fatal("removed on an error")
	}
}

// Two accounts with one credential_ref: the first keeps the folder.
func TestSameFolderServesOneAccount(t *testing.T) {
	a, b := claudeAcct("alice", ""), claudeAcct("bob", "")
	a.CredentialRef, b.CredentialRef = "shared", "shared"
	h := newHive(a, b)
	e := newEnv(t, h, nil)
	e.run()
	waitFor(t, func() bool { return strings.Contains(e.logText(), "skipping it") })
	time.Sleep(150 * time.Millisecond)
	if n := strings.Count(e.logText(), `account "bob" names folder`); n != 1 {
		t.Fatalf("logged %d times", n)
	}
	acc := e.k.Accounts(KindClaude)
	if _, ok := acc["alice"]; !ok || len(acc) != 1 {
		t.Fatalf("served: %v", acc)
	}
	h.start("bob", "sb")
	time.Sleep(150 * time.Millisecond)
	if h.request("bob") != nil {
		t.Fatal("the second account was served")
	}
}

// After an answer, a time-out means the code was probably wrong.
func TestTimeoutAfterAnswerIsReportedAsRefused(t *testing.T) {
	prog := script(t, "echo 'Open https://claude.ai/x'\nread ans\nsleep 30\n")
	h := newHive(claudeAcct("alice", ""))
	e := newEnv(t, h, func(c *Config) { c.ClaudeBin = prog; c.ResultTimeout = 300 * time.Millisecond })
	e.run()
	h.start("alice", "s1")
	h.answer(t, "alice", "anything")
	waitFor(t, func() bool { return lastState(h, "alice").State == StateFailed })
	if got := lastState(h, "alice").Reason; got != textRefused {
		t.Fatalf("reason %q", got)
	}
	if !strings.Contains(e.logText(), textRefused) {
		t.Fatal("the failure was not logged")
	}
}

func TestLinkRefusedHasItsOwnText(t *testing.T) {
	prog := script(t, "echo 'Open https://evil.example/x'\nsleep 30\n")
	h := newHive(claudeAcct("alice", ""))
	e := newEnv(t, h, func(c *Config) { c.ClaudeBin = prog })
	e.run()
	h.start("alice", "s1")
	waitFor(t, func() bool { return lastState(h, "alice").State == StateFailed })
	if got := lastState(h, "alice").Reason; got != textLinkOdd {
		t.Fatalf("reason %q", got)
	}
}

// Hive still shows "failed" from before a restart, but the sign-in works.
func TestRestartCorrectsAnOldFailedStateOnce(t *testing.T) {
	for _, kind := range []string{KindClaude, KindAntigravity} {
		t.Run(kind, func(t *testing.T) {
			h := newHive(Account{Account: "alice", Kind: kind, CredentialRef: "alice", State: StateFailed})
			e := newEnv(t, h, nil)
			os.WriteFile(filepath.Join(e.k.dir, accountsFile), []byte(`{"alice":{"kind":"`+kind+`","credential_ref":"alice","owned":true}}`), 0o600)
			priv := e.k.privateFile(&acct{name: "alice", kind: kind})
			os.MkdirAll(filepath.Dir(priv), 0o700)
			os.WriteFile(priv, []byte(credsExpiring("AT", time.Now().Add(time.Hour))), 0o600)
			e.run()
			waitFor(t, func() bool { return len(h.reportsFor("alice")) > 0 })
			time.Sleep(200 * time.Millisecond) // many polls, one report
			r := h.reportsFor("alice")
			if len(r) != 1 || r[0].State != StateConnected || !r[0].Connected || r[0].StartID != "" {
				t.Fatalf("reports %+v", r)
			}
		})
	}
}

// The programs are looked up for each sign-in: one added to the tools folder
// after the start is found without a restart.
func TestProgramLookedUpAtEachSignIn(t *testing.T) {
	tools := t.TempDir()
	t.Setenv("PATH", t.TempDir())
	e := newEnv(t, newHive(), func(c *Config) { c.ClaudeBin, c.AgyBin, c.ToolsDir = "", "", tools })
	for _, kind := range []string{KindClaude, KindAntigravity} {
		a := &acct{kind: kind}
		if _, err := e.k.program(a); !errors.Is(err, login.ErrProgramMissing) {
			t.Fatalf("%s: err %v", kind, err)
		}
	}
	for name, kind := range map[string]string{"claude": KindClaude, "agy": KindAntigravity} {
		want := filepath.Join(tools, "bin", name)
		os.MkdirAll(filepath.Dir(want), 0o755)
		os.WriteFile(want, []byte("#!/bin/sh\n"), 0o755)
		if got, err := e.k.program(&acct{kind: kind}); err != nil || got != want {
			t.Fatalf("%s: got %q, %v", kind, got, err)
		}
	}
}

// At a renewal the program is looked up again: claude is missing at the start,
// is added to the tools folder later (not on PATH), and the next renewal uses it.
func TestRenewalFindsProgramAddedLater(t *testing.T) {
	tools := t.TempDir()
	t.Setenv("PATH", t.TempDir())
	h := newHive(claudeAcct("alice", ""))
	h.accounts[0].Connected = true
	var mu sync.Mutex
	var used []string
	var skew atomic.Int64 // seconds added to the clock: gets past the backoff after a failed renewal
	e := newEnv(t, h, func(c *Config) {
		c.ClaudeBin, c.ToolsDir = "", tools
		c.Now = func() time.Time { return time.Now().Add(time.Duration(skew.Load()) * time.Second) }
		c.RefreshFunc = func(_ context.Context, bin string, _ []string, _ string) error {
			mu.Lock()
			used = append(used, bin)
			mu.Unlock()
			return nil
		}
	})
	os.WriteFile(filepath.Join(e.k.dir, accountsFile), []byte(`{"alice":{"kind":"claude-acp","credential_ref":"alice","owned":true}}`), 0o600)
	os.MkdirAll(e.k.claudeDir("alice"), 0o700)
	os.WriteFile(filepath.Join(e.k.claudeDir("alice"), ".credentials.json"), []byte(credsExpiring("OLD-AT", time.Now().Add(-time.Hour))), 0o600)
	e.run()
	waitFor(t, func() bool { return len(h.reportsFor("alice")) > 0 }) // the renewal failed: no program
	mu.Lock()
	if len(used) != 0 {
		t.Fatalf("refresh ran without a program: %v", used)
	}
	mu.Unlock()
	want := filepath.Join(tools, "bin", "claude")
	os.MkdirAll(filepath.Dir(want), 0o755)
	os.WriteFile(want, []byte("#!/bin/sh\n"), 0o755)
	skew.Store(3600)
	waitFor(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(used) > 0
	})
	mu.Lock()
	defer mu.Unlock()
	if used[0] != want {
		t.Fatalf("used %q, want %q", used[0], want)
	}
}
