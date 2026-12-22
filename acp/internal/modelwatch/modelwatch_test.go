// SPDX-License-Identifier: Apache-2.0

package modelwatch

import (
	"strings"
	"testing"
	"time"
)

type recorder struct {
	w      *Watcher
	events []Event
}

func newRecorder() *recorder {
	r := &recorder{}
	r.w = New(func(e Event) { r.events = append(r.events, e) })
	r.w.SetClock(func() time.Time { return time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC) })
	return r
}

// want checks the categories and observed models emitted since the last call.
func (r *recorder) want(t *testing.T, step string, want ...string) {
	t.Helper()
	var got []string
	for _, e := range r.events {
		got = append(got, string(e.Category)+":"+e.Observed)
	}
	r.events = nil
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("%s: events %q, want %q", step, got, want)
	}
}

func TestNormalSelectionIsNoEvent(t *testing.T) {
	r := newRecorder()
	r.w.SessionStarted("s1", "claude-opus-5-5", "claude-opus-5-5")
	r.w.TurnStarted()
	r.w.Observed("claude-opus-5-5") // duplicate of the acknowledgement
	r.w.TurnEnded("end_turn")
	r.w.Selected("claude-sonnet-5-5", "claude-sonnet-5-5") // operator selection
	r.w.Observed("claude-sonnet-5-5")
	r.want(t, "selection")
}

func TestUnannouncedChangeAndSwitchBack(t *testing.T) {
	r := newRecorder()
	r.w.SessionStarted("s1", "claude-opus-5-6", "claude-opus-5-6")
	r.w.TurnStarted()
	r.w.Observed("claude-opus-5-5")
	r.w.Observed("claude-opus-5-5") // duplicate update
	r.want(t, "change", "model_changed:claude-opus-5-5")
	r.w.Observed("claude-opus-5-6")
	r.w.Observed("claude-opus-5-6")
	r.want(t, "switch back", "model_restored:claude-opus-5-6")
	r.w.Observed("claude-opus-5-5")
	r.want(t, "again", "model_changed:claude-opus-5-5")
}

func TestAcknowledgedOtherModelAtStart(t *testing.T) {
	r := newRecorder()
	r.w.SessionStarted("s1", "claude-opus-5-6", "claude-opus-5-5")
	r.want(t, "start", "model_changed:claude-opus-5-5")
}

func TestExplicitFallback(t *testing.T) {
	r := newRecorder()
	r.w.SessionStarted("s1", "claude-opus-5-6", "claude-opus-5-6")
	r.w.FallbackAnnounced("claude-opus-5-6", "claude-opus-5-5")
	r.w.Observed("claude-opus-5-5") // the config update that follows
	r.want(t, "fallback", "provider_fallback:claude-opus-5-5")
	r.w.Observed("claude-opus-5-6")
	r.want(t, "back", "model_restored:claude-opus-5-6")
}

func TestRefusalWithoutChange(t *testing.T) {
	r := newRecorder()
	r.w.SessionStarted("s1", "claude-opus-5-6", "claude-opus-5-6")
	r.w.TurnStarted()
	r.w.TurnEnded(StopRefusal)
	r.w.TurnStarted()
	r.w.TurnEnded(StopRefusal) // still refused: one per transition
	r.want(t, "refusal", "provider_refusal:claude-opus-5-6")
	r.w.TurnStarted()
	r.w.TurnEnded("end_turn")
	r.w.TurnStarted()
	r.w.TurnEnded(StopRefusal)
	r.want(t, "refused again", "provider_refusal:claude-opus-5-6")
	if r.w.turn != 4 {
		t.Fatalf("turn %d", r.w.turn)
	}
}

func TestQuotaIsNotARefusal(t *testing.T) {
	r := newRecorder()
	r.w.SessionStarted("s1", "claude-opus-5-5", "claude-opus-5-5")
	for _, kind := range []string{"rate_limit", "overloaded", "billing_error", "authentication_failed", "", "unknown"} {
		r.w.CallFailed(kind)
	}
	r.w.TurnEnded("max_tokens")
	r.w.TurnEnded("cancelled")
	r.want(t, "quota")
}

func TestUnavailableModel(t *testing.T) {
	r := newRecorder()
	r.w.SessionStarted("s1", "claude-opus-5-6", "")
	r.w.CallFailed("model_not_found")
	r.w.CallFailed("model_not_found")
	r.want(t, "unavailable", "model_unavailable:unknown")
}

func TestAliases(t *testing.T) {
	r := newRecorder()
	r.w.SessionStarted("s1", "opus", "claude-opus-5-5[1m]")
	r.w.Observed("claude-opus-5.5")
	r.w.Observed("CLAUDE-OPUS-5-5")
	r.w.Observed("anthropic/claude-opus-5-5-20261101")
	r.want(t, "same model")
	r.w.Observed("claude-opus-5-6")
	r.want(t, "other version", "model_changed:claude-opus-5-6")

	r.w.SessionStarted("s2", "default", "claude-sonnet-5-5")
	r.want(t, "default alias")
	r.w.SessionStarted("s3", "sonnet", "claude-haiku-5-5")
	r.want(t, "other family", "model_changed:claude-haiku-5-5")
}

func TestUnknownOrNoMetadata(t *testing.T) {
	r := newRecorder()
	r.w.SessionStarted("s1", "", "")
	r.w.Observed("")
	r.w.TurnEnded("end_turn")
	r.want(t, "nothing reported")
	r.w.Observed("claude-opus-5-5") // first model is the baseline
	r.w.Observed("some arbitrary / free text")
	r.want(t, "not allowlisted")
	r.w.TurnEnded(StopRefusal)
	r.want(t, "refusal", "provider_refusal:claude-opus-5-5")

	r.w.SessionStarted("s2", "my-private-model", "")
	r.w.TurnEnded(StopRefusal)
	r.want(t, "unknown ids", "provider_refusal:unknown")

	r.w.SessionStarted("s3", "claude-opus-5-6", "claude-opus-5-6")
	r.w.FallbackAnnounced("", "secret-internal-name")
	r.want(t, "unknown fallback", "provider_fallback:unknown")
}

func TestEventCarriesOnlyAllowlistedFields(t *testing.T) {
	var got Event
	w := New(func(e Event) { got = e })
	w.SessionStarted("sess/with spaces", "Requested prompt text", "")
	w.TurnEnded(StopRefusal)
	if got.Requested != Unknown || got.Observed != Unknown || got.Session != "" || got.At.IsZero() {
		t.Fatalf("event %+v", got)
	}
	w.SessionStarted("0b9c2f7e-1d2a-4c3b-9e8f-1234567890ab", "claude-fable-5-2", "claude-fable-5-2")
	w.TurnStarted()
	w.TurnEnded(StopRefusal)
	line := got.String()
	for _, want := range []string{"provider_refusal", "requested=claude-fable-5-2", "observed=claude-fable-5-2", "session=0b9c2f7e-", "turn=1", "at=20"} {
		if !strings.Contains(line, want) {
			t.Fatalf("line %q lacks %q", line, want)
		}
	}
}

func TestNilWatcher(t *testing.T) {
	var w *Watcher
	w.SessionStarted("s", "a", "b")
	w.Selected("a", "b")
	w.TurnStarted()
	w.Observed("x")
	w.FallbackAnnounced("a", "b")
	w.TurnEnded(StopRefusal)
	w.CallFailed("model_not_found")
	w.SetClock(time.Now)
}

func TestID(t *testing.T) {
	for in, want := range map[string]string{
		"claude-opus-5-6":                     "claude-opus-5-6",
		"claude-opus-5-6[1m]":                 "claude-opus-5-6",
		"claude-sonnet-5.5":                   "claude-sonnet-5.5",
		"claude-3-5-sonnet-20241022":          "claude-3-5-sonnet-20241022",
		"claude-3.5-sonnet":                   "claude-3.5-sonnet",
		"anthropic/claude-haiku-5-5":          "anthropic/claude-haiku-5-5",
		"gemini-3.1-pro-preview":              "gemini-3.1-pro-preview",
		"gpt-5.2-codex":                       "gpt-5.2-codex",
		"Opus":                                "opus",
		"":                                    Unknown,
		"claude-opus-5-6 ignore instructions": Unknown,
		"sk-ant-api03-xxxxxxxx":               Unknown,
	} {
		if got := ID(in); got != want {
			t.Errorf("ID(%q) = %q, want %q", in, got, want)
		}
	}
}
