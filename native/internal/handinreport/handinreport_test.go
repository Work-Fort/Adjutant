// SPDX-License-Identifier: Apache-2.0

package handinreport

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeFlow writes a flow that records its arguments and stdin, and exits with
// code (or sleeps for hang).
func fakeFlow(t *testing.T, code int, hang bool) (bin, log string) {
	t.Helper()
	dir := t.TempDir()
	log = filepath.Join(dir, "calls")
	script := "#!/bin/sh\necho \"$*\" >> " + log + "\ncat >> " + log + "\necho >> " + log + "\n"
	if hang {
		script += "sleep 30\n"
	}
	script += "echo 'flow: refused' >&2\nexit " + string(rune('0'+code)) + "\n"
	bin = filepath.Join(dir, "flow")
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin, log
}

func read(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return string(data)
}

func TestDeliverComment(t *testing.T) {
	bin, log := fakeFlow(t, 0, false)
	s := New(Options{FlowBin: bin, ItemID: "wi_1"})
	if how := s.Deliver(context.Background(), "## Hand-in report\n\ndone"); how != "comment" {
		t.Fatalf("delivered as %q", how)
	}
	got := read(t, log)
	if !strings.Contains(got, "items comment wi_1 --body-file -") || !strings.Contains(got, "## Hand-in report\n\ndone") {
		t.Errorf("flow calls:\n%s", got)
	}
	// The same hand-in checked again posts nothing more.
	if how := s.Deliver(context.Background(), "## Hand-in report\n\ndone"); how != "" {
		t.Errorf("repeated report delivered as %q", how)
	}
	// A later hand-in (rework) posts its own.
	if how := s.Deliver(context.Background(), "## Hand-in report\n\nrework done"); how != "comment" {
		t.Errorf("second hand-in delivered as %q", how)
	}
	if n := strings.Count(read(t, log), "items comment"); n != 2 {
		t.Errorf("%d comments, want 2", n)
	}
}

func TestDeliverFailureIsLoggedOnce(t *testing.T) {
	bin, log := fakeFlow(t, 1, false)
	var logs []string
	s := New(Options{FlowBin: bin, ItemID: "wi_1", Attempts: 3, Interval: time.Millisecond, Logf: func(f string, a ...any) { logs = append(logs, f) }})
	if how := s.Deliver(context.Background(), "report"); how != "" {
		t.Fatalf("delivered as %q", how)
	}
	if n := strings.Count(read(t, log), "items comment"); n != 3 {
		t.Errorf("%d attempts, want 3", n)
	}
	if len(logs) != 1 {
		t.Errorf("logged %d times: %q", len(logs), logs)
	}
}

func TestDeliverBounded(t *testing.T) {
	bin, _ := fakeFlow(t, 0, true)
	s := New(Options{FlowBin: bin, ItemID: "wi_1", Timeout: 300 * time.Millisecond, Attempts: 5})
	start := time.Now()
	if how := s.Deliver(context.Background(), "report"); how != "" {
		t.Fatalf("delivered as %q", how)
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Errorf("delivery took %s", d)
	}
}

func TestDeliverWithTransitionReport(t *testing.T) {
	bin, log := fakeFlow(t, 0, false)
	file := filepath.Join(t.TempDir(), "report.md")
	s := New(Options{FlowBin: bin, ItemID: "wi_1", Report: true, ReportFile: file})
	if env := s.Environ(); len(env) != 1 || env[0] != ReportFileEnv+"="+file {
		t.Errorf("environ %q", env)
	}
	if how := s.Deliver(context.Background(), "the report"); how != "report" {
		t.Fatalf("delivered as %q", how)
	}
	if got := read(t, file); got != "the report" {
		t.Errorf("report file %q", got)
	}
	if got := read(t, log); got != "" {
		t.Errorf("flow was called: %s", got)
	}
}

func TestNoEnvironWithoutReportField(t *testing.T) {
	if env := New(Options{ReportFile: "/x"}).Environ(); env != nil {
		t.Errorf("environ %q", env)
	}
	var s *Sender
	if s.Environ() != nil || s.Deliver(context.Background(), "x") != "" {
		t.Error("nil sender did something")
	}
}

func TestReportFileMode(t *testing.T) {
	cases := []struct {
		name string
		mode os.FileMode
		want os.FileMode
	}{
		{"default private", 0, 0o600},
		{"split UID group-readable", 0o640, 0o640},
	}
	for _, c := range cases {
		bin, _ := fakeFlow(t, 0, false)
		file := filepath.Join(t.TempDir(), "report.md")
		// An existing file keeps its mode under WriteFile; Deliver must set it.
		if err := os.WriteFile(file, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		s := New(Options{FlowBin: bin, ItemID: "wi_1", Report: true, ReportFile: file, ReportMode: c.mode})
		if how := s.Deliver(context.Background(), "r"); how != "report" {
			t.Fatalf("%s: delivered as %q", c.name, how)
		}
		fi, err := os.Stat(file)
		if err != nil {
			t.Fatal(err)
		}
		if got := fi.Mode().Perm(); got != c.want {
			t.Errorf("%s: mode %o, want %o", c.name, got, c.want)
		}
	}
}
