// SPDX-License-Identifier: Apache-2.0

package spawn

import (
	"context"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

func withSplit(t *testing.T, on bool) {
	t.Helper()
	old := canSwitch
	canSwitch = func() bool { return on }
	t.Cleanup(func() { canSwitch = old })
}

func get(env []string, name string) (string, bool) {
	for i := len(env) - 1; i >= 0; i-- {
		if v, ok := strings.CutPrefix(env[i], name+"="); ok {
			return v, true
		}
	}
	return "", false
}

var parent = []string{
	"PATH=/opt/workfort/tools/bin:/usr/bin",
	"HOME=/home/agent",
	"LANG=C.UTF-8",
	"MISE_DATA_DIR=/m",
	"ANTHROPIC_MODEL=opus",
	"SHARKFIN_IDENTITY=me",
	"ADJUTANT_WORKER_TRACE_JSON={}",
	"ADJUTANT_STATE_DIR=/state",
	"DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/999/bus",
	"LD_PRELOAD=/evil.so",
	"GIT_DIR=/elsewhere",
	"GIT_TERMINAL_PROMPT=0",
	"XDG_CONFIG_HOME=/home/agent/.config",
	"SECRET_TOKEN=s",
}

func TestToolEnvAllowlist(t *testing.T) {
	withSplit(t, true)
	env := ToolEnv(parent, Options{
		Drop: []string{"ANTHROPIC_MODEL"},
		Env:  []string{"ADJUTANT_HANDIN_SOCKET=/x", "ADJUTANT_WORKER_TRACE_JSON=again"},
	})
	for _, want := range []string{"PATH", "LANG", "MISE_DATA_DIR", "SHARKFIN_IDENTITY", "GIT_TERMINAL_PROMPT", "ADJUTANT_HANDIN_SOCKET"} {
		if _, ok := get(env, want); !ok {
			t.Errorf("tool env lacks %s: %q", want, env)
		}
	}
	for _, bad := range []string{"ANTHROPIC_MODEL", "ADJUTANT_WORKER_TRACE_JSON", "ADJUTANT_STATE_DIR", "LD_PRELOAD", "GIT_DIR", "SECRET_TOKEN", "XDG_CONFIG_HOME"} {
		if v, ok := get(env, bad); ok {
			t.Errorf("tool env has %s=%s", bad, v)
		}
	}
	if v, _ := get(env, "HOME"); v != ToolHome {
		t.Errorf("HOME=%q, want %q", v, ToolHome)
	}
	if v, _ := get(env, "DBUS_SESSION_BUS_ADDRESS"); v != "unix:path=/nonexistent" {
		t.Errorf("DBUS_SESSION_BUS_ADDRESS=%q", v)
	}
	names := map[string]bool{}
	for _, kv := range env {
		n, _, _ := strings.Cut(kv, "=")
		if names[n] {
			t.Errorf("duplicate %s", n)
		}
		names[n] = true
	}
}

// A caller-built environment passes its own additions, but what it copied
// from os.Environ() still goes through the allowlist.
func TestToolEnvBase(t *testing.T) {
	withSplit(t, true)
	base := append(slices.Clone(parent), "GIT_ASKPASS=/askpass", "GIT_TERMINAL_PROMPT=0")
	env := ToolEnv(parent, Options{Base: base})
	if v, _ := get(env, "GIT_ASKPASS"); v != "/askpass" {
		t.Errorf("GIT_ASKPASS=%q", v)
	}
	for _, bad := range []string{"SECRET_TOKEN", "ADJUTANT_WORKER_TRACE_JSON", "GIT_DIR", "LD_PRELOAD"} {
		if _, ok := get(env, bad); ok {
			t.Errorf("tool env has %s", bad)
		}
	}
}

func TestToolEnvWhole(t *testing.T) {
	env := ToolEnv(parent, Options{Environ: []string{"HOME=/tmp/h", "ADJUTANT_WORKER_TRACE_JSON=x"}})
	if v, _ := get(env, "HOME"); v != "/tmp/h" {
		t.Errorf("HOME=%q", v)
	}
	if _, ok := get(env, "ADJUTANT_WORKER_TRACE_JSON"); ok {
		t.Error("the trace capability passed")
	}
}

// Without CAP_SETUID the tool keeps the runner's HOME and user.
func TestToolDegrades(t *testing.T) {
	withSplit(t, false)
	env := ToolEnv([]string{"HOME=/home/dev"}, Options{})
	if v, _ := get(env, "HOME"); v != "/home/dev" {
		t.Errorf("HOME=%q", v)
	}
	cmd := Tool(context.Background(), "true", nil, Options{})
	if cmd.SysProcAttr.Credential != nil {
		t.Fatal("credential set without CAP_SETUID")
	}
	if !cmd.SysProcAttr.Setpgid {
		t.Fatal("no own process group")
	}
	if err := cmd.Run(); err != nil {
		t.Fatalf("degraded tool did not run: %v", err)
	}
}

func TestToolCredential(t *testing.T) {
	withSplit(t, true)
	oldU, oldG := geteuid, getegid
	geteuid, getegid = func() int { return 999 }, func() int { return 999 }
	t.Cleanup(func() { geteuid, getegid = oldU, oldG })
	cmd := Tool(context.Background(), "true", nil, Options{Dir: "/"})
	c := cmd.SysProcAttr.Credential
	if c == nil || c.Uid != ToolUID || c.Gid != ToolGID || c.Groups == nil || len(c.Groups) != 0 {
		t.Fatalf("credential %+v, want %d:%d with no groups", c, ToolUID, ToolGID)
	}
	if !cmd.SysProcAttr.Setpgid || len(cmd.SysProcAttr.AmbientCaps) != 0 || len(cmd.ExtraFiles) != 0 {
		t.Fatalf("SysProcAttr %+v ExtraFiles %v", cmd.SysProcAttr, cmd.ExtraFiles)
	}
	if cmd.Dir != "/" {
		t.Fatalf("Dir %q", cmd.Dir)
	}
}

func TestRunnerEnv(t *testing.T) {
	withSplit(t, true)
	env := RunnerEnv(parent, Options{Env: []string{"GIT_SSH=/x", "LD_LIBRARY_PATH=/l", "FLOW_ITEM=wi"}})
	if v, _ := get(env, "PATH"); v != RunnerPath {
		t.Errorf("PATH=%q", v)
	}
	if v, _ := get(env, "HOME"); v != RunnerHome {
		t.Errorf("HOME=%q", v)
	}
	if v, _ := get(env, "XDG_CONFIG_HOME"); !strings.HasPrefix(v, RunnerHome+"/") {
		t.Errorf("XDG_CONFIG_HOME=%q", v)
	}
	for _, kv := range env {
		if strings.HasPrefix(kv, "LD_") || strings.HasPrefix(kv, "GIT_") {
			t.Errorf("runner env has %s", kv)
		}
	}
	if v, _ := get(env, "FLOW_ITEM"); v != "wi" {
		t.Errorf("FLOW_ITEM=%q", v)
	}
}

func TestRunnerDegrades(t *testing.T) {
	withSplit(t, false)
	env := RunnerEnv(parent, Options{})
	if v, _ := get(env, "PATH"); v != RunnerPath {
		t.Errorf("PATH=%q", v)
	}
	if v, _ := get(env, "HOME"); v != "/home/agent" {
		t.Errorf("HOME=%q, want the current HOME", v)
	}
	cmd, err := Runner(context.Background(), "true", nil, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(cmd.Path, "/") || cmd.Dir != "" {
		t.Fatalf("Path %q Dir %q", cmd.Path, cmd.Dir)
	}
}

func TestRunnerRefusesWritableBinary(t *testing.T) {
	withSplit(t, true)
	bin := t.TempDir() + "/helper"
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(bin, 0o777); err != nil {
		t.Fatal(err)
	}
	if _, err := Runner(context.Background(), bin, nil, Options{}); err == nil {
		t.Fatal("runner accepted a binary a tool could replace")
	}
	cmd, err := Runner(context.Background(), "/bin/sh", nil, Options{})
	if err != nil {
		t.Skipf("/bin/sh not root-owned here: %v", err)
	}
	if cmd.Dir != RunnerHome {
		t.Fatalf("Dir %q, want %q", cmd.Dir, RunnerHome)
	}
}

// Only stdin, stdout and stderr cross to a child: an fd the runner holds is
// not inherited.
func TestNoFDInheritance(t *testing.T) {
	withSplit(t, false)
	f, err := os.CreateTemp(t.TempDir(), "runner-only")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	fd := strconv.Itoa(int(f.Fd()))
	probe := "for fd in /proc/self/fd/*; do readlink \"$fd\"; done; readlink /proc/self/fd/" + fd + " || echo closed"
	for name, cmd := range map[string]*exec.Cmd{
		"tool":   Tool(context.Background(), "/bin/sh", []string{"-c", probe}, Options{}),
		"runner": must(Runner(context.Background(), "/bin/sh", []string{"-c", probe}, Options{})),
	} {
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if strings.Contains(string(out), f.Name()) {
			t.Errorf("%s child inherited fd %s: %s", name, fd, out)
		}
	}
	// The runner's own fds are close-on-exec.
	flags, _, e := syscall.Syscall(syscall.SYS_FCNTL, f.Fd(), syscall.F_GETFD, 0)
	if e != 0 || flags&syscall.FD_CLOEXEC == 0 {
		t.Fatalf("fd %s is not close-on-exec", fd)
	}
}

func must(cmd *exec.Cmd, err error) *exec.Cmd {
	if err != nil {
		panic(err)
	}
	return cmd
}

func TestHasCaps(t *testing.T) {
	if !hasCaps(1<<capSetuid|1<<capSetgid, capSetuid, capSetgid) || hasCaps(1<<capSetuid, capSetuid, capSetgid) {
		t.Fatal("hasCaps")
	}
}
