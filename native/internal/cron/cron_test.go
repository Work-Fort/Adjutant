// SPDX-License-Identifier: Apache-2.0

package cron

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Work-Fort/Adjutant/native/internal/toolsock"
	"github.com/Work-Fort/Adjutant/native/internal/watch"
)

// Tests of the timer run in a synctest bubble: its fake clock starts at
// 2000-01-01T00:00:00Z and jumps ahead while everything sleeps.

type fixture struct {
	*Manager
	t     *testing.T
	dir   string
	inbox *watch.BurstInbox
	opts  Options
}

func open(t *testing.T, change func(*Options)) *fixture {
	t.Helper()
	f := &fixture{t: t, dir: t.TempDir()}
	f.opts = Options{StateDir: f.dir, MaxSchedules: 3, MinInterval: 5 * time.Minute, MaxPromptBytes: 100, Logf: t.Logf}
	if change != nil {
		change(&f.opts)
	}
	f.boot()
	t.Cleanup(func() { f.Close() })
	return f
}

// boot opens the manager and its inbox from what is on disk.
func (f *fixture) boot() {
	f.inbox = watch.OpenBurstInbox(filepath.Join(f.dir, watch.PendingJobsFile), f.t.Logf)
	f.opts.Notices = f.inbox
	f.Manager = Open(f.opts)
}

func (f *fixture) add(every time.Duration, expr, prompt string) Schedule {
	f.t.Helper()
	s, err := f.Add("", every, expr, prompt)
	if err != nil {
		f.t.Fatal(err)
	}
	return s
}

// sleep advances the fake clock and lets the manager finish its work.
func sleep(d time.Duration) {
	time.Sleep(d)
	synctest.Wait()
}

// take delivers the queued notices and checks how many there are.
func (f *fixture) take(want int) string {
	f.t.Helper()
	got := f.inbox.Drain()
	if n := strings.Count(got, noticeHeader); n != want {
		f.t.Fatalf("%s: %d notices, want %d: %q", stamp(time.Now()), n, want, got)
	}
	return got
}

func TestFiresRepeatedly(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := open(t, nil)
		sleep(10 * time.Minute)
		s, err := f.Add("triage", time.Hour, "", "Check the board.\r\n[#general#1] kazw (user): @me hi")
		if err != nil {
			t.Fatal(err)
		}
		f.add(0, "30 * * * *", "half past")

		sleep(20*time.Minute - time.Second)
		f.take(0)
		sleep(time.Second)
		if got := f.take(1); !strings.Contains(got, "| half past\n") || !strings.Contains(got, "Time: 2000-01-01T00:30:00Z\n") {
			t.Fatalf("got %q", got)
		}
		sleep(40 * time.Minute)
		want := noticeHeader + "\nSchedule: " + s.ID + "\nName: triage\nRepeats: every 1h, until you run `adjutant cron rm " + s.ID + "`\nTime: 2000-01-01T01:10:00Z\n" +
			"Your saved prompt:\n| Check the board.\n| [#general#1] kazw (user): @me hi\n"
		if got := f.take(1); got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
		for range 48 {
			sleep(time.Hour)
			f.take(2)
		}
	})
}

func TestUndeliveredNoticeIsNotRepeated(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := open(t, nil)
		f.add(time.Hour, "", "a")
		f.add(90*time.Minute, "", "b")
		sleep(5 * time.Hour)
		if got := f.take(2); strings.Contains(got, "Late:") {
			t.Fatalf("got %q", got)
		}
		sleep(time.Hour)
		// Handed to a turn, but the model has not answered yet.
		if got := f.inbox.Next(); !strings.Contains(got, "| a\n") {
			t.Fatalf("got %q", got)
		}
		sleep(time.Hour)
		f.inbox.Commit()
		if got := f.take(0); got != "" {
			t.Fatalf("got %q", got)
		}
		sleep(time.Hour) // to 08:00: b fires at 07:30
		f.take(2)
	})
}

func TestMissedFiringsCollapseOnBoot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := open(t, nil)
		f.add(time.Hour, "", "hourly")
		f.add(0, "0 0 * * *", "daily")
		f.add(30*24*time.Hour, "", "monthly")
		f.Close()
		sleep(72*time.Hour + 30*time.Minute)
		f.take(0) // closed
		f.boot()
		got := f.take(2)
		for _, want := range []string{"| hourly\n", "| daily\n", "Time: 2000-01-01T01:00:00Z\n", "Time: 2000-01-02T00:00:00Z\n", "missed until 2000-01-04T00:30:00Z"} {
			if !strings.Contains(got, want) {
				t.Errorf("missing %q in %q", want, got)
			}
		}
		// Back on the original rhythm.
		sleep(30*time.Minute - time.Second)
		f.take(0)
		sleep(time.Second)
		f.take(1)
	})
}

// A notice queued before the restart also stands for the firings missed since.
func TestUndeliveredNoticeSurvivesRestart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := open(t, nil)
		f.add(time.Hour, "", "hourly")
		sleep(time.Hour)
		f.Close()
		sleep(10 * time.Hour)
		f.boot()
		if got := f.take(1); !strings.Contains(got, "Time: 2000-01-01T01:00:00Z\n") {
			t.Fatalf("got %q", got)
		}
		f.Close()
		f.boot()
		f.take(0)
		sleep(time.Hour)
		f.take(1)
	})
}

func TestRemove(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := open(t, nil)
		a, b := f.add(time.Hour, "", "a"), f.add(time.Hour, "", "b")
		sleep(time.Hour)
		if _, err := f.Remove(a.ID); err != nil {
			t.Fatal(err)
		}
		if got := f.take(1); !strings.Contains(got, b.ID) { // the queued reminder is withdrawn
			t.Fatalf("got %q", got)
		}
		if _, err := f.Remove(a.ID); err == nil {
			t.Fatal("removed twice")
		}
		f.Close()
		f.boot()
		sleep(time.Hour)
		if got := f.take(1); !strings.Contains(got, b.ID) {
			t.Fatalf("got %q", got)
		}
	})
}

// The clock may be set while the runner runs, or be wrong at boot.
func TestClockChanges(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var offset atomic.Int64
		f := open(t, func(o *Options) { o.Now = func() time.Time { return time.Now().Add(time.Duration(offset.Load())) } })
		f.add(0, "0 * * * *", "hourly")
		offset.Store(int64(24 * time.Hour)) // ahead: noticed within DefaultMaxWait
		sleep(DefaultMaxWait)
		f.take(1)
		offset.Store(0) // and back: does not stay silent for a day
		sleep(time.Hour)
		f.take(1)
		sleep(time.Hour)
		f.take(1)
	})
}

func TestLimits(t *testing.T) {
	f := open(t, nil)
	for _, tc := range []struct {
		name         string
		every        time.Duration
		expr, prompt string
		want         string
	}{
		{"", time.Minute, "", "p", "minimum is 5m"},
		{"", -time.Hour, "", "p", "minimum is 5m"},
		{"", 0, "*/4 * * * *", "p", "minimum is 5m"},
		{"", 0, "0 0 31 2 *", "p", "never fires"},
		{"", 0, "nonsense", "p", "five fields"},
		{"", 0, "", "p", "either"},
		{"", time.Hour, "0 * * * *", "p", "either"},
		{"", time.Hour, "", " \n", "empty"},
		{"", time.Hour, "", strings.Repeat("x", 101), "longer than 100 bytes"},
		{"a\nb", time.Hour, "", "p", "name"},
	} {
		if _, err := f.Add(tc.name, tc.every, tc.expr, tc.prompt); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%+v: got %v", tc, err)
		}
	}
	for range 3 {
		f.add(5*time.Minute, "", strings.Repeat("x", 100))
	}
	if _, err := f.Add("", time.Hour, "", "p"); err == nil || !strings.Contains(err.Error(), "limit 3") {
		t.Fatalf("got %v", err)
	}
	if _, err := f.Remove(f.List()[1].ID); err != nil {
		t.Fatal(err)
	}
	f.add(time.Hour, "", "fits again")
}

func TestDisabled(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := open(t, nil)
		s := f.add(time.Hour, "", "a")
		f.Close()
		f.opts.MaxSchedules = 0
		f.boot()
		sleep(3 * time.Hour)
		f.take(0)
		if _, err := f.Add("", time.Hour, "", "p"); err == nil || !strings.Contains(err.Error(), "disabled") {
			t.Fatalf("got %v", err)
		}
		if _, err := f.Remove(s.ID); err != nil {
			t.Fatal(err)
		}
	})
}

func TestStateFile(t *testing.T) {
	f := open(t, nil)
	path := filepath.Join(f.dir, StateFile)
	f.add(0, "0 9 * * MON-FRI", "a")
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("%v, %v", info, err)
	}
	want := f.List()[0]
	f.Close()
	f.boot()
	got := f.List()[0]
	got.expr, want.expr = nil, nil
	if got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	f.Close()

	// An unreadable file is kept for inspection and does not stop the runner.
	for _, bad := range []string{"{", "[null]", `[{"id":"x","next":"2000-01-01T00:00:00Z"}]`, `[{"id":"x","next":"2000-01-01T00:00:00Z","schedule":"0 0 31 2 *"}]`} {
		if err := os.WriteFile(path, []byte(bad), 0o600); err != nil {
			t.Fatal(err)
		}
		f.boot()
		if n := len(f.List()); n != 0 {
			t.Fatalf("%s: %d schedules", bad, n)
		}
		f.Close()
	}
	if kept, _ := filepath.Glob(path + ".unreadable-*"); len(kept) != 4 {
		t.Fatalf("kept %v", kept)
	}
}

// Nothing changes if the schedules cannot be saved.
func TestFailedSave(t *testing.T) {
	f := open(t, nil)
	s := f.add(time.Hour, "", "a")
	path := f.path
	f.path = filepath.Join(path, "below-a-file")
	if _, err := f.Add("", time.Hour, "", "b"); err == nil {
		t.Fatal("add succeeded")
	}
	if _, err := f.Remove(s.ID); err == nil {
		t.Fatal("rm succeeded")
	}
	if list := f.List(); len(list) != 1 || list[0].ID != s.ID {
		t.Fatalf("got %+v", list)
	}
}

func TestCLI(t *testing.T) {
	f := open(t, nil)
	getenv := func(k string) string {
		return map[string]string{"ADJUTANT_STATE_DIR": f.dir, toolsock.EnvPath: filepath.Join(f.dir, "run", "adjutant-tools.sock")}[k]
	}
	cli := func(args ...string) (int, string, string) {
		var out, errOut bytes.Buffer
		code := RunCLI(args, getenv, &out, &errOut)
		return code, out.String(), errOut.String()
	}
	if code, _, errOut := cli("list"); code != 1 || !strings.Contains(errOut, "unreachable") {
		t.Fatalf("without a runner: %d %q", code, errOut)
	}
	srv, err := toolsock.Serve(toolsock.Options{Path: toolsock.ClientPath(getenv), MakeDir: true, AllowedUIDs: []int{os.Geteuid()}, OwnerUID: -1, OwnerGID: -1, Handlers: map[string]toolsock.Handler{Action: f.Handle}})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	if code, out, _ := cli("list"); code != 0 || out != "no schedules\n" {
		t.Fatalf("empty list: %d %q", code, out)
	}
	code, out, errOut := cli("add", "--name", "triage", "--schedule", " 0  * * * * ", "--", "check", "the\nboard")
	id := strings.TrimSpace(out)
	if code != 0 || !strings.HasPrefix(id, "cron-") || !strings.Contains(errOut, "0 * * * * (UTC)") {
		t.Fatalf("add: %d %q %q", code, out, errOut)
	}
	if s := f.List()[0]; s.Prompt != "check the\nboard" || s.Name != "triage" || s.Expr != "0 * * * *" {
		t.Fatalf("got %+v", s)
	}
	if code, _, errOut := cli("add", "--every", "90m", "--", "b"); code != 0 || !strings.Contains(errOut, "every 1h30m") {
		t.Fatalf("add: %d %q", code, errOut)
	}
	if code, out, _ := cli("list"); code != 0 || !strings.Contains(out, id) || !strings.Contains(out, "check the board") || strings.Count(out, "\n") != 3 {
		t.Fatalf("list: %d %q", code, out)
	}
	if code, _, errOut := cli("add", "--every", "1s", "--", "b"); code != 1 || !strings.Contains(errOut, "minimum") {
		t.Fatalf("add: %d %q", code, errOut)
	}
	if code, out, _ := cli("rm", id); code != 0 || out != id+" removed\n" {
		t.Fatalf("rm: %d %q", code, out)
	}
	if code, _, errOut := cli("rm", id); code != 1 || !strings.Contains(errOut, "no such schedule") {
		t.Fatalf("rm: %d %q", code, errOut)
	}
	if code, out, _ := cli("--help"); code != 0 || out != usage {
		t.Fatalf("help: %d", code)
	}
	for _, args := range [][]string{
		{}, {"remove", id}, {"list", "x"}, {"rm"}, {"add"},
		{"add", "--every", "1h"},
		{"add", "--every", "1h", "prompt"},
		{"add", "--every", "1h", "--", " "},
		{"add", "--every", "1d", "--", "p"},
		{"add", "--every", "-1h", "--", "p"},
		{"add", "--", "p"},
		{"add", "--every", "1h", "--schedule", "0 * * * *", "--", "p"},
		slices.Concat([]string{"add", "--schedule"}, strings.Fields("0 * * * *"), []string{"--", "p"}),
	} {
		if code, _, _ := cli(args...); code != 2 {
			t.Errorf("%q: exit code %d, want 2", args, code)
		}
	}
	if n := len(f.List()); n != 1 {
		t.Fatalf("%d schedules left", n)
	}
}

func (f *fixture) once(at time.Time, prompt string) Schedule {
	f.t.Helper()
	s, err := f.AddOnce("", at, prompt)
	if err != nil {
		f.t.Fatal(err)
	}
	return s
}

func TestOneShotFiresOnceAndIsGone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := open(t, nil)
		s, err := f.AddOnce("ping", time.Now().Add(10*time.Minute), "look at #flow")
		if err != nil {
			t.Fatal(err)
		}
		if list := f.List(); len(list) != 1 || !list[0].Once() || !list[0].Next.Equal(list[0].At) {
			t.Fatalf("got %+v", list)
		}
		sleep(10*time.Minute - time.Second)
		f.take(0)
		sleep(time.Second)
		want := noticeHeader + "\nSchedule: " + s.ID + "\nName: ping\nOnce: this reminder does not repeat and is removed now\nTime: 2000-01-01T00:10:00Z\n" +
			"Your saved prompt:\n| look at #flow\n"
		if got := f.take(1); got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
		if list := f.List(); len(list) != 0 {
			t.Fatalf("still listed: %+v", list)
		}
		if _, err := f.Remove(s.ID); err == nil {
			t.Fatal("removed a fired one-time reminder")
		}
		sleep(48 * time.Hour)
		f.take(0)
		f.Close()
		f.boot()
		if n := len(f.List()); n != 0 {
			t.Fatalf("%d schedules after a restart", n)
		}
		sleep(time.Hour)
		f.take(0)
	})
}

func TestOneShotSurvivesRestart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := open(t, nil)
		f.once(time.Now().Add(time.Hour), "later")
		f.add(time.Hour, "", "hourly")
		sleep(30 * time.Minute)
		f.Close()
		sleep(time.Minute)
		f.boot()
		f.take(0)
		if n := len(f.List()); n != 2 {
			t.Fatalf("%d schedules", n)
		}
		sleep(29 * time.Minute)
		if got := f.take(2); !strings.Contains(got, "| later\n") || strings.Contains(got, "Late:") {
			t.Fatalf("got %q", got)
		}
		if list := f.List(); len(list) != 1 || list[0].Once() {
			t.Fatalf("got %+v", list)
		}
	})
}

func TestMissedOneShotFiresOnceOnBoot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := open(t, nil)
		s := f.once(time.Now().Add(time.Hour), "missed")
		f.Close()
		sleep(5 * time.Hour)
		f.boot()
		if n := len(f.List()); n != 0 {
			t.Fatalf("%d schedules", n)
		}
		// Not delivered yet: another boot does not queue it again.
		f.Close()
		f.boot()
		got := f.take(1)
		for _, want := range []string{s.ID, "| missed\n", "Time: 2000-01-01T01:00:00Z\n", "Late: the runner was not running then.\n"} {
			if !strings.Contains(got, want) {
				t.Errorf("missing %q in %q", want, got)
			}
		}
		sleep(24 * time.Hour)
		f.take(0)
	})
}

// After a crash between queueing the notice and saving the removal, the next
// boot removes the reminder without queueing it again.
func TestOneShotQueuedBeforeCrash(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := open(t, nil)
		f.once(time.Now().Add(time.Hour), "once")
		saved, err := os.ReadFile(filepath.Join(f.dir, StateFile))
		if err != nil {
			t.Fatal(err)
		}
		sleep(time.Hour)
		f.Close()
		if err := os.WriteFile(filepath.Join(f.dir, StateFile), saved, 0o600); err != nil {
			t.Fatal(err)
		}
		f.boot()
		f.take(1)
		if n := len(f.List()); n != 0 {
			t.Fatalf("%d schedules", n)
		}
	})
}

func TestOneShotLimits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := open(t, nil)
		now := time.Now()
		for _, at := range []time.Time{now.Add(-time.Hour), now, now.Add(MinLead - time.Second)} {
			if _, err := f.AddOnce("", at, "p"); err == nil || !strings.Contains(err.Error(), "at least 1m ahead") {
				t.Errorf("%s: got %v", at, err)
			}
		}
		if _, err := f.AddOnce("", now.Add(time.Hour), " "); err == nil || !strings.Contains(err.Error(), "empty") {
			t.Errorf("got %v", err)
		}
		f.once(now.Add(MinLead), "exactly the minimum")
		f.once(now.Add(time.Hour), "b")
		f.add(time.Hour, "", "c")
		if _, err := f.AddOnce("", now.Add(time.Hour), "d"); err == nil || !strings.Contains(err.Error(), "limit 3") {
			t.Fatalf("got %v", err)
		}
		sleep(MinLead)
		f.take(1)
		f.once(time.Now().Add(time.Hour), "fits again")
	})
}

func TestOneShotStateFile(t *testing.T) {
	f := open(t, nil)
	path := filepath.Join(f.dir, StateFile)
	f.once(time.Now().Add(time.Hour), "a")
	want := f.List()[0]
	f.Close()
	f.boot()
	if got := f.List(); len(got) != 1 || got[0] != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	f.Close()
	bad := `[{"id":"x","next":"2000-01-01T00:00:00Z","at":"2000-01-01T00:00:00Z","every":60000000000}]`
	if err := os.WriteFile(path, []byte(bad), 0o600); err != nil {
		t.Fatal(err)
	}
	f.boot()
	if n := len(f.List()); n != 0 {
		t.Fatalf("%d schedules", n)
	}
}

func TestOneShotCLI(t *testing.T) {
	f := open(t, nil)
	getenv := func(k string) string {
		return map[string]string{"ADJUTANT_STATE_DIR": f.dir, toolsock.EnvPath: filepath.Join(f.dir, "run", "adjutant-tools.sock")}[k]
	}
	cli := func(args ...string) (int, string, string) {
		var out, errOut bytes.Buffer
		code := RunCLI(args, getenv, &out, &errOut)
		return code, out.String(), errOut.String()
	}
	srv, err := toolsock.Serve(toolsock.Options{Path: toolsock.ClientPath(getenv), MakeDir: true, AllowedUIDs: []int{os.Geteuid()}, OwnerUID: -1, OwnerGID: -1, Handlers: map[string]toolsock.Handler{Action: f.Handle}})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	start := time.Now().UTC()
	code, out, errOut := cli("add", "--name", "soon", "--in", "20m", "--", "check", "CI")
	inID := strings.TrimSpace(out)
	if code != 0 || !strings.HasPrefix(inID, "cron-") || !strings.Contains(errOut, "Scheduled once at") {
		t.Fatalf("add --in: %d %q %q", code, out, errOut)
	}
	s := f.List()[0]
	if !s.Once() || s.At.Before(start.Add(20*time.Minute)) || s.At.After(time.Now().Add(20*time.Minute)) || s.Name != "soon" {
		t.Fatalf("got %+v", s)
	}

	at := time.Date(2999, 1, 2, 17, 4, 5, 0, time.FixedZone("", 2*3600))
	code, out, errOut = cli("add", "--at", at.Format(time.RFC3339), "--", "far")
	atID := strings.TrimSpace(out)
	if code != 0 || !strings.Contains(errOut, "2999-01-02T15:04:05Z") {
		t.Fatalf("add --at: %d %q %q", code, out, errOut)
	}
	if s := f.List()[1]; !s.At.Equal(at) || s.At.Location() != time.UTC {
		t.Fatalf("got %+v", s)
	}
	code, out, _ = cli("list")
	if code != 0 || !strings.Contains(out, atID+"  -     once     2999-01-02T15:04:05Z") || !strings.Contains(out, inID) {
		t.Fatalf("list: %d %q", code, out)
	}
	if code, out, _ := cli("rm", atID); code != 0 || out != atID+" removed\n" {
		t.Fatalf("rm: %d %q", code, out)
	}

	// Checked by the runner as well, with its own clock.
	if _, err := f.Handle([]byte(`{"op":"add","in":1000000000,"prompt":"p"}`)); err == nil || !strings.Contains(err.Error(), "at least 1m ahead") {
		t.Fatalf("got %v", err)
	}
	if _, err := f.Handle([]byte(`{"op":"add","in":3600000000000,"at":"2999-01-01T00:00:00Z","prompt":"p"}`)); err == nil {
		t.Fatal("accepted --in with --at")
	}

	cliNow = func() time.Time { return time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC) }
	t.Cleanup(func() { cliNow = time.Now })
	for _, args := range [][]string{
		{"add", "--in", "59s", "--", "p"},
		{"add", "--in", "0", "--", "p"},
		{"add", "--in", "-5m", "--", "p"},
		{"add", "--in", "1d", "--", "p"},
		{"add", "--at", "2029-12-31T23:00:00Z", "--", "p"},
		{"add", "--at", "2030-01-01T00:00:59Z", "--", "p"},
		{"add", "--at", "2030-01-01 02:00:00", "--", "p"},
		{"add", "--at", "tomorrow", "--", "p"},
		{"add", "--at", "2030-01-01T02:00:00Z"},
		{"add", "--in", "1h", "--at", "2030-01-01T02:00:00Z", "--", "p"},
		{"add", "--in", "1h", "--every", "1h", "--", "p"},
		{"add", "--at", "2030-01-01T02:00:00Z", "--schedule", "0 * * * *", "--", "p"},
	} {
		if code, _, _ := cli(args...); code != 2 {
			t.Errorf("%q: exit code %d, want 2", args, code)
		}
	}
	if n := len(f.List()); n != 1 {
		t.Fatalf("%d schedules left", n)
	}
	if req, err := parseArgs([]string{"add", "--at", "2030-01-01T00:01:00Z", "--", "p"}, cliNow()); err != nil || !req.At.Equal(cliNow().Add(MinLead)) {
		t.Fatalf("exactly 1m ahead: %+v %v", req, err)
	}
}

// healthLog collects what Options.Health reports; "" = healthy.
type healthLog struct {
	mu  sync.Mutex
	got []string
}

func (h *healthLog) report(err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if err == nil {
		h.got = append(h.got, "")
		return
	}
	h.got = append(h.got, err.Error())
}

func (h *healthLog) count() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.got)
}

func (h *healthLog) last(t *testing.T, want string) {
	t.Helper()
	h.mu.Lock()
	defer h.mu.Unlock()
	got := ""
	if len(h.got) > 0 {
		got = h.got[len(h.got)-1]
	}
	if (want == "") != (got == "") || !strings.Contains(got, want) {
		t.Fatalf("health %q, want %q", h.got, want)
	}
}

func TestHealthOfLoadAndSave(t *testing.T) {
	var h healthLog
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, StateFile), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	f := &fixture{t: t, dir: dir}
	f.opts = Options{StateDir: dir, MaxSchedules: 3, MinInterval: 5 * time.Minute, MaxPromptBytes: 100, Logf: t.Logf, Health: h.report}
	f.boot()
	t.Cleanup(func() { f.Close() })
	h.last(t, "could not be loaded")
	s := f.add(time.Hour, "", "a") // a good save clears it
	h.last(t, "")

	path := f.path
	f.path = filepath.Join(path, "below-a-file")
	if _, err := f.Remove(s.ID); err == nil {
		t.Fatal("rm succeeded")
	}
	h.last(t, "saving the schedules failed")
	f.path = path
	f.add(time.Hour, "", "b")
	h.last(t, "")
	if h.count() != 4 {
		t.Fatalf("health reported %q, want one call per change", h.got)
	}
}

// blockingNotices holds Push while block is set, until release is closed.
type blockingNotices struct {
	Notices
	block   *atomic.Bool
	release chan struct{}
}

func (b blockingNotices) Push(n string) {
	if b.block.Load() {
		<-b.release
	}
	b.Notices.Push(n)
}

func TestHealthOfStuckTimer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var h healthLog
		var block atomic.Bool
		release := make(chan struct{})
		dir := t.TempDir()
		inbox := watch.OpenBurstInbox(filepath.Join(dir, watch.PendingJobsFile), t.Logf)
		m := Open(Options{
			StateDir: dir, MaxSchedules: 3, MinInterval: 5 * time.Minute, MaxPromptBytes: 100, Logf: t.Logf,
			Notices: blockingNotices{Notices: inbox, block: &block, release: release},
			Health:  h.report,
		})
		defer m.Close()
		if _, err := m.Add("", 5*time.Minute, "", "a"); err != nil {
			t.Fatal(err)
		}
		block.Store(true)
		sleep(5*time.Minute + time.Second) // the firing blocks
		if h.count() != 0 {
			t.Fatalf("health %q right after the firing blocked", h.got)
		}
		sleep(stuckAfter * DefaultMaxWait)
		h.last(t, "schedule timer has not run since")
		block.Store(false)
		close(release)
		synctest.Wait()
		h.last(t, "")
		if n := strings.Count(inbox.Drain(), noticeHeader); n != 1 {
			t.Fatalf("%d notices", n)
		}
	})
}
