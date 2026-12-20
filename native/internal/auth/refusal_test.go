// SPDX-License-Identifier: Apache-2.0

package auth

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Work-Fort/Adjutant/native/internal/hive"
)

const claudeTaken = `The name "claude" is already used by another sign-in on this installation. Remove this account and add it again with another name.`

var (
	refusedReport  = hive.SignInState{State: hive.SignInFailed, Reason: claudeTaken}
	requiredReport = hive.SignInState{State: hive.SignInRequired}
)

// occupy puts the file of another program into the folder ref.
func (h *multiHarness) occupy(ref string) {
	h.t.Helper()
	dir := filepath.Join(h.share, ref)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		h.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".credentials.json"), []byte("not ours"), 0o600); err != nil {
		h.t.Fatal(err)
	}
}

func (h *multiHarness) free(ref string) {
	h.t.Helper()
	if err := os.RemoveAll(filepath.Join(h.share, ref)); err != nil {
		h.t.Fatal(err)
	}
}

// untilStates waits until account has exactly these reports, also some rounds
// later.
func (h *multiHarness) untilStates(account string, want ...hive.SignInState) {
	h.t.Helper()
	h.until("reports of "+account, func() bool { return len(h.states(account)) >= len(want) })
	h.rounds()
	time.Sleep(10 * time.Millisecond) // some rounds of the account's own
	got := h.states(account)
	if len(got) != len(want) {
		h.t.Fatalf("reports of %s: %+v, want %+v", account, got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			h.t.Fatalf("report %d of %s: %+v, want %+v", i, account, got[i], want[i])
		}
	}
}

// connected is chatGPT once Hive has the report of the sign-in.
func connected(account, ref string) hive.SignInAccount {
	a := chatGPT(account, ref)
	a.State, a.Connected = hive.SignInConnected, true
	return a
}

func (h *multiHarness) stateCalls(account string) (n int) {
	ha := h.hive(account)
	ha.fakeHive.mu.Lock()
	defer ha.fakeHive.mu.Unlock()
	for _, c := range ha.calls {
		if strings.HasPrefix(c, "put state") {
			n++
		}
	}
	return n
}

func (h *multiHarness) failStates(account string, n int) {
	ha := h.hive(account)
	ha.fakeHive.mu.Lock()
	defer ha.fakeHive.mu.Unlock()
	ha.failState = n
}

func TestRefusedFolderIsReportedOnce(t *testing.T) {
	h := newMultiHarness(t)
	h.occupy("claude")
	if err := os.WriteFile(filepath.Join(h.share, "file"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	// The folder's name counts, not the account's.
	h.answer(nil, chatGPT("mine", "claude"), chatGPT("file", "file"))
	h.start()
	h.untilStates("mine", refusedReport)
	fileTaken := refusedReport
	fileTaken.Reason = strings.Replace(claudeTaken, "claude", "file", 1)
	h.untilStates("file", fileTaken)
	if strings.Contains(h.states("mine")[0].Reason, h.share) {
		t.Error("the reason holds a path")
	}
	if h.hive("mine").current() != nil {
		t.Error("a request was opened")
	}

	h.stop()
	h.start()
	h.untilStates("mine", refusedReport, refusedReport)

	// Another name that is taken as well is another reason.
	h.occupy("gemini")
	h.answer(nil, chatGPT("mine", "gemini"))
	other := refusedReport
	other.Reason = strings.Replace(claudeTaken, "claude", "gemini", 1)
	h.untilStates("mine", refusedReport, refusedReport, other)
}

func TestRefusedFolderReportIsRetried(t *testing.T) {
	h := newMultiHarness(t)
	h.occupy("claude")
	h.failStates("claude", 2)
	h.answer(nil, chatGPT("claude", "claude"))
	h.start()
	h.until("a first attempt", func() bool { return h.stateCalls("claude") == 1 })
	h.until("the failure in the log", func() bool { return strings.Contains(h.log(), "cannot report the refused folder") })
	h.rounds()
	if n := h.stateCalls("claude"); n != 1 {
		t.Fatalf("%d attempts without backoff", n)
	}
	h.advance(minRefreshBackoff)
	h.until("a second attempt", func() bool { return h.stateCalls("claude") == 2 })
	// The second wait is twice as long. The clock moves in steps because the
	// attempt may still be ending.
	h.until("a third attempt", func() bool { h.advance(time.Second); return h.stateCalls("claude") == 3 })
	h.untilStates("claude", refusedReport)
	if n := strings.Count(h.log(), "cannot report the refused folder"); n != 1 {
		t.Errorf("logged %d times:\n%s", n, h.log())
	}
}

// hangingState is a Hive that does not answer reports until release is closed.
type hangingState struct {
	SignInAPI
	called, release chan struct{}
}

func (s *hangingState) PutState(ctx context.Context, st hive.SignInState) error {
	select {
	case s.called <- struct{}{}:
	default:
	}
	select {
	case <-s.release:
	case <-ctx.Done():
		return ctx.Err()
	}
	return s.SignInAPI.PutState(ctx, st)
}

func TestHangingRefusalReport(t *testing.T) {
	h := newMultiHarness(t)
	h.occupy("claude")
	slow := &hangingState{h.hive("claude"), make(chan struct{}, 1), make(chan struct{})}
	cfg := h.config()
	cfg.SignIn = func(account string) (SignInAPI, error) {
		if account == "claude" {
			return slow, nil
		}
		return h.hive(account), nil
	}
	m, err := NewMulti(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = m.Run(ctx) }()
	h.stop = func() { cancel(); <-done; h.stop = func() {} }

	h.answer(nil, chatGPT("claude", "claude"), chatGPT("one", "one"))
	h.until("the report", func() bool { return len(slow.called) > 0 })
	h.signIn("one", "one", "c1")
	h.rounds()
	h.advance(56 * time.Minute)
	h.untilToken("one", "acc-c1-1")

	// The folder becomes free while the report is under way: the report that
	// replaces it comes after it.
	h.free("claude")
	h.until("the account's folder", func() bool { return exists(filepath.Join(h.share, "claude")) })
	h.rounds()
	close(slow.release)
	h.untilStates("claude", refusedReport, requiredReport)
	h.until("a request", func() bool { return h.hive("claude").current() != nil })
}

func TestRefusedFolderBecomesFree(t *testing.T) {
	for _, restart := range []bool{false, true} {
		h := newMultiHarness(t)
		h.occupy("claude")
		h.answer(nil, chatGPT("claude", "claude"))
		h.start()
		h.untilStates("claude", refusedReport)
		if restart {
			h.stop()
		}
		h.failStates("claude", 1) // repeated until Hive has it
		h.free("claude")
		if restart {
			h.start()
		}
		h.untilStates("claude", refusedReport, requiredReport)
		h.signIn("claude", "claude", "c1")
		h.answer(nil, connected("claude", "claude"))

		// Nothing is left of it at the next start.
		n := len(h.states("claude"))
		h.stop()
		h.start()
		h.rounds()
		time.Sleep(10 * time.Millisecond)
		if got := h.states("claude"); len(got) != n {
			t.Errorf("restart=%v: more reports: %+v", restart, got[n:])
		}
		h.stop()
	}
}

func TestRefusedFolderBecomesFreeWithASignIn(t *testing.T) {
	h := newMultiHarness(t)
	h.answer(nil, chatGPT("one", "claude"))
	h.start()
	h.signIn("one", "claude", "c1")
	h.answer(nil)
	h.untilToken("claude", "")
	h.rounds()
	h.occupy("claude")
	n := len(h.states("one"))
	h.answer(nil, chatGPT("one", "claude"))
	h.until("the refusal", func() bool { return len(h.states("one")) > n })
	if got := h.states("one")[n]; got != refusedReport {
		t.Fatalf("report %+v", got)
	}
	h.free("claude")
	h.untilToken("claude", "acc-c1-0")
	want := append(h.states("one")[:n:n], refusedReport, hive.SignInState{State: hive.SignInConnected, Connected: true})
	h.untilStates("one", want...)
}

func TestRefusedAccountRemoved(t *testing.T) {
	h := newMultiHarness(t)
	h.occupy("claude")
	h.failStates("claude", 1)
	h.answer(nil, chatGPT("claude", "claude"))
	h.start()
	h.until("the failure in the log", func() bool { return strings.Contains(h.log(), "cannot report the refused folder") })
	h.answer(nil)
	h.until("the account is gone", func() bool { return strings.Contains(h.log(), "no longer in Hive's list") })
	h.rounds()
	h.advance(30 * time.Minute)
	h.untilStates("claude")

	// Removed while the keeper was down: nothing before Hive's first answer.
	h.answer(nil, chatGPT("claude", "claude"))
	h.untilStates("claude", refusedReport)
	h.stop()
	h.answer(context.DeadlineExceeded)
	h.start()
	h.untilStates("claude", refusedReport)
	h.answer(nil)
	h.untilStates("claude", refusedReport)
	h.free("claude")
	h.untilStates("claude", refusedReport)
}

func TestAccountInItsFormerFolderIsNotReported(t *testing.T) {
	h := newMultiHarness(t)
	h.occupy("claude")
	h.answer(nil, chatGPT("one", "one"))
	h.start()
	h.signIn("one", "one", "c1")
	before := h.states("one")
	h.answer(nil, connected("one", "claude"))
	h.until("the refusal in the log", func() bool { return strings.Contains(h.log(), "keeping folder one") })
	h.untilStates("one", before...)
	h.stop()
	h.start()
	h.untilStates("one", before...)
	if h.token("one") != "acc-c1-0" {
		t.Errorf("token %q", h.token("one"))
	}
}
