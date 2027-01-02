// SPDX-License-Identifier: Apache-2.0

package spawn

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

func TestMain(m *testing.M) {
	RunHelper(os.Args)
	os.Exit(m.Run())
}

func withPrivileged(t *testing.T, v bool) {
	t.Helper()
	t.Cleanup(SetPrivileged(v))
}

func envMap(env []string) map[string]string {
	m := map[string]string{}
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		m[k] = v
	}
	return m
}

func runEnv(t *testing.T, cmd *exec.Cmd) map[string]string {
	t.Helper()
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	return envMap(strings.Split(strings.TrimRight(string(out), "\n"), "\n"))
}

func setRunnerSecrets(t *testing.T) {
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path=/run/user/999/bus")
	t.Setenv("ADJUTANT_WORKER_TRACE_JSON", `{"capability":"marker"}`)
	t.Setenv("ADJUTANT_NATIVE_API_KEY", "sk-runner-only")
	t.Setenv("RUNNER_ONLY_MARKER", "marker")
	t.Setenv("LD_PRELOAD", "/tmp/evil.so")
	t.Setenv("GIT_CONFIG_GLOBAL", "/var/lib/adjutant/gitconfig")
	t.Setenv("MISE_TRUSTED_CONFIG_PATHS", "/workspace")
	t.Setenv("SHARKFIN_IDENTITY", "probe")
}

func TestToolEnvIsAnAllowlist(t *testing.T) {
	withPrivileged(t, false)
	setRunnerSecrets(t)
	env := runEnv(t, Tool(context.Background(), t.TempDir(),
		ToolEnv("EXTRA_TOOL_VALUE=yes", "DBUS_SESSION_BUS_ADDRESS=explicit", "ADJUTANT_WORKER_TRACE_JSON=explicit"), "env"))
	for _, k := range []string{"DBUS_SESSION_BUS_ADDRESS", "ADJUTANT_WORKER_TRACE_JSON", "ADJUTANT_NATIVE_API_KEY", "RUNNER_ONLY_MARKER", "LD_PRELOAD", "GIT_CONFIG_GLOBAL"} {
		if v, ok := env[k]; ok {
			t.Errorf("tool sees %s=%q", k, v)
		}
	}
	for k, want := range map[string]string{"MISE_TRUSTED_CONFIG_PATHS": "/workspace", "SHARKFIN_IDENTITY": "probe", "EXTRA_TOOL_VALUE": "yes", "HOME": os.Getenv("HOME")} {
		if env[k] != want {
			t.Errorf("%s = %q, want %q", k, env[k], want)
		}
	}
}

func TestToolEnvPrivilegedHome(t *testing.T) {
	withPrivileged(t, true)
	env := envMap(ToolEnv())
	if env["HOME"] != ToolHome || env["USER"] != "agent" {
		t.Errorf("HOME=%q USER=%q", env["HOME"], env["USER"])
	}
}

func TestToolCredential(t *testing.T) {
	withPrivileged(t, true)
	dir := t.TempDir()
	cmd := Tool(context.Background(), dir, nil, "true")
	a := cmd.SysProcAttr
	if a == nil || !a.Setpgid {
		t.Fatalf("SysProcAttr %+v: want Setpgid", a)
	}
	if c := a.Credential; c == nil || c.Uid != ToolUID || c.Gid != ToolGID || c.Groups == nil || len(c.Groups) != 0 || c.NoSetGroups {
		t.Errorf("Credential %+v, want 1000:1000 with no groups", c)
	}
	if len(a.AmbientCaps) != 0 || len(cmd.ExtraFiles) != 0 {
		t.Errorf("ambient caps %v, extra files %d", a.AmbientCaps, len(cmd.ExtraFiles))
	}
	if cmd.Dir != dir {
		t.Errorf("Dir %q, want %q", cmd.Dir, dir)
	}

	withPrivileged(t, false) // degrades to the current UID without CAP_SETUID
	if c := Tool(context.Background(), dir, nil, "true").SysProcAttr.Credential; c != nil {
		t.Errorf("unprivileged Credential %+v, want none", c)
	}
}

// TestChildSeesOnlyStdio checks that no runner descriptor crosses to a child.
func TestChildSeesOnlyStdio(t *testing.T) {
	withPrivileged(t, false)
	f, err := os.Open("/proc/self/status")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	// No glob or subshell: either would open a descriptor of its own.
	script := `for ((i = 0; i < 1024; i++)); do if [ -e /proc/$$/fd/$i ]; then echo $i; fi; done`
	for name, cmd := range map[string]*exec.Cmd{
		"tool":   Tool(context.Background(), t.TempDir(), nil, "bash", "-c", script),
		"runner": Runner(context.Background(), "bash", nil, "-c", script),
	} {
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		fds := strings.Fields(string(out))
		slices.Sort(fds)
		if !slices.Equal(fds, []string{"0", "1", "2"}) {
			t.Errorf("%s child fds %v, want only 0 1 2", name, fds)
		}
	}
}

func TestRunnerEnv(t *testing.T) {
	setRunnerSecrets(t)
	t.Setenv("HOME", "/home/agent-test")
	t.Setenv("ADB_VENDOR_KEYS", "/run/workfort-adb/adbkey")

	withPrivileged(t, false)
	env := runEnv(t, Runner(context.Background(), "env", []string{"GIT_DIR=/x", "LD_LIBRARY_PATH=/x", "EXTRA=1"}))
	if env["PATH"] != RunnerPATH || env["HOME"] != "/home/agent-test" || env["EXTRA"] != "1" {
		t.Errorf("unprivileged runner env PATH=%q HOME=%q EXTRA=%q", env["PATH"], env["HOME"], env["EXTRA"])
	}
	for k := range env {
		if strings.HasPrefix(k, "GIT_") || strings.HasPrefix(k, "LD_") || k == "ADB_VENDOR_KEYS" || k == "DBUS_SESSION_BUS_ADDRESS" ||
			k == "ADJUTANT_WORKER_TRACE_JSON" || k == "RUNNER_ONLY_MARKER" || strings.HasPrefix(k, "MISE_") {
			t.Errorf("runner helper sees %s", k)
		}
	}
	if env["SHARKFIN_IDENTITY"] != "probe" {
		t.Errorf("SHARKFIN_IDENTITY %q", env["SHARKFIN_IDENTITY"])
	}

	withPrivileged(t, true)
	env = envMap(RunnerEnv())
	if env["PATH"] != RunnerPATH || env["HOME"] != RunnerHome || env["XDG_CONFIG_HOME"] != RunnerHome+"/.config" {
		t.Errorf("privileged runner env PATH=%q HOME=%q XDG_CONFIG_HOME=%q", env["PATH"], env["HOME"], env["XDG_CONFIG_HOME"])
	}
}

func TestRunnerBinary(t *testing.T) {
	withPrivileged(t, false)
	cmd := Runner(context.Background(), "sh", nil, "-c", "true")
	if !filepath.IsAbs(cmd.Path) || cmd.Err != nil {
		t.Fatalf("Path %q Err %v", cmd.Path, cmd.Err)
	}
	if cmd.SysProcAttr == nil || cmd.SysProcAttr.Credential != nil {
		t.Errorf("runner helpers keep the runner identity: %+v", cmd.SysProcAttr)
	}

	own := filepath.Join(t.TempDir(), "fake-flow")
	if err := os.WriteFile(own, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if Runner(context.Background(), own, nil).Err != nil {
		t.Error("unprivileged runner refused its own test binary")
	}
	withPrivileged(t, true)
	if os.Geteuid() != 0 {
		if err := Runner(context.Background(), own, nil).Err; err == nil {
			t.Error("privileged runner accepted a binary not owned by root")
		}
	}
	if err := Runner(context.Background(), "/bin/sh", nil).Err; err != nil {
		t.Errorf("root-owned /bin/sh refused: %v", err)
	}
	if cmd := Runner(context.Background(), "no-such-runner-binary", nil); cmd.Err == nil {
		t.Error("missing binary accepted")
	}
}

func TestDetectPrivileged(t *testing.T) {
	dir := t.TempDir()
	for caps, want := range map[string]bool{"00000000000000c0": true, "0000000000000080": false, "0000000000000000": false, "000001ffffffffff": true} {
		p := filepath.Join(dir, caps)
		if err := os.WriteFile(p, []byte("Name:\tx\nCapEff:\t"+caps+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := detectPrivileged(p); got != want {
			t.Errorf("CapEff %s: %v, want %v", caps, got, want)
		}
	}
	if detectPrivileged(filepath.Join(dir, "missing")) {
		t.Error("missing status is privileged")
	}
}

func TestReadFile(t *testing.T) {
	withPrivileged(t, false)
	dir := t.TempDir()
	reg := filepath.Join(dir, "a.png")
	if err := os.WriteFile(reg, []byte("0123456789"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(reg, filepath.Join(dir, "link.png")); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(dir, "fifo.png"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	got, err := ReadFile(ctx, dir, reg, 100)
	if err != nil || !bytes.Equal(got, []byte("0123456789")) {
		t.Fatalf("regular: %q %v", got, err)
	}
	if got, err := ReadFile(ctx, dir, reg, 4); err != nil || len(got) != 5 {
		t.Errorf("size cap: %d bytes %v, want max+1", len(got), err)
	}
	if _, err := ReadFile(ctx, dir, filepath.Join(dir, "link.png"), 100); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Errorf("symlink: %v", err)
	}
	for _, p := range []string{filepath.Join(dir, "fifo.png"), dir, "/dev/null"} {
		if _, err := ReadFile(ctx, dir, p, 100); err == nil || !strings.Contains(err.Error(), "not a regular file") {
			t.Errorf("%s: %v", p, err)
		}
	}
	if _, err := ReadFile(ctx, dir, filepath.Join(dir, "missing"), 100); err == nil {
		t.Error("missing file read")
	}
}

// TestToolEnvVMRegression is a table of the variable names a real agent VM has
// set by its spec (wi_6dbcf297) and whether each reaches a tool.
func TestToolEnvVMRegression(t *testing.T) {
	reach := []string{
		"PATH", "HOME", "USER", "LOGNAME", "LANG", "TERM", "SHELL", "TZ", "LC_ALL",
		// git mTLS and config for Combine
		"GIT_SSL_CAINFO", "GIT_SSL_CERT", "GIT_SSL_KEY", "GIT_SSL_NO_VERIFY",
		"GIT_CONFIG_COUNT", "GIT_CONFIG_KEY_0", "GIT_CONFIG_VALUE_0",
		"GIT_AUTHOR_NAME", "GIT_AUTHOR_EMAIL", "GIT_COMMITTER_NAME", "GIT_COMMITTER_EMAIL",
		"GIT_EDITOR", "GIT_TERMINAL_PROMPT",
		// Nexus, Sharkfin, Flow, Combine, Hive clients
		"NEXUS_URL", "NEXUS_CA_CERT", "NEXUS_CLIENT_CERT", "NEXUS_CLIENT_KEY", "NEXUS_VM_ID",
		"SHARKFIN_IDENTITY", "FLOW_URL", "COMBINE_URL", "HIVE_URL",
		// tool caches and settings
		"GOCACHE", "GOPATH", "GOFLAGS", "GOMODCACHE", "GOPROXY", "GOPRIVATE", "GONOSUMDB", "GOMEMLIMIT",
		"XDG_CACHE_HOME", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_STATE_HOME",
		"COREPACK_HOME", "COREPACK_ENABLE_AUTO_PIN", "EDITOR", "CHROME_BIN",
		"MISE_TRUSTED_CONFIG_PATHS", "SSL_CERT_FILE", "HTTPS_PROXY", "NO_PROXY",
		// same as the acp list (acp/internal/spawn, wi_6dbcf297)
		"LANGUAGE", "VISUAL", "GONOPROXY", "GOTOOLCHAIN", "ALL_PROXY", "all_proxy",
		"NODE_EXTRA_CA_CERTS", "REQUESTS_CA_BUNDLE",
		// the selected phone, serial port and browser
		"NEXUS_DEVICE_ADB", "ANDROID_SERIAL", "NEXUS_DEVICE_SERIAL", "NEXUS_DEVICE_BROWSER", "NEXUS_REMOTE_DEVICES_FILE",
	}
	drop := []string{
		"XDG_RUNTIME_DIR", "DBUS_SESSION_BUS_ADDRESS", "ADJUTANT_WORKER_TRACE_JSON",
		"ADJUTANT_TLS_KEY", "ADJUTANT_NATIVE_API_KEY", "LD_PRELOAD", "LD_LIBRARY_PATH",
		"GIT_CONFIG_GLOBAL", "GIT_DIR", "GIT_EXEC_PATH", "RUNNER_ONLY_MARKER", "SSH_AUTH_SOCK",
		"ADB_VENDOR_KEYS",
		// Allot settings are for the prompt_done hook only (hook.hookOnlyEnv)
		"ALLOT_ACCOUNT", "ALLOT_PROVIDER", "ALLOT_HUB_URL", "ALLOT_TOKEN_FILE",
	}
	var environ []string
	for _, k := range append(append([]string{}, reach...), drop...) {
		environ = append(environ, k+"=v")
	}
	withPrivileged(t, false)
	env := envMap(toolEnv(environ, nil))
	for _, k := range reach {
		if _, ok := env[k]; !ok {
			t.Errorf("tool misses %s", k)
		}
	}
	for _, k := range drop {
		if _, ok := env[k]; ok {
			t.Errorf("tool sees %s", k)
		}
	}
}

// TestToolEnvNoAllot: ALLOT_* set on the runner never reaches a plain tool;
// only the prompt_done hook passes it explicitly.
func TestToolEnvNoAllot(t *testing.T) {
	withPrivileged(t, false)
	t.Setenv("ALLOT_ACCOUNT", "acct")
	t.Setenv("ALLOT_HUB_URL", "https://hub.example.invalid")
	t.Setenv("ALLOT_SOMETHING_NEW", "x")
	for _, kv := range ToolEnv() {
		if strings.HasPrefix(kv, "ALLOT_") {
			t.Errorf("tool sees %s", kv)
		}
	}
}

// TestChildDoesNotSeeInheritedFD opens a descriptor without O_CLOEXEC, as a
// runner inherits from a CI runner or supervisor, and checks that no child
// sees it, with close_range and with the /proc fallback.
func TestChildDoesNotSeeInheritedFD(t *testing.T) {
	withPrivileged(t, false)
	script := `for ((i = 0; i < 1024; i++)); do if [ -e /proc/$$/fd/$i ]; then echo $i; fi; done`
	for _, mode := range []string{"close_range", "proc"} {
		t.Run(mode, func(t *testing.T) {
			if mode == "proc" {
				orig := closeRange
				closeRange = func() error { return syscall.ENOSYS }
				t.Cleanup(func() { closeRange = orig })
			}
			fd, err := syscall.Open("/proc/self/status", syscall.O_RDONLY, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer syscall.Close(fd)
			for name, cmd := range map[string]*exec.Cmd{
				"tool":   Tool(context.Background(), t.TempDir(), nil, "bash", "-c", script),
				"runner": Runner(context.Background(), "bash", nil, "-c", script),
			} {
				out, err := cmd.Output()
				if err != nil {
					t.Fatalf("%s: %v", name, err)
				}
				fds := strings.Fields(string(out))
				slices.Sort(fds)
				if slices.Contains(fds, strconv.Itoa(fd)) || !slices.Equal(fds, []string{"0", "1", "2"}) {
					t.Errorf("%s child fds %v with parent fd %d open, want only 0 1 2", name, fds, fd)
				}
			}
		})
	}
}

// The handoff writer proof reaches no child, though HIVE_ is inherited: not
// from the runner's environment, and not as an explicit value either.
func TestToolEnvDeniesHandoffProof(t *testing.T) {
	const key = "HIVE_HANDOFF_CONTEXT_REF"
	environ := []string{"PATH=/bin", "HIVE_URL=http://hive", key + "=inherited-sentinel"}
	env := envMap(toolEnv(environ, nil))
	if _, ok := env[key]; ok || env["HIVE_URL"] != "http://hive" {
		t.Fatalf("inherited proof passed or HIVE_URL dropped: %v", env)
	}
	if _, ok := envMap(toolEnv(environ, []string{key + "=explicit"}))[key]; ok {
		t.Fatal("explicit proof passed to a tool")
	}
	if _, ok := envMap(runnerEnv(environ, []string{key + "=explicit"}))[key]; ok {
		t.Fatal("explicit proof passed to a runner helper")
	}

	t.Setenv(key, "inherited-sentinel")
	for _, env := range [][]string{nil, ToolEnv(), ToolEnv(key + "=explicit"), append(ToolEnv(), key+"=explicit")} {
		out, err := Tool(context.Background(), t.TempDir(), env, "/bin/sh", "-c", `printf %s "${`+key+`-unset}"`).Output()
		if err != nil {
			t.Fatal(err)
		}
		if string(out) != "unset" {
			t.Fatalf("child saw proof %q, want it unset", out)
		}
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
// a chat sender.
func TestToolEnvStarport(t *testing.T) {
	const senderFile = "SHARKFIN_SENDER_METADATA_FILE"
	environ := []string{"PATH=/bin", "HOME=/root"}
	for _, name := range append(append([]string{}, starportOwn...), starportNever...) {
		environ = append(environ, name+"=vm-"+name)
	}
	// The runner's own metadata file passes as an explicit value only; a sender's
	// identity does not even then.
	explicit := []string{senderFile + "=/state/own.json", "SHARKFIN_SENDER_USERNAME=kaz"}
	senders := []string{"SHARKFIN_SENDER_ID", "SHARKFIN_SENDER_USERNAME", "SHARKFIN_SENDER_TOKEN"}
	for _, split := range []bool{false, true} {
		withPrivileged(t, split)
		env := envMap(toolEnv(environ, nil))
		for _, name := range starportOwn {
			if env[name] != "vm-"+name {
				t.Errorf("split=%v: %s=%q, want the VM's value", split, name, env[name])
			}
		}
		for _, name := range starportNever {
			if _, ok := env[name]; ok {
				t.Errorf("split=%v: %s reaches the tool", split, name)
			}
		}
		for kind, env := range map[string]map[string]string{
			"tool":   envMap(toolEnv(environ, explicit)),
			"runner": envMap(runnerEnv(environ, explicit)),
		} {
			if env[senderFile] != "/state/own.json" {
				t.Errorf("split=%v, %s: %s=%q, want the runner's value", split, kind, senderFile, env[senderFile])
			}
			for _, name := range senders {
				if _, ok := env[name]; ok {
					t.Errorf("split=%v, %s: %s reaches the child", split, kind, name)
				}
			}
		}
	}

	// Tool filters an environment a caller built itself, too.
	withPrivileged(t, false)
	if env := runEnv(t, Tool(context.Background(), t.TempDir(), append(ToolEnv(), explicit...), "env")); env["SHARKFIN_SENDER_USERNAME"] != "" || env[senderFile] != "/state/own.json" {
		t.Errorf("a started tool sees the sender %q and the metadata file %q", env["SHARKFIN_SENDER_USERNAME"], env[senderFile])
	}
}

// The model's tools never see the xAI key or where it is, whether or not the
// runner can switch to the tool user.
func TestToolEnvHidesXAIKey(t *testing.T) {
	names := []string{"XAI_API_KEY", "XAI_API_KEY_FILE", "ADJUTANT_XAI_API_KEY", "ADJUTANT_XAI_API_KEY_FILE"}
	for _, k := range names {
		t.Setenv(k, "xai-should-not-leak")
	}
	check := func(what string, env []string) {
		t.Helper()
		if s := strings.Join(env, "\n"); strings.Contains(s, "XAI_") || strings.Contains(s, "xai-should-not-leak") {
			t.Errorf("%s: the environment holds an xAI key variable", what)
		}
	}
	for _, split := range []bool{false, true} {
		withPrivileged(t, split)
		check("tool", Tool(context.Background(), t.TempDir(), nil, "env").Env)
		check("tool with values", Tool(context.Background(), t.TempDir(), ToolEnv("EXTRA=1"), "env").Env)
		check("runner helper", RunnerEnv())
	}
	withPrivileged(t, false)
	env := runEnv(t, Tool(context.Background(), t.TempDir(), nil, "env"))
	for _, k := range names {
		if _, ok := env[k]; ok {
			t.Errorf("a child sees %s", k)
		}
	}
}
