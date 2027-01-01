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
	for _, want := range []string{"PATH", "LANG", "MISE_DATA_DIR", "SHARKFIN_IDENTITY", "GIT_TERMINAL_PROMPT", "ADJUTANT_HANDIN_SOCKET", "XDG_CONFIG_HOME"} {
		if _, ok := get(env, want); !ok {
			t.Errorf("tool env lacks %s: %q", want, env)
		}
	}
	for _, bad := range []string{"ANTHROPIC_MODEL", "ADJUTANT_WORKER_TRACE_JSON", "ADJUTANT_STATE_DIR", "LD_PRELOAD", "GIT_DIR", "SECRET_TOKEN"} {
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

// leadVM is the environment an ACP Lead VM's spec sets today, with whether each
// variable must reach the agent and the tools it runs (wi_6dbcf297).
var leadVM = []struct {
	name  string
	agent bool
}{
	// Git mTLS to Combine.
	{"GIT_SSL_CAINFO", true}, {"GIT_SSL_CERT", true}, {"GIT_SSL_KEY", true},
	{"GIT_CONFIG_COUNT", true}, {"GIT_CONFIG_KEY_0", true}, {"GIT_CONFIG_VALUE_0", true},
	{"GIT_CONFIG_KEY_12", true}, {"GIT_CONFIG_VALUE_12", true},
	{"GIT_TERMINAL_PROMPT", true}, {"GIT_CONFIG_NOSYSTEM", true},
	{"GIT_AUTHOR_NAME", true}, {"GIT_AUTHOR_EMAIL", true},
	{"GIT_COMMITTER_NAME", true}, {"GIT_COMMITTER_EMAIL", true},
	{"GIT_EDITOR", true}, {"EDITOR", true},
	// Nexus CLI.
	{"NEXUS_URL", true}, {"NEXUS_CA_CERT", true}, {"NEXUS_CLIENT_CERT", true},
	{"NEXUS_CLIENT_KEY", true}, {"NEXUS_VM_ID", true}, {"NEXUS_DEVICE_ADB", true},
	{"NEXUS_DEVICE_SERIAL", true}, {"NEXUS_DEVICE_BROWSER", true}, {"NEXUS_REMOTE_DEVICES_FILE", true},
	{"ANDROID_SERIAL", true},
	// Tool caches and settings.
	{"GOCACHE", true}, {"GOPATH", true}, {"GOFLAGS", true}, {"GOMODCACHE", true},
	{"GOPROXY", true}, {"GOPRIVATE", true}, {"GONOSUMDB", true}, {"GOMEMLIMIT", true},
	{"XDG_CACHE_HOME", true}, {"XDG_CONFIG_HOME", true}, {"XDG_DATA_HOME", true},
	{"XDG_STATE_HOME", true},
	{"COREPACK_HOME", true}, {"COREPACK_ENABLE_AUTO_PIN", true}, {"CHROME_BIN", true},
	// Already allowed before.
	{"PATH", true}, {"LANG", true}, {"LC_ALL", true}, {"TZ", true}, {"TERM", true},
	{"MISE_DATA_DIR", true}, {"SHARKFIN_IDENTITY", true}, {"FLOW_URL", true},
	{"COMBINE_URL", true}, {"HIVE_URL", true}, {"ANTHROPIC_API_KEY", true},
	{"CLAUDE_CONFIG_DIR", true}, {"HTTPS_PROXY", true}, {"SSL_CERT_FILE", true},
	{"NODE_EXTRA_CA_CERTS", true}, {"GH_TOKEN", true},
	// Runner-only: never reaches the agent.
	{"ADB_VENDOR_KEYS", false},
	{"ADJUTANT_WORKER_TRACE_JSON", false}, {"ADJUTANT_TLS_KEY", false},
	{"ADJUTANT_TLS_CERT", false}, {"ADJUTANT_STATE_DIR", false},
	{"DBUS_SESSION_BUS_ADDRESS", false}, {"XDG_RUNTIME_DIR", false},
	{"LD_PRELOAD", false}, {"LD_LIBRARY_PATH", false},
	{"GIT_DIR", false}, {"GIT_WORK_TREE", false}, {"GIT_SSH_COMMAND", false},
	{"GOROOT_FINAL", false}, {"SECRET_TOKEN", false},
}

// The agent keeps exactly the Lead VM variables it depends on: git's mTLS to
// Combine, the Nexus CLI and tool caches; runner-only secrets stay behind.
func TestToolEnvLeadVM(t *testing.T) {
	for _, split := range []bool{false, true} {
		withSplit(t, split)
		var parent []string
		for _, v := range leadVM {
			parent = append(parent, v.name+"=lead-vm-"+v.name)
		}
		env := ToolEnv(parent, Options{})
		for _, v := range leadVM {
			got, ok := get(env, v.name)
			if v.name == "DBUS_SESSION_BUS_ADDRESS" {
				ok = got == "lead-vm-"+v.name
			}
			if ok != v.agent {
				t.Errorf("split=%v: %s reaches the agent: %v, want %v", split, v.name, ok, v.agent)
			}
			if ok && got != "lead-vm-"+v.name {
				t.Errorf("split=%v: %s=%q, want the VM's value", split, v.name, got)
			}
		}
	}
}

// An explicit XDG_RUNTIME_DIR (a sign-in's own) still passes; only the runner's
// inherited one is dropped.
func TestToolEnvExplicitRuntimeDir(t *testing.T) {
	withSplit(t, true)
	env := ToolEnv([]string{"XDG_RUNTIME_DIR=/run/user/999"}, Options{Env: []string{"XDG_RUNTIME_DIR=/tmp/login/run"}})
	if v, _ := get(env, "XDG_RUNTIME_DIR"); v != "/tmp/login/run" {
		t.Errorf("XDG_RUNTIME_DIR=%q", v)
	}
}

// A caller that removes an allowlisted variable from its Base keeps it out.
func TestToolEnvBaseRemoves(t *testing.T) {
	withSplit(t, false)
	parent := []string{"PATH=/bin", "GIT_AUTHOR_NAME=vm", "GIT_SSL_CERT=/c"}
	env := ToolEnv(parent, Options{Base: []string{"PATH=/bin", "GIT_SSL_CERT=/c"}})
	if v, ok := get(env, "GIT_AUTHOR_NAME"); ok {
		t.Errorf("GIT_AUTHOR_NAME=%q passed though Base removed it", v)
	}
	if v, _ := get(env, "GIT_SSL_CERT"); v != "/c" {
		t.Errorf("GIT_SSL_CERT=%q", v)
	}
}

// The handoff writer proof reaches no child: not inherited (HIVE_* is
// allowlisted otherwise), not as an explicit value, not in a whole or base
// environment, and not in a runner helper.
func TestHandoffProofReachesNoChild(t *testing.T) {
	const sentinel = HandoffProofEnv + "=SENTINEL-PROOF"
	parent := []string{"PATH=/bin", "HOME=/root", "HIVE_URL=http://hive", sentinel}
	envs := map[string][]string{
		"inherited": ToolEnv(parent, Options{}),
		"explicit":  ToolEnv(parent, Options{Env: []string{sentinel}}),
		"base":      ToolEnv(parent, Options{Base: parent}),
		"whole":     ToolEnv(parent, Options{Environ: parent}),
		"runner":    RunnerEnv(parent, Options{Env: []string{sentinel}}),
	}
	for name, env := range envs {
		if strings.Contains(strings.Join(env, "\n"), "SENTINEL-PROOF") {
			t.Errorf("%s: the proof reached the child: %q", name, env)
		}
	}
	if !slices.Contains(envs["inherited"], "HIVE_URL=http://hive") {
		t.Fatal("other HIVE_* variables must still reach tools")
	}
}

func TestWithholdServices(t *testing.T) {
	parent := []string{"HIVE_TOKEN=x", "FLOW_TOKEN=x", "SHARKFIN_CLIENT_KEY=x", "NEXUS_CLIENT_KEY=x", "COMBINE_TOKEN=x", "STARPORT_TOKEN=x", "PATH=/bin"}
	if got := ToolInherited(parent); len(got) != len(parent) {
		t.Fatalf("a tool lost settings: %v", got)
	}
	t.Cleanup(func() { withholdServices.Store(false) })
	WithholdServices()
	if got := ToolInherited(parent); len(got) != 1 || got[0] != "PATH=/bin" {
		t.Fatalf("a keeper's child got %v", got)
	}
}

// starportOwn are the agent's own Starport address and sign-in.
var starportOwn = []string{
	"STARPORT_URL", "STARPORT_PYLON_URL", "STARPORT_CATALOG_URL", "STARPORT_CATALOG_ID",
	"STARPORT_TOKEN", "STARPORT_TOKEN_FILE", "STARPORT_CREDENTIALS_FILE",
	"STARPORT_CA_CERT", "STARPORT_CLIENT_CERT", "STARPORT_CLIENT_KEY",
}

// starportNever are settings that must not reach a tool from the runner's
// environment: runner-only secrets, settings of the Starport service, and
// anything that names the sender of a chat message as the caller.
var starportNever = []string{
	"ADJUTANT_TLS_KEY", "ADJUTANT_NATIVE_API_KEY", "ADJUTANT_WORKER_TRACE_JSON", "HIVE_HANDOFF_CONTEXT_REF",
	"STARPORT_DB", "STARPORT_DATABASE_USER", "STARPORT_SENDER", "STARPORT_ON_BEHALF_OF",
	"SHARKFIN_SENDER_ID", "SHARKFIN_SENDER_USERNAME", "SHARKFIN_SENDER_TOKEN", "SHARKFIN_SENDER_METADATA_FILE",
}

// starport gets the agent's own sign-in, but no runner secret and no identity of
// a chat sender, whichever way the environment is built.
func TestToolEnvStarport(t *testing.T) {
	const senderFile = "SHARKFIN_SENDER_METADATA_FILE"
	parent := []string{"PATH=/bin", "HOME=/root"}
	for _, name := range slices.Concat(starportOwn, starportNever) {
		parent = append(parent, name+"=vm-"+name)
	}
	for _, split := range []bool{false, true} {
		withSplit(t, split)
		for kind, env := range map[string][]string{
			"inherited": ToolEnv(parent, Options{}),
			"base":      ToolEnv(parent, Options{Base: parent}),
		} {
			for _, name := range starportOwn {
				if v, _ := get(env, name); v != "vm-"+name {
					t.Errorf("split=%v, %s: %s=%q, want the VM's value", split, kind, name, v)
				}
			}
			for _, name := range starportNever {
				if _, ok := get(env, name); ok {
					t.Errorf("split=%v, %s: %s reaches the tool", split, kind, name)
				}
			}
		}

		// The runner's own metadata file passes as an explicit value only; a
		// sender's identity does not even then.
		explicit := []string{senderFile + "=/state/own.json", "SHARKFIN_SENDER_USERNAME=kaz"}
		for kind, env := range map[string][]string{
			"env":    ToolEnv(parent, Options{Env: explicit}),
			"base":   ToolEnv(parent, Options{Base: explicit}),
			"whole":  ToolEnv(parent, Options{Environ: explicit}),
			"runner": RunnerEnv(parent, Options{Env: explicit}),
		} {
			if v, _ := get(env, senderFile); v != "/state/own.json" {
				t.Errorf("split=%v, %s: %s=%q, want the runner's value", split, kind, senderFile, v)
			}
			for _, name := range []string{"SHARKFIN_SENDER_ID", "SHARKFIN_SENDER_USERNAME", "SHARKFIN_SENDER_TOKEN"} {
				if _, ok := get(env, name); ok {
					t.Errorf("split=%v, %s: %s reaches the child", split, kind, name)
				}
			}
		}
	}
}
