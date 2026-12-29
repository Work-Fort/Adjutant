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

	"github.com/Work-Fort/Adjutant/native/internal/hive"
)

type fakeStore struct {
	note      *hive.HandoffNote
	version   int
	ops       []string
	getErr    error
	deleteErr error
	putErr    error
	commitErr error // Put commits the note, then fails with it (a lost receipt)
	disabled  bool  // DisableWrites was called
}

func (s *fakeStore) DisableWrites() { s.disabled = true }

func (s *fakeStore) Get(context.Context) (hive.HandoffNote, bool, error) {
	s.ops = append(s.ops, "get")
	if s.getErr != nil || s.note == nil {
		return hive.HandoffNote{}, false, s.getErr
	}
	return *s.note, true, nil
}

func (s *fakeStore) Put(_ context.Context, content string) (hive.HandoffNote, error) {
	s.ops = append(s.ops, "put")
	if s.putErr != nil {
		return hive.HandoffNote{}, s.putErr
	}
	s.version++
	s.note = &hive.HandoffNote{Content: content, UpdatedAt: fmt.Sprintf("v%d", s.version), Version: fmt.Sprintf("nv%d", s.version)}
	if s.commitErr != nil {
		return hive.HandoffNote{}, s.commitErr
	}
	return *s.note, nil
}

// Delete removes the note only if version is its note_version, like Hive's
// If-Match DELETE.
func (s *fakeStore) Delete(_ context.Context, version string) error {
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

// turn returns a TurnFunc writing note (if any) and falling back to fallback.
func (f *fixture) turn(note, fallback string, fallbackErr error) TurnFunc {
	return func(ctx context.Context, _ string) func(context.Context) (string, error) {
		f.store.ops = append(f.store.ops, "turn")
		if note != "" {
			_, _ = f.store.Put(ctx, note)
		}
		return func(context.Context) (string, error) { return fallback, fallbackErr }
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
		note, text   string
		textErr      error
		getErr       error
		deleteErr    error
		putErr       error
		noContext    bool
		ops, content string
	}{
		{name: "agent note wins", note: "mine", text: "fallback", ops: "get turn put get", content: "mine"},
		{name: "fallback", text: " fallback ", ops: "get turn get put", content: "fallback"},
		{name: "oversized fallback", text: long, ops: "get turn get put", content: "é"},
		{name: "empty fallback", text: " \n", ops: "get turn get"},
		{name: "failed fallback", text: "partial", textErr: errors.New("x"), ops: "get turn get"},
		{name: "unreadable old note skips the handoff", note: "mine", text: "fallback", getErr: errors.New("x"), ops: "get"},
		{name: "stale proof discards the fallback", text: "fallback", putErr: hive.ErrHandoffStale, ops: "get turn get put"},
		{name: "no turns", noContext: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, "")
			f.store.getErr, f.store.deleteErr, f.store.putErr = tc.getErr, tc.deleteErr, tc.putErr
			f.open().Save(context.Background(), !tc.noContext, noPrompt, f.turn(tc.note, tc.text, tc.textErr))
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
		if got != tc.want+fallbackInstruction {
			t.Errorf("prompt %q, want %q", got, tc.want)
		}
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
		k.Save(context.Background(), true, noPrompt, f.turn("x", "x", nil))
	}
	f.wantOps("get delete")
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
	k.Save(context.Background(), true, noPrompt, f.turn("x", "x", nil))
	k.Revoke(context.Background())
	k.End(context.Background(), true)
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

// Save removes a note it knows by its version before the turn, but leaves a
// note it does not know (written elsewhere) to be replaced.
func TestSaveDeletesOnlyKnownOldNotes(t *testing.T) {
	f := newFixture(t, "known")
	k := f.open()
	k.Begin()
	k.End(context.Background(), false)
	k.note = nil // as after MaxAttempts
	f.store.ops = nil
	k.Save(context.Background(), true, noPrompt, f.turn("", "", nil))
	f.wantOps("get delete turn get")
	if f.store.note != nil {
		t.Fatal("the known old note survived")
	}

	f = newFixture(t, "")
	k = f.open()
	_, _ = f.store.Put(context.Background(), "unknown")
	f.store.ops = nil
	k.Save(context.Background(), true, noPrompt, f.turn("", "", nil))
	f.wantOps("get turn get")
	if f.store.note == nil || f.store.note.Content != "unknown" {
		t.Fatal("an unknown note was deleted")
	}
	k.Save(context.Background(), true, noPrompt, f.turn("", "fallback", nil))
	if f.store.note == nil || f.store.note.Content != "fallback" {
		t.Fatalf("the unknown old note was taken for the agent's note: %+v", f.store.note)
	}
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

// DrainEnded removes the drain's note only by the receipt of the Keeper's own
// Put (the fallback); even with the delete lost, no later boot resumes it.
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
	f.store.deleteErr = nil
	f.store.note = &saved
	if f.open().Pending() || f.store.note != nil {
		t.Fatal("stale note resumed or kept")
	}
}

// A note read after the turn proves existence, not authorship: DrainEnded and
// Revoke never delete it, and no fallback is written over it.
func TestDrainNeverDeletesANoteItDidNotPut(t *testing.T) {
	for _, end := range []string{"drain-ended", "revoke"} {
		f := newFixture(t, "")
		k := f.open()
		// Session B writes while A's handoff turn runs, before A's
		// post-turn read.
		k.Save(context.Background(), true, noPrompt, f.turn("written by B", "fallback of A", nil))
		f.wantOps("get turn put get")
		f.store.ops = nil
		if end == "revoke" {
			k.Revoke(context.Background())
		} else if !k.DrainEnded(context.Background()) {
			t.Fatalf("%s: the session was told about the restart", end)
		}
		for _, op := range f.store.ops {
			if op == "delete" || op == "put" {
				t.Fatalf("%s: hive calls %v touch a note A never put\n%s", end, f.store.ops, f.log.String())
			}
		}
		if f.store.note == nil || f.store.note.Content != "written by B" {
			t.Fatalf("%s: B's note was replaced or deleted: %+v", end, f.store.note)
		}
		// A's marker keeps this host from resuming it, without deleting it.
		if f.open().Pending() || f.store.note == nil {
			t.Fatalf("%s: the note of the ended drain was resumed or deleted", end)
		}
	}
}

// A 412 on the pre-turn delete means another writer won: no turn runs and no
// fallback replaces the winner.
func TestSaveStopsWhenThePreTurnDeleteLoses(t *testing.T) {
	f := newFixture(t, "old")
	k := f.open()
	for i := 0; i < MaxAttempts; i++ {
		k.Begin()
		k.End(context.Background(), false)
	}
	if k.Pending() {
		t.Fatal("the note should be given up")
	}
	f.store.ops, f.store.deleteErr = nil, hive.ErrHandoffChanged
	k.Save(context.Background(), true, noPrompt, f.turn("", "fallback", nil))
	f.wantOps("get delete")
	if f.store.note == nil || f.store.note.Content != "old" {
		t.Fatalf("the winner was touched: %+v", f.store.note)
	}
	if k.DrainEnded(context.Background()) {
		t.Fatal("no handoff turn ran")
	}
}

func TestCancelledDrainStoresNothingMore(t *testing.T) {
	f := newFixture(t, "")
	k := f.open()
	ctx, cancel := context.WithCancel(context.Background())
	k.Save(ctx, true, noPrompt, func(ctx context.Context, p string) func(context.Context) (string, error) {
		cancel()
		return f.turn("half", "fallback", nil)(ctx, p)
	})
	f.wantOps("get turn put")
	f.store.ops = nil
	if !k.DrainEnded(context.Background()) {
		t.Fatal("expected the drain's note to be retired")
	}
	// Its version was never observed: it is not looked up just to delete it,
	// and no later boot here resumes it.
	f.wantOps("")
	if f.store.note == nil {
		t.Fatal("fixture: the note should still be in Hive")
	}
	if f.open().Pending() {
		t.Fatal("note of the cancelled drain resumed")
	}
	f.wantOps("")
}

// A revocation drops a pending note for good: it leaves every later prompt,
// is not resumed by a later boot even when the delete failed, and its content
// is not logged.
func TestRevokeDropsThePendingNote(t *testing.T) {
	f := newFixture(t, "SECRET-NOTE")
	f.store.deleteErr = errors.New("403")
	k := f.open()
	k.Begin()
	k.Revoke(context.Background())
	if k.Pending() || k.Extend("base") != "base" {
		t.Fatal("a revoked note must leave the prompt")
	}
	k.End(context.Background(), false) // the turn under way fails: nothing comes back
	if k.Extend("base") != "base" {
		t.Fatal("a failed turn brought the revoked note back")
	}
	f.wantOps("delete")
	f.store.deleteErr = nil
	if f.open().Pending() {
		t.Fatal("a revoked note was resumed after a restart")
	}
	if strings.Contains(f.log.String(), "SECRET-NOTE") {
		t.Fatal("note content was logged")
	}
}

// A revocation during a handoff turn: Hive invalidates the note the turn saved
// (its revocation fence), the Keeper derives no fallback, and it deletes no
// note whose version it does not know.
func TestRevokeDuringHandoffTurnLeavesNoNote(t *testing.T) {
	f := newFixture(t, "")
	k := f.open()
	turn := func(ctx context.Context, _ string) func(context.Context) (string, error) {
		_, _ = f.store.Put(ctx, "written before the revocation")
		f.store.note = nil // Hive advanced the authorization generation
		k.Revoke(ctx)
		return func(context.Context) (string, error) { return "", errors.New("revoked") }
	}
	k.Save(context.Background(), true, noPrompt, turn)
	if f.store.note != nil {
		t.Fatalf("note %q left behind", f.store.note.Content)
	}
	var nilKeeper *Keeper
	nilKeeper.Revoke(context.Background())
}

// A revocation during a handoff turn whose note cannot be removed (Hive
// refuses DELETE and GET) persists a discard marker: Save accepts no note and
// writes no fallback, and the next boot neither resumes the note nor forgets
// it until Hive confirmed its removal. A later legitimate note is resumed.
func TestRevokeDuringHandoffTurnPersistsDiscardMarker(t *testing.T) {
	const canary = "REVOKED-HANDOFF-CANARY"
	f := newFixture(t, "")
	k := f.open()
	fallbackRan := false
	turn := func(ctx context.Context, _ string) func(context.Context) (string, error) {
		f.store.ops = append(f.store.ops, "turn")
		_, _ = f.store.Put(ctx, "note with "+canary)
		f.store.deleteErr = errors.New("403 forbidden")
		f.store.getErr = errors.New("403 forbidden")
		k.Revoke(ctx)
		return func(context.Context) (string, error) { fallbackRan = true; return "fallback " + canary, nil }
	}
	k.Save(context.Background(), true, noPrompt, turn)
	if fallbackRan {
		t.Fatal("the fallback ran after a revocation")
	}
	// get (old note), turn, put (by the agent): its version is unknown, so
	// nothing is deleted; no fallback get or put.
	f.wantOps("get turn put")
	if f.store.note == nil || !strings.Contains(f.store.note.Content, canary) {
		t.Fatal("fixture: the note should still be in Hive")
	}
	data, err := os.ReadFile(filepath.Join(f.dir, StateFile))
	if err != nil || !strings.Contains(string(data), `"discard_pending":true`) {
		t.Fatalf("discard marker not persisted: %s %v", data, err)
	}
	if strings.Contains(string(data), canary) {
		t.Fatal("note content in the state file")
	}

	// Restarts with reads and DELETE restored: the note's version was never
	// observed, so it is neither resumed nor deleted (Hive's revocation fence
	// invalidates it); the marker stays.
	f.store.getErr = nil
	f.store.deleteErr = nil
	for range 2 {
		f.store.ops = nil
		k = f.open()
		if k.Pending() || strings.Contains(k.Extend("base"), canary) {
			t.Fatal("a note written from revoked context was resumed")
		}
		f.wantOps("")
		if !k.state.DiscardPending {
			t.Fatal("marker cleared although the note is still in Hive")
		}
	}

	// A later legitimate drain writes a new note, which the next boot resumes.
	k.Save(context.Background(), true, noPrompt, f.turn("legitimate note", "", nil))
	k = f.open()
	if !k.Pending() || !strings.Contains(k.Extend("base"), "legitimate note") {
		t.Fatalf("the legitimate later note was not resumed\n%s", f.log.String())
	}
	if strings.Contains(f.log.String(), canary) {
		t.Fatal("note content was logged")
	}
}

// Save clears a discard marker left by an earlier drain once Hive confirmed
// the old note is gone.
func TestSaveClearsDiscardMarkerAfterConfirmedDelete(t *testing.T) {
	f := newFixture(t, "")
	k := f.open()
	k.state = resumeState{DiscardPending: true}
	if err := k.save(); err != nil {
		t.Fatal(err)
	}
	k.Save(context.Background(), true, noPrompt, f.turn("fresh note", "", nil))
	if k.state.DiscardPending {
		t.Fatal("marker kept after a confirmed delete")
	}
	if !f.open().Pending() {
		t.Fatal("the fresh note was not resumed")
	}
}

// A discard marker whose note version was never observed never deletes the
// version Save reads: that read only tells the turn's note apart. The new
// note of the turn ends the marker.
func TestSaveNeverDeletesAVersionReadJustNow(t *testing.T) {
	f := newFixture(t, "note of unknown origin")
	f.store.ops = nil
	marker := &Keeper{path: filepath.Join(f.dir, StateFile), state: resumeState{DiscardPending: true}}
	if err := marker.save(); err != nil {
		t.Fatal(err)
	}
	k := f.open()
	if k.Pending() {
		t.Fatal("note resumed despite the discard marker")
	}
	f.wantOps("")
	k.Save(context.Background(), true, noPrompt, f.turn("fresh note", "", nil))
	f.wantOps("get turn put get")
	if k.state.DiscardPending {
		t.Fatal("marker kept after a fresh note of this host")
	}
}

// A note given to the save_handoff tool is Put runner-side; its receipt names
// it, so DrainEnded removes exactly it and no fallback follows.
func TestSaveFromTurnIsCorrelated(t *testing.T) {
	f := newFixture(t, "")
	k := f.open()
	if got := k.SaveFromTurn(context.Background(), "early"); !strings.HasPrefix(got, "error:") || f.store.note != nil {
		t.Fatalf("saved outside a handoff turn: %q", got)
	}
	var result string
	k.Save(context.Background(), true, noPrompt, func(ctx context.Context, _ string) func(context.Context) (string, error) {
		f.store.ops = append(f.store.ops, "turn")
		result = k.SaveFromTurn(ctx, "from the tool")
		return func(context.Context) (string, error) { return "fallback", nil }
	})
	f.wantOps("get turn put")
	if result != "handoff note saved" || f.store.note == nil || f.store.note.Content != "from the tool" {
		t.Fatalf("result %q note %+v", result, f.store.note)
	}
	if !k.DrainEnded(context.Background()) || f.store.note != nil {
		t.Fatal("the drain's own note was not removed")
	}
}

// A stale writer proof is final: no fallback is written after it.
func TestSaveFromTurnStaleProofIsFinal(t *testing.T) {
	f := newFixture(t, "")
	k := f.open()
	f.store.putErr = hive.ErrHandoffStale
	var result string
	k.Save(context.Background(), true, noPrompt, func(ctx context.Context, _ string) func(context.Context) (string, error) {
		f.store.ops = append(f.store.ops, "turn")
		result = k.SaveFromTurn(ctx, "stale")
		return func(context.Context) (string, error) { return "fallback", nil }
	})
	f.wantOps("get turn put")
	if !strings.HasPrefix(result, "error:") || strings.Contains(result, "proof-") {
		t.Fatalf("result %q", result)
	}
}

// A tool Put that Hive committed without a readable receipt is final: it is
// not repeated (by the tool or a fallback), nothing is read to adopt a version,
// and the drain deletes nothing, so a note B that replaced A since stays.
func TestSaveFromTurnUnconfirmedIsCommitted(t *testing.T) {
	f := newFixture(t, "")
	k := f.open()
	f.store.commitErr = hive.ErrHandoffUnconfirmed
	var first, second string
	k.Save(context.Background(), true, noPrompt, func(ctx context.Context, _ string) func(context.Context) (string, error) {
		f.store.ops = append(f.store.ops, "turn")
		first = k.SaveFromTurn(ctx, "A")
		f.store.commitErr = nil
		_, _ = f.store.Put(ctx, "B") // another writer replaces A
		f.store.ops = f.store.ops[:len(f.store.ops)-1]
		second = k.SaveFromTurn(ctx, "A again")
		return func(context.Context) (string, error) { return "fallback", nil }
	})
	f.wantOps("get turn put")
	if strings.HasPrefix(first, "error:") || strings.HasPrefix(second, "error:") {
		t.Fatalf("results %q, %q: a committed note must not invite a retry", first, second)
	}
	if !k.DrainEnded(context.Background()) {
		t.Fatal("drain not ended")
	}
	f.wantOps("get turn put")
	if f.store.note == nil || f.store.note.Content != "B" {
		t.Fatalf("note %+v, want B kept", f.store.note)
	}
}

// The same for the fallback Put: one PUT, zero deletes.
func TestFallbackUnconfirmedIsCommitted(t *testing.T) {
	f := newFixture(t, "")
	k := f.open()
	f.store.commitErr = hive.ErrHandoffUnconfirmed
	k.Save(context.Background(), true, noPrompt, f.turn("", "A", nil))
	f.store.commitErr = nil
	_, _ = f.store.Put(context.Background(), "B")
	f.store.ops = f.store.ops[:len(f.store.ops)-1]
	k.DrainEnded(context.Background())
	f.wantOps("get turn get put")
	if f.store.note == nil || f.store.note.Content != "B" {
		t.Fatalf("note %+v, want B kept", f.store.note)
	}
}

// A revocation turns handoff writes off for the rest of the boot, in the
// Keeper and its Store, even when no note was pending or being saved: once
// access is restored, a later drain and a runtime switch write nothing.
func TestRevokeDisablesWritesForGood(t *testing.T) {
	f := newFixture(t, "")
	k := f.open()
	k.Revoke(context.Background())
	if !f.store.disabled || k.CanSave() {
		t.Fatal("writes still on after a revocation")
	}
	var result string
	for range 2 { // a later drain, then a runtime switch with a transcript
		k.Save(context.Background(), true, noPrompt, func(ctx context.Context, _ string) func(context.Context) (string, error) {
			f.store.ops = append(f.store.ops, "turn")
			result = k.SaveFromTurn(ctx, "from the revoked history")
			return func(context.Context) (string, error) { return "transcript", nil }
		})
		k.DrainEnded(context.Background())
	}
	f.wantOps("")
	if result != "" && !strings.HasPrefix(result, "error:") {
		t.Fatalf("result %q", result)
	}
	if f.store.note != nil {
		t.Fatalf("note %q written after a revocation", f.store.note.Content)
	}
}

// A revocation while the fallback is produced: the fallback is never sent.
func TestRevokeDuringFallbackSendsNothing(t *testing.T) {
	f := newFixture(t, "")
	k := f.open()
	k.Save(context.Background(), true, noPrompt, func(ctx context.Context, _ string) func(context.Context) (string, error) {
		f.store.ops = append(f.store.ops, "turn")
		return func(ctx context.Context) (string, error) {
			k.Revoke(ctx)
			return "fallback from revoked history", nil
		}
	})
	if strings.Contains(strings.Join(f.store.ops, " "), "put") || f.store.note != nil {
		t.Fatalf("hive calls %v, note %+v", f.store.ops, f.store.note)
	}
}
