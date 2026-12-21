// SPDX-License-Identifier: Apache-2.0

package retry

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Work-Fort/Adjutant/native/internal/drain"
)

func TestRetryNowAtOnce(t *testing.T) {
	k := open(t, t.TempDir())
	k.Begin("a")
	k.Fail(drain.ReasonSignIn, 0)
	if k.Wait() == 0 {
		t.Fatal("not waiting")
	}
	if !k.RetryNow("new message") || k.Wait() != 0 || !k.Held() {
		t.Fatal("not due at once")
	}
	if k.RetryNow("new message") {
		t.Fatal("second early retry while one is under way")
	}
}

func TestEarlyRetryFailureKeepsBackoff(t *testing.T) {
	k := open(t, t.TempDir())
	k.Begin("a")
	k.Fail(drain.ReasonSignIn, 0)
	k.Begin("")
	k.Fail(drain.ReasonSignIn, 0) // 1 min
	k.RetryNow("new message")
	k.Begin("b")
	k.Fail(drain.ReasonSignIn, 0)
	if got := k.Wait(); got > time.Minute || got < time.Minute-time.Second {
		t.Fatalf("wait %s, want the 1m it had", got)
	}
	// The next real failure doubles from there.
	k.Begin("")
	k.Fail(drain.ReasonSignIn, 0)
	requireWait(t, k, 2*time.Minute)
}

func TestRetryNowNothingHeld(t *testing.T) {
	var nilKeeper *Keeper
	if nilKeeper.RetryNow("x") {
		t.Fatal("nil keeper retried")
	}
	k := open(t, t.TempDir())
	if k.RetryNow("x") {
		t.Fatal("empty keeper retried")
	}
}

func TestFileWatch(t *testing.T) {
	p := filepath.Join(t.TempDir(), "token")
	os.WriteFile(p, []byte("a"), 0o600)
	w := NewFileWatch(p)
	if w.Changed() {
		t.Fatal("changed at start")
	}
	os.WriteFile(p, []byte("bb"), 0o600)
	if !w.Changed() || w.Changed() {
		t.Fatal("change not reported exactly once")
	}
	if NewFileWatch("").Changed() {
		t.Fatal("empty path changed")
	}
}
