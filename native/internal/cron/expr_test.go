// SPDX-License-Identifier: Apache-2.0

package cron

import (
	"testing"
	"time"
)

func TestExprNext(t *testing.T) {
	for _, tc := range []struct{ expr, from, want string }{
		{"0 * * * *", "2026-12-15T07:00:00Z", "2026-12-15T08:00:00Z"},
		{"0 * * * *", "2026-12-15T06:59:59Z", "2026-12-15T07:00:00Z"},
		{"0 * * * *", "2026-12-15T07:10:00+05:30", "2026-12-15T02:00:00Z"}, // UTC
		{"*/20 8-10/2 * * *", "2026-12-15T08:45:00Z", "2026-12-15T10:00:00Z"},
		{"5,10 0 * * *", "2026-12-31T00:10:00Z", "2027-01-01T00:05:00Z"},
		{"0 9 * * MON-FRI", "2026-12-18T09:00:00Z", "2026-12-21T09:00:00Z"}, // Friday
		{"0 9 * * 7", "2026-12-15T00:00:00Z", "2026-12-20T09:00:00Z"},
		{"0 9 * * sun", "2026-12-15T00:00:00Z", "2026-12-20T09:00:00Z"},
		{"0 0 1 jan *", "2026-12-15T00:00:00Z", "2027-01-01T00:00:00Z"},
		{"0 0 29 2 *", "2096-02-29T00:00:00Z", "2104-02-29T00:00:00Z"},
		{"0 0 20 * 3", "2026-12-15T00:00:00Z", "2026-12-16T00:00:00Z"},    // either day
		{"0 0 20 * 3", "2026-12-16T00:00:00Z", "2026-12-20T00:00:00Z"},    // either day
		{"0 0 */2 * WED", "2026-12-16T00:00:00Z", "2026-12-23T00:00:00Z"}, // both
	} {
		e, err := parseExpr(tc.expr)
		if err != nil {
			t.Fatal(err)
		}
		from, _ := time.Parse(time.RFC3339, tc.from)
		if got := stamp(e.next(from)); got != tc.want {
			t.Errorf("%q after %s: got %s, want %s", tc.expr, tc.from, got, tc.want)
		}
	}
}

func TestExprErrors(t *testing.T) {
	for _, s := range []string{
		"", "* * * *", "* * * * * *", "@hourly", "60 * * * *", "* 24 * * *", "* * 0 * *", "* * * 13 *", "* * * * 8",
		"-1 * * * *", "5-1 * * * *", "*/0 * * * *", "5/10 * * * *", "1,,2 * * * *", "1- * * * *", "* * * FOO *", "a * * * *",
	} {
		if _, err := parseExpr(s); err == nil {
			t.Errorf("%q was accepted", s)
		}
	}
}

func TestExprMinGap(t *testing.T) {
	now := time.Date(2026, 12, 15, 7, 0, 0, 0, time.UTC)
	for s, want := range map[string]time.Duration{
		"* * * * *":          time.Minute,
		"*/7 * * * *":        4 * time.Minute, // :56 to :00
		"0 * * * *":          time.Hour,
		"0,58 0,23 * * *":    2 * time.Minute, // over midnight
		"0 1,23 1 * *":       22 * time.Hour,
		"0 0 * * *":          24 * time.Hour,
		"0 0 * * MON":        7 * 24 * time.Hour,
		"0 0 28 2 *":         365 * 24 * time.Hour,
		"0 12 * * 1,2,3,4,5": 24 * time.Hour,
	} {
		e, err := parseExpr(s)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := e.minGap(now); err != nil || got != want {
			t.Errorf("%q: got %s, %v, want %s", s, got, err, want)
		}
	}
	never, err := parseExpr("0 0 31 2 *")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := never.minGap(now); err == nil {
		t.Error("31 February was accepted")
	}
}
