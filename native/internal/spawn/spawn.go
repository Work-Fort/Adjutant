// SPDX-License-Identifier: Apache-2.0

// Package spawn is the one path by which the native runner starts a child
// process (design wi_b3fc4cb1 rev 2, section 4). There are two kinds:
//
//   - Tool: anything the model, the repository or a hook can influence (bash
//     tool, jobs, hooks, git on the checkout). It runs as the tool identity
//     (UID/GID 1000, no supplementary groups) in its own process group, in the
//     checkout, with an allowlisted environment.
//   - Runner: helpers that belong to the runner (sharkfin, flow, adb connect).
//     They are called by absolute path, with a fixed PATH and the runner HOME,
//     and never get LD_* or GIT_* variables.
//
// Only stdin, stdout and stderr cross to a child: ExtraFiles stays empty, Go
// opens its own descriptors close-on-exec, and Tool and Runner mark every other
// descriptor above 2 close-on-exec before building the command (closeStrayFDs),
// including ones the runner inherited.
//
// Until the runner drops privileges at startup (a later build item) it usually
// lacks CAP_SETUID. Then children run as the current UID and keep the current
// HOME, so nothing changes for a runner that already runs as the tool user.
package spawn

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
)

const (
	// ToolUID and ToolGID are the tool identity (`agent`).
	ToolUID = 1000
	ToolGID = 1000
	// ToolHome is HOME for tools once the runner can switch to ToolUID.
	ToolHome = "/home/agent"
	// RunnerHome is HOME for runner helpers once the runner runs as its own
	// identity.
	RunnerHome = "/var/lib/adjutant"
	// RunnerPATH is the only PATH a runner helper sees.
	RunnerPATH = "/usr/local/bin:/usr/bin:/bin"
)

// capSetUID and capSetGID are the bit numbers in CapEff.
const (
	capSetGID = 6
	capSetUID = 7
)

// privileged reports whether the runner can switch children to ToolUID. It is
// read once; tests replace it with SetPrivileged.
var privileged atomic.Pointer[bool]

// Split reports whether the UID split is active: the runner can start tools as
// the tool user.
func Split() bool { return isPrivileged() }

func isPrivileged() bool {
	if p := privileged.Load(); p != nil {
		return *p
	}
	v := detectPrivileged("/proc/self/status")
	privileged.CompareAndSwap(nil, &v)
	return *privileged.Load()
}

// SetPrivileged overrides the CAP_SETUID detection (a test seam) and returns a
// function that restores the previous state.
func SetPrivileged(v bool) (restore func()) {
	old := privileged.Swap(&v)
	return func() { privileged.Store(old) }
}

// detectPrivileged reports whether CapEff in status holds CAP_SETUID and
// CAP_SETGID.
func detectPrivileged(status string) bool {
	f, err := os.Open(status)
	if err != nil {
		return false
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		v, ok := strings.CutPrefix(sc.Text(), "CapEff:")
		if !ok {
			continue
		}
		caps, err := strconv.ParseUint(strings.TrimSpace(v), 16, 64)
		if err != nil {
			return false
		}
		return caps&(1<<capSetUID) != 0 && caps&(1<<capSetGID) != 0
	}
	return false
}

// toolKeys and toolPrefixes are the variables a tool inherits from the runner
// (section 4 allowlist plus the tool-class values: tool-owned client config for
// Sharkfin, Flow and Combine, the device lease, and the outbound proxy).
var (
	toolKeys = set("PATH", "HOME", "USER", "LOGNAME", "LANG", "LANGUAGE", "TERM", "SHELL", "TZ",
		"GIT_TERMINAL_PROMPT", "GIT_CONFIG_NOSYSTEM", "GIT_EDITOR", "GIT_PAGER",
		// git client config for the checkout (tool credentials, design §1);
		// GIT_SSL_* is a prefix below
		"GIT_CONFIG_COUNT",
		// Go, XDG, corepack and editor settings agents' tools rely on (same list
		// as the acp module, wi_6dbcf297); XDG_RUNTIME_DIR stays denied
		"GOCACHE", "GOPATH", "GOFLAGS", "GOMODCACHE", "GOPROXY", "GOPRIVATE", "GONOSUMDB", "GONOPROXY", "GOMEMLIMIT", "GOTOOLCHAIN",
		"XDG_CACHE_HOME", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_STATE_HOME",
		"COREPACK_HOME", "COREPACK_ENABLE_AUTO_PIN", "EDITOR", "VISUAL", "CHROME_BIN",
		"NEXUS_DEVICE_ADB", "ANDROID_SERIAL", "NEXUS_DEVICE_SERIAL", "NEXUS_DEVICE_BROWSER", "NEXUS_REMOTE_DEVICES_FILE",
		"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "ALL_PROXY", "http_proxy", "https_proxy", "no_proxy", "all_proxy",
		"SSL_CERT_FILE", "SSL_CERT_DIR", "NODE_EXTRA_CA_CERTS", "REQUESTS_CA_BUNDLE", "ADJUTANT_TOOLS_DIR",
		// the runner's tool-only socket (`adjutant cron`, `adjutant bg`)
		"ADJUTANT_TOOLS_SOCKET",
		// The agent's own Starport address and sign-in. By name, not by prefix: the
		// other STARPORT_* are settings of the Starport service, not of its CLI.
		"STARPORT_URL", "STARPORT_PYLON_URL", "STARPORT_CATALOG_URL", "STARPORT_CATALOG_ID",
		"STARPORT_TOKEN", "STARPORT_TOKEN_FILE", "STARPORT_CREDENTIALS_FILE",
		"STARPORT_CA_CERT", "STARPORT_CLIENT_CERT", "STARPORT_CLIENT_KEY")
	toolPrefixes = []string{"MISE_", "LC_", "SHARKFIN_", "FLOW_", "COMBINE_", "HIVE_", "NEXUS_",
		"GIT_SSL_", "GIT_CONFIG_KEY_", "GIT_CONFIG_VALUE_", "GIT_AUTHOR_", "GIT_COMMITTER_"}

	runnerKeys     = set("LANG", "TZ", "HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "http_proxy", "https_proxy", "no_proxy", "SSL_CERT_FILE", "SSL_CERT_DIR")
	runnerPrefixes = []string{"LC_", "SHARKFIN_", "FLOW_"}

	// denied never reaches any child, not even as an explicit value. The
	// handoff writer proof stays runner-side (the save_handoff tool), so it
	// is denied even under the allowed HIVE_ prefix.
	denied = set("DBUS_SESSION_BUS_ADDRESS", "ADJUTANT_WORKER_TRACE_JSON", "XDG_RUNTIME_DIR", "HIVE_HANDOFF_CONTEXT_REF")
)

// senderMetadataEnv names the file with the agent's own metadata that the runner
// writes for the sharkfin CLI.
const senderMetadataEnv = "SHARKFIN_SENDER_METADATA_FILE"

// senderOverride reports whether name would make a CLI act as somebody else,
// such as the sender of a chat message. An agent only ever acts as itself, so no
// child gets one. senderMetadataEnv describes the agent itself, but only as an
// explicit value of the runner: an inherited one is dropped, too.
func senderOverride(name string, inherited bool) bool {
	return strings.HasPrefix(name, "SHARKFIN_SENDER_") && (inherited || name != senderMetadataEnv)
}

// testPrefixes are extra inherited prefixes for both kinds, set only by tests
// whose fake helpers read their own variables (AllowEnvPrefixForTest).
var testPrefixes atomic.Pointer[[]string]

// AllowEnvPrefixForTest lets variables with these prefixes through to every
// child. It is a test seam for fake CLIs (such as FAKE_*); production code never
// calls it.
func AllowEnvPrefixForTest(prefixes ...string) {
	p := append([]string(nil), prefixes...)
	testPrefixes.Store(&p)
}

func set(keys ...string) map[string]struct{} {
	m := make(map[string]struct{}, len(keys))
	for _, k := range keys {
		m[k] = struct{}{}
	}
	return m
}

func allowed(k string, keys map[string]struct{}, prefixes []string) bool {
	if senderOverride(k, true) {
		return false
	}
	if _, ok := keys[k]; ok {
		return true
	}
	if p := testPrefixes.Load(); p != nil {
		for _, pre := range *p {
			if strings.HasPrefix(k, pre) {
				return true
			}
		}
	}
	for _, p := range prefixes {
		if strings.HasPrefix(k, p) {
			return true
		}
	}
	return false
}

func deniedKey(k string, runner bool) bool {
	if _, ok := denied[k]; ok {
		return true
	}
	if strings.HasPrefix(k, "LD_") || senderOverride(k, false) {
		return true
	}
	return runner && strings.HasPrefix(k, "GIT_")
}

// merge returns base with extra applied on top (a later value wins), without
// denied keys, in a stable order.
func merge(base, extra []string, runner bool) []string {
	idx := map[string]int{}
	var out []string
	for _, src := range [][]string{base, extra} {
		for _, kv := range src {
			k, _, ok := strings.Cut(kv, "=")
			if !ok || k == "" || deniedKey(k, runner) {
				continue
			}
			if i, seen := idx[k]; seen {
				out[i] = kv
				continue
			}
			idx[k] = len(out)
			out = append(out, kv)
		}
	}
	return out
}

// ToolEnv returns the environment of a tool: the allowlisted part of the
// runner's environment, HOME set for the tool identity, then extra (explicit
// tool-class values chosen by the caller). Denied keys are dropped everywhere.
func ToolEnv(extra ...string) []string {
	return toolEnv(os.Environ(), extra)
}

func toolEnv(environ, extra []string) []string {
	var base []string
	for _, kv := range environ {
		k, _, _ := strings.Cut(kv, "=")
		if allowed(k, toolKeys, toolPrefixes) {
			base = append(base, kv)
		}
	}
	if isPrivileged() {
		base = append(base, "HOME="+ToolHome, "USER=agent", "LOGNAME=agent")
	}
	return merge(base, extra, false)
}

// RunnerEnv returns the environment of a runner helper: RunnerPATH, the runner
// HOME and XDG directories, the allowlisted runner client variables, then extra.
// It never holds LD_* or GIT_* variables.
func RunnerEnv(extra ...string) []string {
	return runnerEnv(os.Environ(), extra)
}

func runnerEnv(environ, extra []string) []string {
	base := []string{"PATH=" + RunnerPATH}
	home := os.Getenv("HOME")
	if isPrivileged() || home == "" {
		home = RunnerHome
		base = append(base,
			"XDG_CONFIG_HOME="+filepath.Join(home, ".config"),
			"XDG_STATE_HOME="+filepath.Join(home, ".local", "state"),
			"XDG_DATA_HOME="+filepath.Join(home, ".local", "share"),
			"XDG_CACHE_HOME="+filepath.Join(home, ".cache"))
	}
	base = append(base, "HOME="+home)
	for _, kv := range environ {
		k, _, _ := strings.Cut(kv, "=")
		if allowed(k, runnerKeys, runnerPrefixes) {
			base = append(base, kv)
		}
	}
	return merge(base, extra, true)
}

// Tool returns a command for the tool identity: credential 1000:1000 without
// groups when the runner can switch (see SetPrivileged), its own process group,
// no ambient caps, no extra files, dir as working directory (the checkout) and
// env as built by ToolEnv. A nil env means ToolEnv(). Cancelling ctx kills the
// whole process group.
func Tool(ctx context.Context, dir string, env []string, name string, args ...string) *exec.Cmd {
	closeStrayFDs()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	if env == nil {
		env = ToolEnv()
	}
	cmd.Env = merge(nil, env, false)
	cmd.SysProcAttr = toolAttr()
	if err := Blocked(); err != nil {
		cmd.Err = err
	}
	cmd.Cancel = func() error {
		if err := KillGroup(cmd); err == nil {
			return nil
		}
		return cmd.Process.Kill()
	}
	return cmd
}

func toolAttr() *syscall.SysProcAttr {
	attr := &syscall.SysProcAttr{Setpgid: true}
	if isPrivileged() {
		attr.Credential = &syscall.Credential{Uid: ToolUID, Gid: ToolGID, Groups: []uint32{}}
	}
	return attr
}

// Runner returns a command for a runner helper. bin is resolved to an absolute
// path; once the runner can switch identities only through RunnerPATH and folders
// that nobody but root can change (resolveTrusted), or Start fails. After Block it
// fails, too. The working directory is the runner HOME (never the workspace) when it exists,
// and env is extra on top of RunnerEnv.
func Runner(ctx context.Context, bin string, extra []string, args ...string) *exec.Cmd {
	closeStrayFDs()
	path, err := resolve(bin)
	cmd := exec.CommandContext(ctx, path, args...)
	if err != nil {
		cmd.Err = err
	}
	if err := Blocked(); err != nil {
		cmd.Err = err
	}
	cmd.Env = RunnerEnv(extra...)
	if isPrivileged() {
		if info, statErr := os.Stat(RunnerHome); statErr == nil && info.IsDir() {
			cmd.Dir = RunnerHome
		} else {
			cmd.Dir = "/"
		}
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	return cmd
}

func resolve(bin string) (string, error) {
	if bin == "" {
		return "", fmt.Errorf("spawn: empty runner binary")
	}
	if isPrivileged() {
		path, err := resolveTrusted(bin, RunnerPATH)
		if err != nil {
			return bin, err
		}
		return path, nil
	}
	if filepath.IsAbs(bin) {
		return bin, nil
	}
	p, err := exec.LookPath(bin)
	if err != nil {
		return bin, err
	}
	path, err := filepath.Abs(p)
	if err != nil {
		return bin, err
	}
	return path, nil
}

// KillGroup kills what is left of the process group of a started cmd.
func KillGroup(cmd *exec.Cmd) error {
	if cmd.Process == nil || cmd.Process.Pid <= 0 {
		return nil
	}
	return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
}
