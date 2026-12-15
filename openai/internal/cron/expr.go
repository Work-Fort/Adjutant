// SPDX-License-Identifier: Apache-2.0

package cron

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// horizonDays covers the longest gap between two leap days (2096 to 2104).
const horizonDays = 8*366 + 1

const minutesPerDay = 24 * 60

// expr is a parsed five-field cron expression, evaluated in UTC.
type expr struct {
	minutes          []int // of the day, ascending
	dom, month, dow  uint64
	domStar, dowStar bool
}

var (
	monthNames = []string{"", "JAN", "FEB", "MAR", "APR", "MAY", "JUN", "JUL", "AUG", "SEP", "OCT", "NOV", "DEC"}
	dayNames   = []string{"SUN", "MON", "TUE", "WED", "THU", "FRI", "SAT"}
)

func parseExpr(s string) (*expr, error) {
	fields := strings.Fields(s)
	if len(fields) != 5 {
		return nil, fmt.Errorf("invalid schedule %q: want five fields (minute hour day-of-month month day-of-week)", s)
	}
	var sets [5]uint64
	for i, f := range []struct {
		name     string
		min, max int
		names    []string
	}{
		{"minute", 0, 59, nil},
		{"hour", 0, 23, nil},
		{"day-of-month", 1, 31, nil},
		{"month", 1, 12, monthNames},
		{"day-of-week", 0, 7, dayNames},
	} {
		set, err := parseField(fields[i], f.min, f.max, f.names)
		if err != nil {
			return nil, fmt.Errorf("invalid schedule %q: %s: %w", s, f.name, err)
		}
		sets[i] = set
	}
	e := &expr{
		dom: sets[2], month: sets[3], dow: sets[4],
		domStar: strings.HasPrefix(fields[2], "*"), dowStar: strings.HasPrefix(fields[4], "*"),
	}
	if e.dow&(1<<7) != 0 { // 7 is Sunday too
		e.dow |= 1
	}
	for m := range minutesPerDay {
		if sets[1]&(1<<(m/60)) != 0 && sets[0]&(1<<(m%60)) != 0 {
			e.minutes = append(e.minutes, m)
		}
	}
	return e, nil
}

// parseField parses a comma-separated list of *, N, N-M, */S and N-M/S.
func parseField(field string, lo, hi int, names []string) (uint64, error) {
	value := func(s string) (int, error) {
		for i, name := range names {
			if name != "" && strings.EqualFold(s, name) {
				return i, nil
			}
		}
		n, err := strconv.ParseUint(s, 10, 8)
		if err != nil || int(n) < lo || int(n) > hi {
			return 0, fmt.Errorf("%q is not in %d-%d", s, lo, hi)
		}
		return int(n), nil
	}
	var set uint64
	for part := range strings.SplitSeq(field, ",") {
		span, stepText, hasStep := strings.Cut(part, "/")
		first, last, isRange := strings.Cut(span, "-")
		from, to, step := lo, hi, 1
		var err error
		if span != "*" {
			if from, err = value(first); err != nil {
				return 0, err
			}
			to = from
			if isRange {
				if to, err = value(last); err != nil {
					return 0, err
				}
			}
			if to < from {
				return 0, fmt.Errorf("range %q runs backwards", span)
			}
		}
		if hasStep {
			if span != "*" && !isRange {
				return 0, fmt.Errorf("%q: a step needs * or a range", part)
			}
			if step, err = strconv.Atoi(stepText); err != nil || step < 1 {
				return 0, fmt.Errorf("invalid step in %q", part)
			}
			step = min(step, hi+1)
		}
		for n := from; n <= to; n += step {
			set |= 1 << n
		}
	}
	return set, nil
}

// onDay reports whether e fires on the day of t. As in other crons, a day needs
// to match only one of day-of-month and day-of-week if both are restricted.
func (e *expr) onDay(t time.Time) bool {
	dom, dow := e.dom&(1<<t.Day()) != 0, e.dow&(1<<t.Weekday()) != 0
	if e.month&(1<<t.Month()) == 0 {
		return false
	}
	if e.domStar || e.dowStar {
		return dom && dow
	}
	return dom || dow
}

// next returns the first firing after t, or the zero time if there is none.
func (e *expr) next(t time.Time) time.Time {
	t = t.UTC()
	day := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
	for range horizonDays {
		if e.onDay(day) {
			for _, m := range e.minutes {
				if at := day.Add(time.Duration(m) * time.Minute); at.After(t) {
					return at
				}
			}
		}
		day = day.AddDate(0, 0, 1)
	}
	return time.Time{}
}

// minGap returns the shortest time between two firings after t.
func (e *expr) minGap(t time.Time) (time.Duration, error) {
	first := e.next(t)
	if first.IsZero() {
		return 0, errors.New("the schedule never fires")
	}
	gap := horizonDays * minutesPerDay
	for i := 1; i < len(e.minutes); i++ {
		gap = min(gap, e.minutes[i]-e.minutes[i-1])
	}
	// From the last firing of one day to the first one of the next matching day.
	overnight := e.minutes[0] - e.minutes[len(e.minutes)-1]
	previous := 0
	for i := 1; i <= horizonDays; i++ {
		if e.onDay(first.AddDate(0, 0, i)) {
			gap = min(gap, (i-previous)*minutesPerDay+overnight)
			previous = i
		}
	}
	return time.Duration(gap) * time.Minute, nil
}
