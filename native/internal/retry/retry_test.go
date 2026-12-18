// SPDX-License-Identifier: Apache-2.0

package retry

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Work-Fort/Adjutant/native/internal/drain"
)

func open(t *testing.T, dir string) *Keeper {
	return Open(Options{Path: filepath.Join(dir, File), FirstWait: FirstWait, MaxWait: MaxWait, Logf: t.Logf})
}

func requireWait(t *testing.T, k *Keeper, want time.Duration) {
	t.Helper()
	if got := k.Wait(); got > want || got < want-time.Second {
		t.Fatalf("wait %s, want %s", got, want)
	}
}

func TestBackoff(t *testing.T) {
	k := open(t, t.TempDir())
	k.Begin("a")
	for _, want := range []time.Duration{30 * time.Second, time.Minute, 2 * time.Minute, 4 * time.Minute, 5 * time.Minute, 5 * time.Minute} {
		k.Fail(drain.ReasonSignIn, 0)
		requireWait(t, k, want)
		k.Begin("newer") // does not reset it
	}
	k.Done(false) // nor does giving up on one message
	k.Begin("b")
	k.Fail(drain.ReasonSignIn, 0)
	requireWait(t, k, 5*time.Minute)
	k.Begin("")
	k.Done(true)
	if k.Held() || k.Blocked() || k.Wait() != 0 {
		t.Fatal("still waiting after a completed turn")
	}

	// The provider's own wait is a minimum, within the cap.
	k.Begin("c")
	k.Fail(drain.ReasonProviderLimit, 90*time.Second)
	requireWait(t, k, 90*time.Second)
	k.Postpone()
	requireWait(t, k, time.Minute)
	k.Fail(drain.ReasonProviderLimit, 10*time.Second)
	requireWait(t, k, 2*time.Minute)
	k.Fail(drain.ReasonProviderLimit, 5*time.Hour)
	requireWait(t, k, MaxWait)
}

func TestRetryable(t *testing.T) {
	for reason, want := range map[drain.Reason]bool{
		drain.ReasonSignIn: true, drain.ReasonProviderLimit: true,
		drain.ReasonPromptFailed: false, drain.ReasonStartFailed: false, drain.ReasonStarting: false,
	} {
		if Retryable(reason) != want {
			t.Errorf("%s: want %t", reason, want)
		}
	}
}

func TestSavedFromTheFirstFailureUntilDone(t *testing.T) {
	dir := t.TempDir()
	k := open(t, dir)
	k.Begin("one")
	if k.Saved() || open(t, dir).Held() {
		t.Fatal("saved before a failure")
	}
	k.Fail(drain.ReasonProviderLimit, 0)
	k.SetNotified()
	k.Begin("two") // a retry, with a newer message
	re := open(t, dir)
	if !re.Held() || re.Wait() != 0 || re.Blocked() || !re.Notified() || re.Messages() != "one\ntwo" {
		t.Fatalf("reopened: %+v", re)
	}

	// A turn about something else does not lose what is held.
	re.Seen("", "notice")
	re.Done(true)
	if !re.Held() || re.Messages() != "one\ntwo" || !open(t, dir).Held() {
		t.Fatalf("after another turn: %+v", re)
	}

	k.Done(true)
	if open(t, dir).Held() || k.Saved() {
		t.Fatal("still saved after the retry")
	}
}

func TestPromptRepeatsOnlyWhatTheModelHasNotSeen(t *testing.T) {
	k := open(t, t.TempDir())
	k.Begin("one")
	k.Fail(drain.ReasonSignIn, 0)
	if p := k.Prompt("two"); !strings.Contains(p, "directly below") || !strings.HasSuffix(p, "\n\none\n\n"+newerHeader+"\ntwo") {
		t.Fatalf("prompt %q", p)
	}
	k.Begin("two")
	k.Seen("steer", "notice")
	k.Fail(drain.ReasonProviderLimit, 0)
	if p := k.Prompt(""); !strings.Contains(p, "messages above") || !strings.HasSuffix(p, "finish the work.]") || !strings.Contains(p, "a provider limit") {
		t.Fatalf("prompt %q", p)
	}
	if p := k.Prompt("three"); !strings.HasSuffix(p, "\n\n"+newerHeader+"\nthree") {
		t.Fatalf("prompt %q", p)
	}
	if got := k.Messages(); got != "one\ntwo\nsteer" {
		t.Fatalf("messages %q", got)
	}
}

func TestSaveFailureAndUnreadableFile(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	if err := os.WriteFile(dir, nil, 0o600); err != nil { // a file where the dir should be
		t.Fatal(err)
	}
	k := &Keeper{opts: Options{Path: filepath.Join(dir, File), FirstWait: FirstWait, MaxWait: MaxWait, Logf: t.Logf}}
	k.Begin("one")
	k.Fail(drain.ReasonSignIn, 0)
	if k.Flush() == nil || !k.Held() {
		t.Fatal("Flush must report that the message is not saved")
	}
	if err := os.Remove(dir); err != nil {
		t.Fatal(err)
	}
	if err := k.Flush(); err != nil || !open(t, dir).Held() {
		t.Fatalf("Flush after recovery: %v", err)
	}

	if err := os.WriteFile(k.opts.Path, []byte("{truncated"), 0o600); err != nil {
		t.Fatal(err)
	}
	if open(t, dir).Held() {
		t.Fatal("held messages of an unreadable file")
	}
	if left, _ := filepath.Glob(k.opts.Path + ".unreadable-*"); len(left) != 1 {
		t.Fatalf("unreadable file not kept: %v", left)
	}
}

func TestNilKeeper(t *testing.T) {
	var k *Keeper
	k.Begin("a")
	k.Seen("b", "c")
	k.Done(true)
	k.SetNotified()
	if k.Held() || k.Blocked() || k.Saved() || k.Notified() || k.Wait() != 0 || k.Messages() != "" || k.Flush() != nil {
		t.Fatal("a nil Keeper must do nothing")
	}
}
