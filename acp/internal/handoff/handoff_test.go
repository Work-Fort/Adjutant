// SPDX-License-Identifier: Apache-2.0

package handoff

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/Work-Fort/Adjutant/acp/internal/hive"
)

type fakeStore struct {
	note      *hive.HandoffNote
	version   int
	ops       []string
	deleteErr error
	putErr    error
	writesOff bool
}

// DisableWrites makes Put and Delete fail without reaching Hive, like
// hive.HandoffClient: such calls are not recorded in ops.
func (s *fakeStore) DisableWrites() { s.writesOff = true }

func (s *fakeStore) Put(_ context.Context, content string) (hive.HandoffNote, error) {
	if s.writesOff {
		return hive.HandoffNote{}, hive.ErrHandoffWritesDisabled
	}
	s.ops = append(s.ops, "put")
	if s.putErr != nil {
		return hive.HandoffNote{}, s.putErr
	}
	s.version++
	s.note = &hive.HandoffNote{Content: content, UpdatedAt: fmt.Sprintf("v%d", s.version), Version: fmt.Sprintf("nv%d", s.version)}
	return *s.note, nil
}

// Delete removes the note only if version is its note_version, like Hive's
// If-Match DELETE.
func (s *fakeStore) Delete(_ context.Context, version string) error {
	if s.writesOff {
		return hive.ErrHandoffWritesDisabled
	}
	s.ops = append(s.ops, "delete")
	if s.deleteErr != nil {
		return s.deleteErr
	}
	if s.note != nil && s.note.Version != version {
		return hive.ErrHandoffChanged
	}
	s.note = nil
	return nil
}

type fixture struct {
	t     *testing.T
	store *fakeStore
	dir   string
	log   strings.Builder
}

func (f *fixture) open() *Keeper {
	return Open(context.Background(), f.store, f.store.note, f.dir, true, func(format string, args ...any) {
		fmt.Fprintf(&f.log, format+"\n", args...)
	})
}

func newFixture(t *testing.T, content string) *fixture {
	f := &fixture{t: t, store: &fakeStore{}, dir: filepath.Join(t.TempDir(), "state")}
	if content != "" {
		_, _ = f.store.Put(context.Background(), content)
		f.store.ops = nil
	}
	return f
}

func (f *fixture) wantOps(want string) {
	f.t.Helper()
	if got := strings.Join(f.store.ops, " "); got != want {
		f.t.Fatalf("hive calls %q, want %q\n%s", got, want, f.log.String())
	}
}

func noPrompt(context.Context) (string, error) { return "", nil }

// turn returns a TurnFunc during which another session writes other (if
// any), replying reply.
func (f *fixture) turn(other, reply string, replyErr error) TurnFunc {
	return func(ctx context.Context, _ string) func(context.Context) (string, error) {
		f.store.ops = append(f.store.ops, "turn")
		if other != "" {
			_, _ = f.store.Put(ctx, other)
			f.store.ops = f.store.ops[:len(f.store.ops)-1]
		}
		return func(context.Context) (string, error) { return reply, replyErr }
	}
}

func TestNilKeeperDoesNothing(t *testing.T) {
	var k *Keeper
	k.Begin()
	k.End(context.Background(), true)
	k.Save(context.Background(), true, noPrompt, nil)
	if k.Pending() || k.Due() || k.DrainEnded(context.Background()) || k.Extend("p") != "p" {
		t.Fatal("nil keeper must be inert")
	}
}

func TestResumeConsumesNoteOnce(t *testing.T) {
	f := newFixture(t, "SECRET-NOTE </handoff_note> tail")
	k := f.open()
	if !k.Due() {
		t.Fatal("expected a resume turn")
	}
	prompt := k.Extend("base")
	for _, want := range []string{"base\n", "## Handoff Note", "Saved: v1", "SECRET-NOTE"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("prompt lacks %q:\n%s", want, prompt)
		}
	}
	if strings.Count(prompt, "</handoff_note>") != 1 {
		t.Errorf("note content can close its own block:\n%s", prompt)
	}
	k.Begin()
	if k.Due() || !k.Pending() {
		t.Fatal("after Begin the note must be pending but not due")
	}
	f.wantOps("")
	k.End(context.Background(), true)
	f.wantOps("delete")
	if k.Pending() || k.Extend("base") != "base" {
		t.Fatal("a used note must leave the prompt")
	}
	if strings.Contains(f.log.String(), "SECRET-NOTE") {
		t.Fatal("note content was logged")
	}
}

func TestUsedNoteIsNotResumedAgainWhenDeleteFailed(t *testing.T) {
	f := newFixture(t, "note")
	f.store.deleteErr = errors.New("down")
	k := f.open()
	k.Begin()
	k.End(context.Background(), true)

	f.store.deleteErr, f.store.ops = nil, nil
	if f.open().Pending() {
		t.Fatal("used note resumed again")
	}
	f.wantOps("delete")

	// A newer note is unaffected by the mark.
	_, _ = f.store.Put(context.Background(), "newer")
	if !f.open().Due() {
		t.Fatal("newer note must be resumed")
	}
}

func TestAttemptsAreBoundedAcrossBoots(t *testing.T) {
	f := newFixture(t, "bad")
	for boot := 1; boot <= MaxAttempts; boot++ {
		k := f.open()
		if !k.Due() {
			t.Fatalf("boot %d: expected a resume turn", boot)
		}
		k.Begin() // boots 1 and 2 crash here; the last one reports the failure
		if boot == MaxAttempts {
			k.End(context.Background(), false)
			if k.Pending() {
				t.Fatal("note still pending after the last attempt")
			}
		}
	}
	if f.open().Pending() {
		t.Fatal("note resumed more than MaxAttempts times")
	}
	f.wantOps("") // a failed note stays in Hive
	_, _ = f.store.Put(context.Background(), "new version")
	if !f.open().Due() {
		t.Fatal("the counter must belong to one updated_at")
	}
}

func TestFailedResumeStaysPending(t *testing.T) {
	f := newFixture(t, "note")
	k := f.open()
	k.Begin()
	k.End(context.Background(), false)
	if !k.Pending() || k.Due() {
		t.Fatal("after a failure the next turn must carry the note, without starting on its own")
	}
	// A drain must not replace it either.
	k.Save(context.Background(), true, noPrompt, f.turn("other", "", nil))
	f.wantOps("")
}

func TestPostponedAttemptDoesNotCount(t *testing.T) {
	f := newFixture(t, "note")
	for range MaxAttempts + 1 {
		k := f.open()
		if !k.Due() {
			t.Fatal("the note is not resumed any more")
		}
		k.Begin()
		k.Postpone()
		if !k.Pending() || k.Due() {
			t.Fatal("a postponed note must stay pending without starting another turn by itself")
		}
	}
}

func TestNoResumeWithoutWorkingCounter(t *testing.T) {
	f := newFixture(t, "note")
	if err := os.WriteFile(f.dir, nil, 0o600); err != nil { // a file, not a directory
		t.Fatal(err)
	}
	if f.open().Pending() {
		t.Fatal("resumed although attempts cannot be counted")
	}
}

func TestSave(t *testing.T) {
	long := strings.Repeat("é", hive.MaxHandoffBytes)
	for _, tc := range []struct {
		name         string
		text         string
		textErr      error
		putErr       error
		noContext    bool
		ops, content string
	}{
		{name: "reply is saved", text: " my note ", ops: "turn put", content: "my note"},
		{name: "oversized reply", text: long, ops: "turn put", content: "é"},
		{name: "empty reply", text: " \n", ops: "turn"},
		{name: "failed reply", text: "partial", textErr: errors.New("x"), ops: "turn"},
		{name: "stale proof discards the reply", text: "note", putErr: hive.ErrHandoffStale, ops: "turn put"},
		{name: "no turns", noContext: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, "")
			f.store.putErr = tc.putErr
			f.open().Save(context.Background(), !tc.noContext, noPrompt, f.turn("", tc.text, tc.textErr))
			f.wantOps(tc.ops)
			got := ""
			if f.store.note != nil {
				got = f.store.note.Content
			}
			if !strings.HasPrefix(got, tc.content) || (tc.content == "") != (got == "") {
				t.Fatalf("stored %.40q, want %q", got, tc.content)
			}
			if len(got) > hive.MaxHandoffBytes || !utf8.ValidString(got) {
				t.Fatalf("stored %d bytes, valid UTF-8 %t", len(got), utf8.ValidString(got))
			}
		})
	}
}

// A stale proof is final: the reply is sent once and never again.
func TestStaleProofIsNotRetried(t *testing.T) {
	f := newFixture(t, "")
	f.store.putErr = hive.ErrHandoffStale
	k := f.open()
	k.Save(context.Background(), true, noPrompt, f.turn("", "note", nil))
	if !k.DrainEnded(context.Background()) {
		t.Fatal("the drain ran a handoff turn")
	}
	f.wantOps("turn put")
}

func TestSavePrompt(t *testing.T) {
	for _, tc := range []struct {
		prompt string
		err    error
		want   string
	}{
		{"from hive", nil, "from hive"},
		{"", nil, defaultPrompt},
		{"ignored", errors.New("x"), defaultPrompt},
	} {
		f := newFixture(t, "")
		got := ""
		f.open().Save(context.Background(), true,
			func(context.Context) (string, error) { return tc.prompt, tc.err },
			func(_ context.Context, p string) func(context.Context) (string, error) {
				got = p
				return func(context.Context) (string, error) { return "", nil }
			})
		if got != tc.want+replyInstruction {
			t.Errorf("prompt %q, want %q", got, tc.want)
		}
	}
	if strings.Contains(defaultPrompt, "hive handoff set") {
		t.Fatal("the built-in prompt sends the agent to the hive CLI, which has no writer proof")
	}
}

func TestUnsupportedHiveIsLoggedOnce(t *testing.T) {
	f := newFixture(t, "note")
	k := f.open()
	k.Begin()
	k.End(context.Background(), false) // the note stays known to the Keeper
	k.note = nil
	f.store.deleteErr, f.store.ops = hive.ErrHandoffUnsupported, nil
	f.log.Reset()
	for range 2 {
		k.Save(context.Background(), true, noPrompt, f.turn("", "x", nil))
	}
	f.wantOps("delete")
	if n := strings.Count(f.log.String(), "\n"); n != 1 {
		t.Fatalf("%d log lines, want 1:\n%s", n, f.log.String())
	}
}

// A Hive that gives the session no writer proof cannot fence notes against
// permission changes: no note is saved, and none without a version is resumed.
func TestUnfencedHiveSavesAndResumesNothing(t *testing.T) {
	f := newFixture(t, "")
	f.store.note = &hive.HandoffNote{Content: "legacy", UpdatedAt: "t"}
	k := Open(context.Background(), f.store, f.store.note, f.dir, false, func(format string, args ...any) {
		fmt.Fprintf(&f.log, format+"\n", args...)
	})
	if k.Pending() {
		t.Fatal("an unverified note was resumed")
	}
	k.Save(context.Background(), true, noPrompt, f.turn("", "x", nil))
	k.End(context.Background(), true)
	if k.DrainEnded(context.Background()) {
		t.Fatal("no handoff turn may run without a writer proof")
	}
	f.wantOps("")
	if f.store.note == nil || f.store.note.Content != "legacy" {
		t.Fatal("a note without a version was deleted or replaced")
	}
}

// A note without a note_version (an older Hive) is neither resumed nor deleted.
func TestUnverifiedNoteIsNotResumed(t *testing.T) {
	f := newFixture(t, "")
	f.store.note = &hive.HandoffNote{Content: "SECRET-NOTE", UpdatedAt: "t"}
	if k := f.open(); k.Pending() || strings.Contains(k.Extend("base"), "SECRET-NOTE") {
		t.Fatal("an unverified note was resumed")
	}
	f.wantOps("")
}

// Save removes a note it knows by its version before the turn, and never
// fetches a note: one it does not know (written elsewhere) is replaced by the
// reply, not deleted.
func TestSaveDeletesOnlyKnownOldNotes(t *testing.T) {
	f := newFixture(t, "known")
	k := f.open()
	k.Begin()
	k.End(context.Background(), false)
	k.note = nil // as after MaxAttempts
	f.store.ops = nil
	k.Save(context.Background(), true, noPrompt, f.turn("", "", nil))
	f.wantOps("delete turn")
	if f.store.note != nil {
		t.Fatal("the known old note survived")
	}

	f = newFixture(t, "")
	k = f.open()
	_, _ = f.store.Put(context.Background(), "unknown")
	f.store.ops = nil
	k.Save(context.Background(), true, noPrompt, f.turn("", "", nil))
	f.wantOps("turn")
	if f.store.note == nil || f.store.note.Content != "unknown" {
		t.Fatal("an unknown note was deleted")
	}
}

// When Hive answers the pre-turn delete with 412, another session wrote a
// newer note: the save stops, no turn runs, and that note is not replaced.
func TestSaveStopsWhenTheOldNoteWasReplaced(t *testing.T) {
	f := newFixture(t, "known")
	k := f.open()
	k.Begin()
	k.End(context.Background(), false)
	k.note = nil
	_, _ = f.store.Put(context.Background(), "winner") // session B
	f.store.ops = nil
	k.Save(context.Background(), true, noPrompt, f.turn("", "loser", nil))
	f.wantOps("delete")
	if f.store.note == nil || f.store.note.Content != "winner" {
		t.Fatalf("the winner was replaced: %+v", f.store.note)
	}
	if k.DrainEnded(context.Background()) {
		t.Fatal("no handoff turn ran")
	}
	f.wantOps("delete")
}

// A stale version never deletes a replacement.
func TestRetireLeavesAReplacement(t *testing.T) {
	f := newFixture(t, "old")
	k := f.open()
	k.Begin()
	_, _ = f.store.Put(context.Background(), "replacement")
	k.End(context.Background(), true)
	if f.store.note == nil || f.store.note.Content != "replacement" {
		t.Fatal("the replacement was deleted")
	}
}

// A note another session (B) writes while A's handoff turn runs is never
// taken for A's: A retires only the version its own PUT receipt names, so
// ending A's drain leaves B's later note alone, and a cut-off A deletes
// nothing at all.
func TestDrainEndedRetiresOnlyTheReceiptOfThisDrain(t *testing.T) {
	// B writes during A's turn, then A saves; B writes again before A's drain ends.
	f := newFixture(t, "")
	k := f.open()
	k.Save(context.Background(), true, noPrompt, f.turn("B during turn", "A's note", nil))
	if f.store.note == nil || f.store.note.Content != "A's note" {
		t.Fatalf("stored %+v", f.store.note)
	}
	_, _ = f.store.Put(context.Background(), "B after")
	f.store.ops = nil
	if !k.DrainEnded(context.Background()) {
		t.Fatal("the drain ran a handoff turn")
	}
	f.wantOps("delete")
	if f.store.note == nil || f.store.note.Content != "B after" {
		t.Fatalf("B's note was deleted: %+v", f.store.note)
	}

	// A is cut off during its turn while B writes: A has no receipt and
	// deletes nothing, then or at the next boot.
	f = newFixture(t, "")
	k = f.open()
	ctx, cancel := context.WithCancel(context.Background())
	k.Save(ctx, true, noPrompt, func(ctx context.Context, p string) func(context.Context) (string, error) {
		defer cancel()
		return f.turn("B during turn", "A's note", nil)(ctx, p)
	})
	f.store.ops = nil
	if !k.DrainEnded(context.Background()) {
		t.Fatal("the drain ran a handoff turn")
	}
	k2 := f.open()
	f.wantOps("")
	if f.store.note == nil || f.store.note.Content != "B during turn" || !k2.Due() {
		t.Fatalf("B's note was deleted or not resumed: %+v", f.store.note)
	}
}

func TestDrainEndedRemovesTheNoteOfThisDrain(t *testing.T) {
	f := newFixture(t, "")
	k := f.open()
	if k.DrainEnded(context.Background()) {
		t.Fatal("no handoff turn ran")
	}
	k.Save(context.Background(), true, noPrompt, f.turn("", "mine", nil))
	stopping, cancel := context.WithCancel(context.Background())
	cancel()
	if k.DrainEnded(stopping) || f.store.note == nil {
		t.Fatal("the note must survive a stop")
	}
	saved := *f.store.note
	f.store.deleteErr = errors.New("down")
	if !k.DrainEnded(context.Background()) {
		t.Fatal("expected the note to be removed")
	}
	// Even with the delete lost, a later boot must not resume stale work.
	f.store.deleteErr = nil
	f.store.note = &saved
	if f.open().Pending() || f.store.note != nil {
		t.Fatal("stale note resumed or kept")
	}
}

// A drain cancelled during the turn saves nothing; one cancelled while the
// PUT runs still gets the receipt, so the note is retired when work resumes.
func TestCancelledDrain(t *testing.T) {
	f := newFixture(t, "")
	k := f.open()
	ctx, cancel := context.WithCancel(context.Background())
	k.Save(ctx, true, noPrompt, func(ctx context.Context, p string) func(context.Context) (string, error) {
		cancel()
		return f.turn("", "reply", nil)(ctx, p)
	})
	f.wantOps("turn")
	if !k.DrainEnded(context.Background()) || f.store.note != nil {
		t.Fatal("the cut-off turn's reply was saved")
	}

	f = newFixture(t, "")
	k = f.open()
	ctx, cancel = context.WithCancel(context.Background())
	k.Save(ctx, true, noPrompt, func(ctx context.Context, p string) func(context.Context) (string, error) {
		return func(context.Context) (string, error) { cancel(); return "reply", nil }
	})
	if f.store.note == nil {
		t.Fatal("the PUT was cut off")
	}
	if !k.DrainEnded(context.Background()) || f.store.note != nil {
		t.Fatal("the note of the cancelled drain was kept")
	}
}

// A rejected authorization drops the pending note: no later session of this
// boot gets it, and it stays in Hive.
func TestRevokeDropsThePendingNote(t *testing.T) {
	f := newFixture(t, "SECRET-NOTE")
	k := f.open()
	if !k.Due() {
		t.Fatal("expected a resume turn")
	}
	k.Revoke()
	if k.Pending() || k.Due() || k.Extend("base") != "base" {
		t.Fatal("a revoked note must not reach a session")
	}
	f.wantOps("")
	var nilKeeper *Keeper
	nilKeeper.Revoke()
}

// A revocation after the note was resumed (no pending note) still turns
// handoff writes off for the rest of the boot: a later drain deletes,
// runs and writes nothing, also if Hive accepts the agent again.
func TestRevokeAfterResumeDisablesWrites(t *testing.T) {
	f := newFixture(t, "note")
	k := f.open()
	k.Begin()
	k.End(context.Background(), true) // resumed: the note is retired
	if k.Pending() {
		t.Fatal("the note is still pending")
	}
	f.store.ops = nil
	k.Revoke()
	if !f.store.writesOff {
		t.Fatal("Revoke did not disable the store's writes")
	}
	fetched := false
	k.Save(context.Background(), true, func(context.Context) (string, error) {
		fetched = true
		return "", nil
	}, f.turn("", "note", nil))
	f.wantOps("")
	if fetched {
		t.Fatal("Save fetched the handoff prompt after a revocation")
	}
	if k.DrainEnded(context.Background()) {
		t.Fatal("a handoff turn ran after a revocation")
	}
}

// Hive rejecting the agent's authorization when the handoff prompt is read
// (HTTP 401 or 403) aborts the save before any delete, turn or PUT, and keeps
// writes off for the rest of the boot.
func TestSaveAbortsWhenThePromptFetchIsRejected(t *testing.T) {
	for _, status := range []int{401, 403} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			f := newFixture(t, "old")
			k := f.open()
			k.Begin()
			k.End(context.Background(), false)
			k.note = nil // a known old note: a save would delete it first
			f.store.ops = nil
			rejected := func(context.Context) (string, error) {
				return "", fmt.Errorf("fetch: %w", &hive.HTTPError{Status: status})
			}
			k.Save(context.Background(), true, rejected, f.turn("", "note", nil))
			f.wantOps("")
			if !f.store.writesOff || f.store.note == nil || f.store.note.Content != "old" {
				t.Fatalf("writes off %t, stored note %+v", f.store.writesOff, f.store.note)
			}
			k.Save(context.Background(), true, noPrompt, f.turn("", "note", nil))
			f.wantOps("")
		})
	}
}
