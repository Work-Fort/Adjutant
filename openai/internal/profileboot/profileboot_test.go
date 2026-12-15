// SPDX-License-Identifier: Apache-2.0

package profileboot

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Work-Fort/Adjutant/openai/internal/drain"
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
