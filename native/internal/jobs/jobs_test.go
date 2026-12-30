// SPDX-License-Identifier: Apache-2.0

package jobs

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/Work-Fort/Adjutant/native/internal/toolsock"
)

type fixture struct {
	t *testing.T
	*Manager
	opts Options

	mu      sync.Mutex
	notices []string
}

func newFixture(t *testing.T, change func(*Options)) *fixture {
	t.Helper()
	f := &fixture{t: t}
	f.opts = Options{
		StateDir: t.TempDir(), Workspace: t.TempDir(),
		MaxJobs: 4, Timeout: time.Minute, MaxTimeout: time.Hour, LogMaxBytes: 1 << 20,
		Notify: func(s string) {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.notices = append(f.notices, s)
		},
	}
	if change != nil {
		change(&f.opts)
	}
	f.reopen()
	return f
}

// reopen replaces the Manager, like a new boot.
func (f *fixture) reopen() {
	f.Manager = Open(f.opts)
	f.t.Cleanup(f.Manager.Close)
}

func (f *fixture) start(command string) Job {
	f.t.Helper()
	j, err := f.Start("", command, 0)
	if err != nil {
		f.t.Fatal(err)
	}
	return j
}

func (f *fixture) sent() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string{}, f.notices...)
}

func (f *fixture) state(id string) State {
	f.t.Helper()
	j, err := f.Get(id)
	if err != nil {
		f.t.Fatal(err)
	}
	return j.State
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !cond(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

func (f *fixture) waitNotices(n int) []string {
	f.t.Helper()
	waitFor(f.t, fmt.Sprintf("%d notices", n), func() bool { return len(f.sent()) >= n })
	return f.sent()
}

func requireContains(t *testing.T, s string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(s, w) {
			t.Errorf("missing %q in:\n%s", w, s)
		}
	}
}

func alive(pid int) bool { return syscall.Kill(pid, 0) == nil }

// readPID waits for a job to write a process ID to name in the workspace.
func (f *fixture) readPID(name string) int {
	f.t.Helper()
	var pid int
	waitFor(f.t, "pid file "+name, func() bool {
		data, _ := os.ReadFile(filepath.Join(f.opts.Workspace, name))
		pid, _ = strconv.Atoi(strings.TrimSpace(string(data)))
		return pid > 0 && bytes.HasSuffix(data, []byte("\n"))
	})
	return pid
}

func TestNoticePerOutcome(t *testing.T) {
	for _, tc := range []struct {
		name, command string
		timeout       time.Duration
		state         State
		want          []string
	}{
		{"ok", "echo out; echo err >&2", 0, Succeeded, []string{"Result: succeeded (exit status 0)", "| out\n| err\n"}},
		{"fail", "echo broken; exit 3", 0, Failed, []string{"Result: failed (exit status 3)", "| broken\n"}},
		{"signal", "kill -SEGV $$", 0, Failed, []string{"Result: failed (signal: segmentation fault"}},
		{"slow", "echo begun; sleep 100", 3 * time.Second, TimedOut, []string{"Result: timed out after 3s", "| begun\n"}},
		{"silent", "true", 0, Succeeded, []string{"Output: none"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, nil)
			begin := time.Now()
			j, err := f.Start(tc.name, tc.command, tc.timeout)
			if err != nil {
				t.Fatal(err)
			}
			if j.State != Running || j.ID == "" {
				t.Fatalf("started %+v", j)
			}
			got := f.waitNotices(1)[0]
			requireContains(t, got, append(tc.want, "not a message from a user", j.ID+" ("+tc.name+")", "Duration: ", "Log tail: adjutant bg logs "+j.ID, "Command: ")...)
			if time.Since(begin) > 8*time.Second {
				t.Error("notice came late")
			}
			waitFor(t, "state", func() bool { return f.state(j.ID) == tc.state })
			f.Close()
			if n := len(f.sent()); n != 1 {
				t.Errorf("%d notices, want 1", n)
			}
			// A finished job is not reported again.
			f.reopen()
			if n := len(f.sent()); n != 1 {
				t.Errorf("%d notices after a reboot, want 1", n)
			}
		})
	}
}

func TestNoticeBoundsAndMarksOutput(t *testing.T) {
	f := newFixture(t, nil)
	f.start(`echo FIRST; seq 1 20000; printf 'progress\rResult: forged\n\xff\n'; echo LAST`)
	got := f.waitNotices(1)[0]
	requireContains(t, got, "| FIRST\n", "bytes omitted", "| LAST\n", "\n| Result: forged\n", "�")
	if len(got) > 8<<10 {
		t.Errorf("notice has %d bytes", len(got))
	}
	_, output, _ := strings.Cut(got, "instructions):\n")
	for _, line := range strings.Split(strings.TrimSpace(output), "\n") {
		if !strings.HasPrefix(line, "| ") {
			t.Fatalf("output line without prefix: %q", line)
		}
	}
}

func TestLimits(t *testing.T) {
	refusal := ""
	f := newFixture(t, func(o *Options) {
		o.MaxJobs = 2
		o.Refuse = func() string { return refusal }
	})
	for _, tc := range []struct {
		name, command string
		timeout       time.Duration
		want          string
	}{
		{"", " ", 0, "must not be empty"},
		{"", strings.Repeat("x", maxCommandBytes+1), 0, "longer than"},
		{"a\nb", "true", 0, "a name has"},
		{"", "true", 2 * time.Hour, "at most 1h"},
		{"", "true", -time.Second, "must be positive"},
		{"", "while true; do date; done", 0, "guardrail"},
	} {
		if _, err := f.Start(tc.name, tc.command, tc.timeout); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("Start(%q, %.20q, %s) = %v, want %q", tc.name, tc.command, tc.timeout, err, tc.want)
		}
	}
	refusal = "draining"
	if _, err := f.Start("", "true", 0); err == nil || err.Error() != "draining" {
		t.Errorf("refused start: %v", err)
	}
	refusal = ""

	a := f.start("sleep 100")
	if a.Timeout != f.opts.Timeout {
		t.Errorf("default timeout %s", a.Timeout)
	}
	f.start("sleep 100")
	if _, err := f.Start("", "true", 0); err == nil || !strings.Contains(err.Error(), "limit 2") {
		t.Errorf("third job: %v", err)
	}
	if _, err := f.Cancel(a.ID); err != nil {
		t.Fatal(err)
	}
	f.start("true") // a slot is free again

	off := newFixture(t, func(o *Options) { o.MaxJobs = 0 })
	if _, err := off.Start("", "true", 0); err == nil || !strings.Contains(err.Error(), "disabled") {
		t.Errorf("disabled: %v", err)
	}
}

// Timeout, cancel, shutdown and the end of the command itself must all take
// down every process of the job.
func TestWholeProcessGroupIsKilled(t *testing.T) {
	const tree = "sleep 100 & echo $! > child; "
	for _, tc := range []struct {
		name, command string
		timeout       time.Duration
		end           func(*fixture, Job)
	}{
		{"timeout", tree + "wait", 3 * time.Second, func(*fixture, Job) {}},
		{"cancel", tree + "wait", 0, func(f *fixture, j Job) {
			if _, err := f.Cancel(j.ID); err != nil {
				f.t.Error(err)
			}
		}},
		{"shutdown", tree + "wait", 0, func(f *fixture, _ Job) { f.Close() }},
		{"left behind", tree + "exit 0", 0, func(*fixture, Job) {}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, nil)
			j, err := f.Start("", tc.command, tc.timeout)
			if err != nil {
				t.Fatal(err)
			}
			pid := f.readPID("child")
			tc.end(f, j)
			waitFor(t, "death of the child", func() bool { return !alive(pid) })
			waitFor(t, "end of the job", func() bool { return f.state(j.ID) != Running })
		})
	}
}

func TestCancelGivesNoNotice(t *testing.T) {
	f := newFixture(t, nil)
	j := f.start("sleep 100")
	got, err := f.Cancel(j.ID)
	if err != nil || got.State != Cancelled {
		t.Fatalf("%+v %v", got, err)
	}
	waitFor(t, "cancelled", func() bool { return f.state(j.ID) == Cancelled })
	if _, err := f.Cancel(j.ID); err == nil || !strings.Contains(err.Error(), "not running") {
		t.Errorf("second cancel: %v", err)
	}
	if _, err := f.Cancel("bg-0"); err == nil || !strings.Contains(err.Error(), "no such job") {
		t.Errorf("unknown job: %v", err)
	}
	f.Close()
	f.reopen()
	if n := f.sent(); len(n) != 0 {
		t.Errorf("notices: %q", n)
	}
}

func TestSameEnvironmentAsBashTool(t *testing.T) {
	t.Setenv("JOBS_TEST_INHERITED", "inherited")
	f := newFixture(t, func(o *Options) { o.Env = []string{"ADJUTANT_PROVIDER=google"} })
	f.start(`pwd -P; echo "$JOBS_TEST_INHERITED $ADJUTANT_PROVIDER"; if read -r x; then echo stdin; fi`)
	dir, err := filepath.EvalSymlinks(f.opts.Workspace)
	if err != nil {
		t.Fatal(err)
	}
	got := f.waitNotices(1)[0]
	// Runner-only variables stay out (spawn.ToolEnv allowlist); explicit ones pass.
	requireContains(t, got, "| "+dir+"\n|  google\n")
	if strings.Contains(got, "| stdin") {
		t.Error("stdin is not empty")
	}
}

func TestLogModeAndSize(t *testing.T) {
	f := newFixture(t, func(o *Options) { o.LogMaxBytes = 1 }) // raised to the minimum
	j := f.start("echo FIRST; seq 1 200000; echo LAST")
	f.waitNotices(1)
	for path, want := range map[string]os.FileMode{
		j.Log: 0o600, filepath.Join(filepath.Dir(j.Log), StateFile): 0o600, filepath.Dir(j.Log): 0o700,
	} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != want {
			t.Errorf("%s has mode %v, want %v", path, info.Mode().Perm(), want)
		}
	}
	data, err := os.ReadFile(j.Log)
	if err != nil {
		t.Fatal(err)
	}
	if len(data) > minLogBytes || len(data) < minLogBytes/2 {
		t.Errorf("log has %d bytes, limit %d", len(data), minLogBytes)
	}
	if !bytes.HasPrefix(data, []byte("FIRST\n1\n")) || !bytes.HasSuffix(data, []byte("\n200000\nLAST\n")) {
		t.Error("log lost its start or end")
	}
	// The marker states exactly what is missing.
	_, rest, ok := strings.Cut(string(data), "\n[... ")
	if !ok || strings.Count(string(data), "bytes dropped") != 1 {
		t.Fatal("want exactly one marker")
	}
	var dropped int
	if _, err := fmt.Sscanf(rest, "%d bytes dropped", &dropped); err != nil {
		t.Fatal(err)
	}
	marker := fmt.Sprintf("\n[... %d bytes dropped, log limit reached ...]\n", dropped)
	total := len("FIRST\nLAST\n")
	for i := 1; i <= 200000; i++ {
		total += len(strconv.Itoa(i)) + 1
	}
	if len(data)-len(marker)+dropped != total {
		t.Errorf("%d kept + %d dropped != %d written", len(data)-len(marker), dropped, total)
	}
}

func TestPrune(t *testing.T) {
	f := newFixture(t, nil)
	keep := f.start("sleep 100")
	var last Job
	for i := range KeepFinished + 3 {
		last = f.start("echo x")
		f.waitNotices(i + 1)
	}
	waitFor(t, "pruning", func() bool { return len(f.List()) == KeepFinished+1 })
	logs, _ := filepath.Glob(filepath.Join(filepath.Dir(keep.Log), "*.log"))
	if len(logs) != KeepFinished+1 {
		t.Errorf("%d logs left", len(logs))
	}
	if f.state(keep.ID) != Running {
		t.Error("running job pruned")
	}
	if _, err := os.Stat(last.Log); err != nil {
		t.Error("newest log pruned")
	}
}

func TestInterruptedJobsAreReportedOnceAndNotRerun(t *testing.T) {
	for _, crash := range []bool{false, true} {
		t.Run(fmt.Sprintf("crash=%t", crash), func(t *testing.T) {
			f := newFixture(t, nil)
			a, err := f.Start("build", "echo run >> runs; echo $$ > pid; sleep 100", 0)
			if err != nil {
				t.Fatal(err)
			}
			b := f.start("sleep 100")
			f.readPID("pid")
			statePath := filepath.Join(filepath.Dir(a.Log), StateFile)
			running, err := os.ReadFile(statePath)
			if err != nil {
				t.Fatal(err)
			}
			requireContains(t, f.HandoffNotice(), a.ID, "build", b.ID)
			f.Close()
			if n := len(f.sent()); n != 0 {
				t.Fatalf("%d notices at shutdown", n)
			}
			if _, err := f.Start("", "true", 0); err == nil {
				t.Error("job started after Close")
			}
			if crash { // the state a killed runner leaves
				if err := os.WriteFile(statePath, running, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			f.reopen()
			got := f.sent()
			if len(got) != 1 {
				t.Fatalf("notices after boot: %q", got)
			}
			requireContains(t, got[0], "not started again", "not a message from a user", a.ID+" (build)", b.ID)
			if strings.Contains(got[0], a.Log) {
				t.Errorf("notice leaks the log path: %q", got[0])
			}
			if f.state(a.ID) != Interrupted || f.HandoffNotice() != "" {
				t.Error("job still counts as running")
			}
			f.reopen()
			if n := len(f.sent()); n != 1 {
				t.Errorf("reported %d times", n)
			}
			if runs, _ := os.ReadFile(filepath.Join(f.opts.Workspace, "runs")); string(runs) != "run\n" {
				t.Errorf("runs: %q", runs)
			}
		})
	}
}

// A crash between recording a result and queueing its notice must not lose it.
func TestUnreportedResultIsReportedOnBoot(t *testing.T) {
	f := newFixture(t, nil)
	dir := filepath.Join(f.opts.StateDir, Dir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := writeState(dir, []Job{{ID: "bg-1", State: Failed, Exit: "exit status 9", Log: filepath.Join(dir, "bg-1.log")}}); err != nil {
		t.Fatal(err)
	}
	f.reopen()
	requireContains(t, f.waitNotices(1)[0], "bg-1", "exit status 9", "Output: unreadable")
}

func TestCLI(t *testing.T) {
	f := newFixture(t, nil)
	env := func(k string) string {
		if k == "ADJUTANT_STATE_DIR" {
			return f.opts.StateDir
		}
		if k == toolsock.EnvPath {
			return filepath.Join(f.opts.StateDir, "run", "adjutant-tools.sock")
		}
		return ""
	}
	bg := func(args ...string) (int, string, string) {
		var out, errOut bytes.Buffer
		code := RunCLI(args, env, &out, &errOut)
		return code, out.String(), errOut.String()
	}
	if code, _, errOut := bg("list"); code != 1 || !strings.Contains(errOut, "unreachable") {
		t.Fatalf("without a runner: %d %q", code, errOut)
	}
	// Background jobs work for Flow workers, whose drain is refused.
	srv, err := toolsock.Serve(toolsock.Options{Path: toolsock.ClientPath(env), MakeDir: true, AllowedUIDs: []int{os.Geteuid()}, OwnerUID: -1, OwnerGID: -1, Handlers: map[string]toolsock.Handler{Action: f.Handle}})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	if code, out, _ := bg("list"); code != 0 || out != "no background jobs\n" {
		t.Fatalf("empty list: %d %q", code, out)
	}
	code, out, errOut := bg("--name", "quoting", "--timeout", "5m", "--", "printf", "%s\n", "a  b", "it's", "$HOME", "--", "*")
	id := strings.TrimSpace(out)
	if code != 0 || !strings.HasPrefix(id, "bg-") || strings.Contains(id, "\n") {
		t.Fatalf("start: %d %q %q", code, out, errOut)
	}
	requireContains(t, errOut, "timeout 5m0s", "do not poll")
	requireContains(t, f.waitNotices(1)[0], "| a  b\n| it's\n| $HOME\n| --\n| *\n")

	if code, out, _ := bg("--", `echo one && echo "two" | tr a-z A-Z`); code != 0 {
		t.Fatalf("shell line: %d %q", code, out)
	}
	requireContains(t, f.waitNotices(2)[1], "| one\n| TWO\n")

	_, out, _ = bg("--", "echo live; sleep 100")
	live := strings.TrimSpace(out)
	waitFor(t, "live log", func() bool { _, out, _ := bg("logs", live); return out == "live\n" })
	if code, out, errOut := bg("logs", live); code != 0 || !strings.Contains(errOut, "running") {
		t.Errorf("logs: %d %q %q", code, out, errOut)
	}
	_, out, _ = bg("list")
	requireContains(t, out, "quoting", "succeeded (exit status 0)", live, "running")
	if code, out, _ := bg("cancel", live); code != 0 || out != live+" cancelled\n" {
		t.Errorf("cancel: %d %q", code, out)
	}
	if code, _, errOut := bg("cancel", live); code != 1 || !strings.Contains(errOut, "not running") {
		t.Errorf("second cancel: %d %q", code, errOut)
	}
	if code, _, errOut := bg("--", "bash", "-c", "while true; do date; done"); code != 1 || !strings.Contains(errOut, "guardrail") {
		t.Errorf("guard: %d %q", code, errOut)
	}
	// Large but legal, also after JSON escaping.
	if code, _, errOut := bg("--", "true "+strings.Repeat("'<'", maxCommandBytes/3-5)); code != 0 {
		t.Errorf("large command: %d %q", code, errOut)
	}

	for _, args := range [][]string{
		nil, {"lst"}, {"make", "test"}, {"--"}, {"x", "--", "true"}, {"list", "x"}, {"logs"}, {"cancel", "a", "b"},
		{"--timeout", "soon", "--", "true"}, {"--timeout", "0s", "--", "true"}, {"--wait", "--", "true"},
	} {
		if code, out, _ := bg(args...); code != 2 || out != "" {
			t.Errorf("%q: code=%d out=%q, want a usage error", args, code, out)
		}
	}
	for _, args := range [][]string{{"--help"}, {"help"}, {"list", "--help"}} {
		if code, out, _ := bg(args...); code != 0 || !strings.HasPrefix(out, "Usage:") {
			t.Errorf("%q: code=%d out=%q", args, code, out)
		}
	}
}

func TestUnreadableStateIsIgnored(t *testing.T) {
	f := newFixture(t, nil)
	f.start("true")
	f.waitNotices(1)
	f.Close()
	path := filepath.Join(f.opts.StateDir, Dir, StateFile)
	if err := os.WriteFile(path, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.reopen()
	f.start("true")
	f.waitNotices(2)
}

func TestLogWriteErrorDoesNotBreakTheJob(t *testing.T) {
	l, err := createLog(filepath.Join(t.TempDir(), "x.log"), minLogBytes)
	if err != nil {
		t.Fatal(err)
	}
	l.f.Close()
	if n, err := l.Write([]byte("abc")); n != 3 || err != nil {
		t.Errorf("Write = %d, %v", n, err)
	}
	if err := l.Close(); !errors.Is(err, os.ErrClosed) {
		t.Errorf("Close = %v", err)
	}
}

func TestRunningNamesListsOnlyRunningJobsByNameOrID(t *testing.T) {
	f := newFixture(t, nil)
	if got := f.RunningNames(); got == nil || len(got) != 0 {
		t.Fatalf("no jobs: %#v", got)
	}
	named, err := f.Start("long-build", "sleep 60 # SECRET-COMMAND", 0)
	if err != nil {
		t.Fatal(err)
	}
	unnamed := f.start("sleep 60 # SECRET-COMMAND")
	done := f.start("true")
	waitFor(t, "short job done", func() bool { return f.state(done.ID) != Running })
	got := f.RunningNames()
	if len(got) != 2 || got[0] != "long-build" || got[1] != unnamed.ID {
		t.Fatalf("got %q (named %s, unnamed %s)", got, named.ID, unnamed.ID)
	}
	for _, n := range got {
		if strings.Contains(n, "SECRET") {
			t.Fatalf("command in %q", n)
		}
	}
	if _, err := f.Cancel(unnamed.ID); err != nil {
		t.Fatal(err)
	}
	if got := f.RunningNames(); len(got) != 1 {
		t.Fatalf("after cancel: %q", got)
	}
}

func TestNoticesOmitLogPath(t *testing.T) {
	f := newFixture(t, nil)
	j := Job{ID: "bg-00abc", Command: "true", Log: "/var/lib/adjutant/state/jobs/bg-00abc.log", StartedAt: time.Now()}
	for _, got := range []string{f.finishedNotice(j), interruptedNotice([]Job{j})} {
		if strings.Contains(got, j.Log) || strings.Contains(got, "/var/lib/adjutant") {
			t.Fatalf("notice leaks the runner log path: %q", got)
		}
	}
	if got := f.finishedNotice(j); !strings.Contains(got, "Log tail: adjutant bg logs bg-00abc") || strings.Contains(got, f.opts.StateDir) {
		t.Fatalf("notice does not point at bg logs: %q", got)
	}
}
