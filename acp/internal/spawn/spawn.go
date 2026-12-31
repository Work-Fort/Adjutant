// SPDX-License-Identifier: Apache-2.0

// Package spawn is the one place where the runner starts child processes
// (design wi_b3fc4cb1 rev 2, section 4). A lint test bans exec.Command and
// exec.CommandContext everywhere else in the module.
//
// There are two classes of child:
//
//   - Tool: everything that runs code a model, a repo or a provider chooses (the
//     ACP agent, hooks, git on the checkout, provider sign-ins). It runs as the
//     tool user (UID/GID 1000, no supplementary groups) in its own process
//     group, with an allowlisted environment and no extra file descriptors.
//   - Runner: helpers that belong to the runner (sharkfin watch, flow, adb
//     connect). They run with a fixed PATH, the runner's HOME and no LD_* or
//     GIT_* variables.
//
// Without CAP_SETUID and CAP_SETGID (the image does not drop privileges yet),
// tools run as the current user and the runner keeps its current HOME and
// working directory, so behaviour is unchanged until the UID split ships.
package spawn

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
)

const (
	// ToolUID and ToolGID are the tool user (agent).
	ToolUID = 1000
	ToolGID = 1000
	// ToolHome is the tool user's HOME.
	ToolHome = "/home/agent"
	// RunnerHome is the runner user's HOME.
	RunnerHome = "/var/lib/adjutant"
	// RunnerPath is the PATH of runner helpers.
	RunnerPath = "/usr/local/bin:/usr/bin:/bin"
)

// Linux capability numbers.
const (
	capSetgid = 6
	capSetuid = 7
)

// canSwitch reports whether the runner can start children as another user. It
// is a seam for tests.
var canSwitch = func() bool {
	return hasCaps(readCapEff(), capSetuid, capSetgid)
}

// geteuid and getegid are seams for tests.
var (
	geteuid = os.Geteuid
	getegid = os.Getegid
)

// Split reports whether the UID split is active: the runner holds CAP_SETUID
// and CAP_SETGID, so tools run as the tool user.
func Split() bool { return canSwitch() }

func readCapEff() uint64 {
	data, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return 0
	}
	for line := range strings.Lines(string(data)) {
		if v, ok := strings.CutPrefix(line, "CapEff:"); ok {
			n, err := strconv.ParseUint(strings.TrimSpace(v), 16, 64)
			if err != nil {
				return 0
			}
			return n
		}
	}
	return 0
}

func hasCaps(eff uint64, caps ...uint) bool {
	for _, c := range caps {
		if eff&(1<<c) == 0 {
			return false
		}
	}
	return true
}

// Options shape a child.
type Options struct {
	// Dir is the working directory. A tool's is the checkout.
	Dir string
	// Env holds explicit values for this child. They are added after the
	// allowlisted inherited environment and win over it.
	Env []string
	// Drop names inherited variables to leave out even if allowlisted (for
	// example the account variables a profile replaces).
	Drop []string
	// Base, when not nil, is a caller-built environment that started from
	// os.Environ() (for example git's environment with credential settings).
	// A value that is the same as an inherited one passes only if allowlisted;
	// a value the caller added or changed passes like Env. An inherited
	// variable missing from Base is left out.
	Base []string
	// Environ, when not nil, is the child's whole environment; the caller
	// built it from its own allowlist. Env, Base and Drop are ignored.
	Environ []string
}

// toolAllow are inherited variables a tool keeps by exact name.
var toolAllow = []string{
	"PATH", "USER", "LOGNAME", "LANG", "LANGUAGE", "TERM", "SHELL", "TZ",
	"GIT_TERMINAL_PROMPT", "GIT_CONFIG_NOSYSTEM", "GIT_CONFIG_COUNT",
	"GIT_EDITOR", "GIT_PAGER", "EDITOR", "VISUAL",
	// Go toolchain caches and settings the VM spec points at the agent's disk.
	"GOCACHE", "GOPATH", "GOFLAGS", "GOMODCACHE", "GOPROXY", "GOPRIVATE",
	"GONOSUMDB", "GONOPROXY", "GOMEMLIMIT", "GOTOOLCHAIN",
	// Node and browser tooling.
	"COREPACK_HOME", "COREPACK_ENABLE_AUTO_PIN", "CHROME_BIN",
	// Network settings the provider and tools need to reach their services.
	"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "ALL_PROXY",
	"http_proxy", "https_proxy", "no_proxy", "all_proxy",
	"SSL_CERT_FILE", "SSL_CERT_DIR", "NODE_EXTRA_CA_CERTS", "REQUESTS_CA_BUNDLE",
	// the runner's tool-only socket (`adjutant cron`)
	"ADJUTANT_TOOLS_SOCKET",
	// The agent's own Starport address and sign-in. By name, not by prefix: the
	// other STARPORT_* are settings of the Starport service, not of its CLI.
	"STARPORT_URL", "STARPORT_PYLON_URL", "STARPORT_CATALOG_URL", "STARPORT_CATALOG_ID",
	"STARPORT_TOKEN", "STARPORT_TOKEN_FILE", "STARPORT_CREDENTIALS_FILE",
	"STARPORT_CA_CERT", "STARPORT_CLIENT_CERT", "STARPORT_CLIENT_KEY",
	// Devices a tool may drive (NEXUS_DEVICE_ADB, NEXUS_DEVICE_SERIAL and
	// NEXUS_DEVICE_BROWSER are covered by NEXUS_). The ADB
	// key stays with the runner, whose adb server the tools use.
	"ANDROID_SERIAL",
	// Provider sign-ins that are tool-owned (out of scope of the threat model).
	"GH_TOKEN", "GITHUB_TOKEN",
}

// toolAllowPrefix are inherited variable prefixes a tool keeps: mise, locale,
// XDG base directories, provider variables for the ACP agent and tool-owned
// CLI config.
//
// GIT_SSL_*, GIT_CONFIG_KEY_/VALUE_* (with GIT_CONFIG_COUNT above) and NEXUS_*
// carry client certificates and keys: git's mTLS to Combine and the Nexus CLI's
// client cert on Lead VMs. They are tool-usable credentials, the same class as
// git credentials and the Sharkfin identity the design already hands to tools
// (wi_b3fc4cb1 §1), so the agent and its tools keep them. Runner-only secrets
// (ADJUTANT_*, such as ADJUTANT_TLS_KEY) never match a prefix here.
var toolAllowPrefix = []string{
	"MISE_", "LC_", "XDG_",
	"ANTHROPIC_", "CLAUDE_", "GEMINI_", "GOOGLE_", "AGY_", "COPILOT_", "OPENAI_", "CODEX_",
	"SHARKFIN_", "FLOW_", "COMBINE_", "HIVE_", "NEXUS_",
	"GIT_SSL_", "GIT_CONFIG_KEY_", "GIT_CONFIG_VALUE_", "GIT_AUTHOR_", "GIT_COMMITTER_",
}

// toolDeny are never passed to a tool, inherited or explicit.
// HIVE_HANDOFF_CONTEXT_REF is the hive CLI's handoff writer proof: the runner
// keeps it to itself and saves notes itself, so no child ever carries one
// (also not one inherited from whatever started the runner).
var toolDeny = []string{
	"DBUS_SESSION_BUS_ADDRESS",
	"ADJUTANT_WORKER_TRACE_JSON",
	HandoffProofEnv,
}

// HandoffProofEnv is the variable the hive CLI reads a handoff writer proof
// from. No child of the runner, tool or helper, ever gets it.
const HandoffProofEnv = "HIVE_HANDOFF_CONTEXT_REF"

// toolNoInherit are inherited variables a tool never keeps even though a
// prefix matches; an explicit value (for example a sign-in's own runtime
// directory) still passes. XDG_RUNTIME_DIR is the runner's session directory,
// next to its bus.
var toolNoInherit = []string{
	"XDG_RUNTIME_DIR",
}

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

// noBus points every tool away from a session bus, so headless tools never
// block on a keyring and never see the runner's bus.
const noBus = "DBUS_SESSION_BUS_ADDRESS=unix:path=/nonexistent"

// testPrefixes are extra inherited prefixes allowed by AllowPrefixForTesting.
var testPrefixes []string

// AllowPrefixForTesting lets tools inherit variables with the given prefixes
// (for example a fake agent's FAKE_* settings) until restore is called. Only
// tests call it.
func AllowPrefixForTesting(prefixes ...string) (restore func()) {
	old := testPrefixes
	testPrefixes = append(slices.Clone(old), prefixes...)
	return func() { testPrefixes = old }
}

// serviceSettings are the WorkFort services' variables among toolAllow and
// toolAllowPrefix.
var serviceSettings = []string{"SHARKFIN_", "FLOW_", "COMBINE_", "HIVE_", "NEXUS_", "STARPORT_"}

var withholdServices atomic.Bool

// WithholdServices keeps the settings and credentials of the WorkFort services
// (such as HIVE_TOKEN) from every later child that would inherit them. The
// sign-in keeper calls it: its children are provider CLIs, not an agent's tools.
func WithholdServices() { withholdServices.Store(true) }

// ToolAllowed reports whether an inherited variable reaches a tool.
func ToolAllowed(name string) bool {
	if slices.Contains(toolDeny, name) || slices.Contains(toolNoInherit, name) || senderOverride(name, true) {
		return false
	}
	if withholdServices.Load() && slices.ContainsFunc(serviceSettings, func(p string) bool { return strings.HasPrefix(name, p) }) {
		return false
	}
	if slices.Contains(toolAllow, name) {
		return true
	}
	for _, p := range slices.Concat(toolAllowPrefix, testPrefixes) {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}

// ToolInherited is the part of parent that a tool inherits, without the names
// in drop.
func ToolInherited(parent []string, drop ...string) []string {
	var out []string
	for _, kv := range parent {
		name, _, _ := strings.Cut(kv, "=")
		if ToolAllowed(name) && !slices.Contains(drop, name) {
			out = append(out, kv)
		}
	}
	return out
}

// ToolEnv is the whole environment of a tool child built from parent.
func ToolEnv(parent []string, opts Options) []string {
	if opts.Environ != nil {
		return append(withoutDenied(opts.Environ), noBus)
	}
	// With a Base, the inherited part comes from Base alone (below), so a name
	// the caller removed from its copy of os.Environ() stays out even when it
	// is allowlisted (for example GIT_AUTHOR_* for the runner's own save).
	var env []string
	if opts.Base == nil {
		env = ToolInherited(parent, opts.Drop...)
	}
	env = slices.DeleteFunc(env, func(kv string) bool { return strings.HasPrefix(kv, "HOME=") })
	env = append(env, "HOME="+toolHome(parent))
	if opts.Base != nil {
		inherited := map[string]bool{}
		for _, kv := range parent {
			inherited[kv] = true
		}
		for _, kv := range withoutDenied(opts.Base) {
			name, _, _ := strings.Cut(kv, "=")
			if name == "HOME" && inherited[kv] {
				continue
			}
			if !inherited[kv] || (ToolAllowed(name) && !slices.Contains(opts.Drop, name)) {
				env = append(env, kv)
			}
		}
	}
	env = append(env, withoutDenied(opts.Env)...)
	env = append(env, noBus)
	return dedup(env)
}

func toolHome(parent []string) string {
	if canSwitch() {
		return ToolHome
	}
	if h := lookup(parent, "HOME"); h != "" {
		return h
	}
	return ToolHome
}

// Tool returns a command for a tool child. The caller sets stdio and starts it.
func Tool(ctx context.Context, name string, args []string, opts Options) *exec.Cmd {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = opts.Dir
	cmd.Env = ToolEnv(os.Environ(), opts)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if canSwitch() && (geteuid() != ToolUID || getegid() != ToolGID) {
		cmd.SysProcAttr.Credential = &syscall.Credential{Uid: ToolUID, Gid: ToolGID, Groups: []uint32{}}
	}
	cmd.ExtraFiles = nil
	if err := Blocked(); err != nil {
		cmd.Err = err
	}
	return cmd
}

// RunnerEnv is the whole environment of a runner helper built from parent.
// LD_* and GIT_* never pass; PATH is fixed; with the UID split HOME and XDG_*
// are the runner's own.
func RunnerEnv(parent []string, opts Options) []string {
	split := canSwitch()
	src := parent
	if opts.Environ != nil {
		src = opts.Environ
	}
	keep := func(kv string, inherited bool) bool {
		name, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(name, "LD_") || strings.HasPrefix(name, "GIT_") || name == "PATH" || name == HandoffProofEnv || senderOverride(name, inherited) {
			return false
		}
		if split && (name == "HOME" || strings.HasPrefix(name, "XDG_") || name == "TMPDIR") {
			return false
		}
		return !slices.Contains(opts.Drop, name)
	}
	var env []string
	for _, kv := range src {
		if keep(kv, true) {
			env = append(env, kv)
		}
	}
	env = append(env, "PATH="+RunnerPath)
	if split {
		env = append(env,
			"HOME="+RunnerHome,
			"TMPDIR="+filepath.Join(RunnerHome, "tmp"),
			"XDG_CONFIG_HOME="+filepath.Join(RunnerHome, ".config"),
			"XDG_CACHE_HOME="+filepath.Join(RunnerHome, ".cache"),
			"XDG_DATA_HOME="+filepath.Join(RunnerHome, ".local/share"),
			"XDG_STATE_HOME="+filepath.Join(RunnerHome, ".local/state"),
		)
	}
	if opts.Environ == nil {
		for _, kv := range opts.Env {
			if keep(kv, false) {
				env = append(env, kv)
			}
		}
	}
	return dedup(env)
}

// Runner returns a command for a runner helper. name is resolved to an
// absolute path; with the UID split only through RunnerPath and folders that
// nobody but root can change (resolveTrusted), and the working directory defaults
// to the runner's HOME (never the workspace). After Block it returns an error.
func Runner(ctx context.Context, name string, args []string, opts Options) (*exec.Cmd, error) {
	if err := Blocked(); err != nil {
		return nil, err
	}
	bin, err := resolve(name)
	if err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Env = RunnerEnv(os.Environ(), opts)
	cmd.Dir = opts.Dir
	if canSwitch() && cmd.Dir == "" {
		cmd.Dir = RunnerHome
	}
	cmd.ExtraFiles = nil
	return cmd, nil
}

func resolve(name string) (string, error) {
	if canSwitch() {
		return resolveTrusted(name, RunnerPath)
	}
	if filepath.IsAbs(name) {
		return name, nil
	}
	p, err := exec.LookPath(name)
	if err != nil {
		return "", err
	}
	return filepath.Abs(p)
}

func lookup(env []string, name string) string {
	for i := len(env) - 1; i >= 0; i-- {
		if v, ok := strings.CutPrefix(env[i], name+"="); ok {
			return v
		}
	}
	return ""
}

func withoutDenied(env []string) []string {
	return slices.DeleteFunc(slices.Clone(env), func(kv string) bool {
		name, _, _ := strings.Cut(kv, "=")
		return slices.Contains(toolDeny, name) || senderOverride(name, false)
	})
}

// dedup keeps the last value of each name, in first-seen order.
func dedup(env []string) []string {
	last := map[string]int{}
	for i, kv := range env {
		name, _, _ := strings.Cut(kv, "=")
		last[name] = i
	}
	out := make([]string, 0, len(last))
	for i, kv := range env {
		name, _, _ := strings.Cut(kv, "=")
		if last[name] == i {
			out = append(out, kv)
		}
	}
	return out
}
