// SPDX-License-Identifier: Apache-2.0

package profileboot

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Work-Fort/Adjutant/native/internal/drain"
)

func TestFailedBacksOffAndReturnsOnNewRevision(t *testing.T) {
	current := int64(1)
	var delays []time.Duration
	notices := 0
	w := &Waiter{
		Ctl:      drain.NewController(drain.Options{}),
		Poll:     func(context.Context) (int64, error) { return current, nil },
		Notify:   func(context.Context) error { notices++; return nil },
		StateDir: t.TempDir(),
		Interval: 10 * time.Millisecond,
		Logf:     func(string, ...any) {},
	}
	fail := func(revision int64) {
		w.Failed(t.Context(), revision, 0, errors.New("x"), 40*time.Millisecond)
		delays = append(delays, w.delay/time.Millisecond)
	}
	for range 4 {
		fail(1)
	}
	current = 2
	fail(2)
	want := []time.Duration{10, 20, 40, 40, 10}
	for i := range want {
		if delays[i] != want[i] {
			t.Fatalf("delays %v, want %v", delays, want)
		}
	}
	if notices != 2 {
		t.Fatalf("%d notices, want one per revision", notices)
	}

	w.delay, current = time.Hour, 3
	started := time.Now()
	w.Failed(t.Context(), 2, 0, errors.New("x"), time.Hour)
	if d := time.Since(started); d > 10*time.Second {
		t.Fatalf("a new revision was noticed after %s", d)
	}
}

func TestNoticeChannel(t *testing.T) {
	for _, tc := range []struct{ override, id, handle, want string }{
		{"", "widget-dev", "", "widget"},
		{"", "big-widget-lead", "other", "big-widget"},
		{"", "ag_123", "widget", "widget"},
		{"", "ag_123", "", ""},
		{"#ops", "widget-dev", "", "ops"},
		{"none", "widget-dev", "widget", ""},
	} {
		if got := NoticeChannel(tc.override, tc.id, tc.handle); got != tc.want {
			t.Errorf("%+v: got %q", tc, got)
		}
	}
}

func TestSanitize(t *testing.T) {
	got := Sanitize(errors.New("a\n b sk-ant-api03-Zz_9 Bearer abc.def http://u:p@host/ task-list " + strings.Repeat("é", 400)))
	if !strings.HasPrefix(got, "a b [redacted] [redacted] http:[redacted]host/ task-list é") {
		t.Errorf("got %q", got)
	}
	if n := len([]rune(got)); n != maxErrorLength+1 {
		t.Errorf("%d characters", n)
	}
}

func TestSanitizeDetail(t *testing.T) {
	for in, want := range map[string]string{
		"Incorrect API key provided: abcd****wxyz. See docs":    "Incorrect API key provided: [redacted] See docs",
		"Incorrect API key provided: sk-proj-ab****wxyz. See":   "Incorrect API key provided: [redacted] See",
		`401 {"api_key":"zzz","model":"m"}`:                     `401 {"api_key":"[redacted]","model":"m"}`,
		`Post "http://u:p@host/v1?key=abc&x=1": refused`:        `Post "http:[redacted]host/v1?key=[redacted]&x=1": refused`,
		"Authorization: Bearer abc.def refused":                 "Authorization: [redacted] refused",
		"push with ghp_abc123 and refresh 1//0gAbc-d":           "push with [redacted] and refresh [redacted]",
		"key plain-known-key refused, k stays":                  "key [redacted] refused, k stays",
		"API key not valid. Please pass a valid API key.":       "API key not valid. Please pass a valid API key.",
		"token limit reached: the turn used 200000 of 200000\n": "token limit reached: the turn used 200000 of 200000",
	} {
		if got := SanitizeDetail(errors.New(in), "", "k", "plain-known-key"); got != want {
			t.Errorf("SanitizeDetail(%q) = %q, want %q", in, got, want)
		}
	}
	// A secret is removed before the text is cut.
	long := strings.Repeat("x", maxErrorLength-5) + " plain-known-key"
	if got := SanitizeDetail(errors.New(long), "plain-known-key"); strings.Contains(got, "plai") {
		t.Errorf("part of a secret is left: %q", got)
	}
}
