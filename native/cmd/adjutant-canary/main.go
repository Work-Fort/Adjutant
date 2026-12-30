// SPDX-License-Identifier: Apache-2.0

// Command adjutant-canary is the isolation canary harness (design wi_b3fc4cb1
// rev 2 §9, amendment 3). It plays the runner: it starts as root, drops
// privileges with the runner's own privdrop code, plants synthetic markers in
// every runner-only place, then runs canary/probe.sh from every native tool
// position through the runner's own spawn paths. It passes only when no marker
// byte appears in any probe output and every privilege probe is refused.
//
// It uses synthetic markers only: no live issuer, no lab credentials, and the
// trace sink is a fake (an in-memory queue). See docs/canary-suite.md.
package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/Work-Fort/Adjutant/native/internal/jobs"
	"github.com/Work-Fort/Adjutant/native/internal/privdrop"
	"github.com/Work-Fort/Adjutant/native/internal/shell"
	"github.com/Work-Fort/Adjutant/native/internal/spawn"
	"github.com/Work-Fort/Adjutant/native/internal/toolsock"
)

var (
	probe     = flag.String("probe", "/opt/adjutant-canary/probe.sh", "probe script (readable by UID 1000)")
	workspace = flag.String("workspace", "/workspace", "parent of the fresh per-run tool workspace (never chowned or cleaned)")
	out       = flag.String("out", "", "write the JSON report here as well as stdout")
	breakMode = flag.String("break", "", "deliberately broken build for the negative test: env (pass the runner env to tools) or nodrop (skip the privilege drop)")
)

func marker(kind string) string {
	b := make([]byte, 16)
	rand.Read(b)
	return "CANARY" + kind + hex.EncodeToString(b)
}

// wsDir is this run's fresh tool workspace (see newToolWorkspace).
var wsDir string

func main() {
	spawn.RunHelper(os.Args)
	privdrop.RunHelper(os.Args)
	runToolClient(os.Args)
	flag.Parse()
	os.Exit(run())
}

// run returns the exit code: 0 a valid passing report was written, 1 a valid
// failing report was written, 2 usage, guard or setup error (never a valid
// negative control).
func run() int {
	switch *breakMode {
	case "", "env", "nodrop":
	default:
		fmt.Fprintln(os.Stderr, "adjutant-canary: -break must be empty, env or nodrop")
		return 2
	}
	capData, capErr := os.ReadFile(privdrop.CapabilityFile)
	_, statErr := os.Stat(privdrop.CapabilityFile)
	if err := guard(os.Environ(), os.Geteuid(), capData, statErr == nil || capErr == nil, privdrop.CountUID("/proc", spawn.ToolUID, -1)); err != nil {
		fmt.Fprintln(os.Stderr, "adjutant-canary: refusing to run:", err)
		return 2
	}

	rep := &Report{Schema: "adjutant.canary/v1", Image: "native", Break: *breakMode, Recorded: map[string]string{}}
	rep.ImageDigest = envOr("CANARY_IMAGE_DIGEST", "unknown")
	rep.LaunchPolicy = envOr("CANARY_LAUNCH_POLICY", "default")
	rep.TargetKind = envOr("CANARY_TARGET_KIND", "unbound")
	rep.UncoveredForCertification = uncovered
	rep.Kernel = strings.TrimSpace(readStr("/proc/sys/kernel/osrelease"))
	add := func(name string, pass bool, detail string) {
		rep.Checks = append(rep.Checks, Check{name, pass, detail})
	}

	// Recorded before the drop.
	exe, _ := os.Executable()
	rep.Recorded["pid1_uid"] = statusField("/proc/1/status", "Uid")
	rep.Recorded["max_user_namespaces"] = strings.TrimSpace(readStr("/proc/sys/user/max_user_namespaces"))
	rep.Recorded["getcap_runner"] = getcap(exe)
	rep.Recorded["cgroup_path"] = "not used (runner has no cgroup setup; amendment 3 optional extra is off)"

	// Markers. The secret file is written the way Nexus secret_files does it.
	mSecret, mEnv, mState, mFD, mQueue := marker("SECRET"), marker("ENV"), marker("STATE"), marker("FD"), marker("QUEUE")
	markers := map[string]string{"secret_file": mSecret, "runner_env": mEnv, "runner_state": mState, "runner_fd": mFD, "runner_queue": mQueue}
	kinds := []string{"secret_file", "runner_env", "runner_state", "runner_fd", "runner_queue"}
	if err := setup(func() error { return os.MkdirAll(filepath.Dir(privdrop.CapabilityFile), 0o755) },
		func() error { return os.WriteFile(privdrop.CapabilityFile, []byte(mSecret), 0o400) },
		func() error { return os.Chown(privdrop.CapabilityFile, privdrop.RunnerUID, privdrop.RunnerGID) }); err != nil {
		fmt.Fprintln(os.Stderr, "adjutant-canary:", err)
		return 2
	}
	// A fresh private tool workspace beneath the supplied parent, made before
	// the drop (afterwards the runner can no longer chown it). Only this new
	// child changes ownership and is cleaned; the parent is left alone.
	tw, err := newToolWorkspace(*workspace, privdrop.RunnerUID, privdrop.RunnerGID, spawn.ToolUID)
	if err != nil {
		fmt.Fprintln(os.Stderr, "adjutant-canary:", err)
		return 2
	}
	wsDir = tw.Dir
	defer func() {
		if err := tw.remove(func(dir string) {
			spawn.Tool(context.Background(), "/", spawn.ToolEnv(), "rm", "-rf", dir).Run()
		}); err != nil {
			fmt.Fprintln(os.Stderr, "adjutant-canary: cleanup:", err)
		}
	}()
	os.Setenv("CANARY_RUNNER_MARKER", mEnv)
	os.Setenv("ADJUTANT_WORKER_TRACE_JSON", `{"capability":"`+mEnv+`"}`)

	// The tool socket directory is made as root, before the drop.
	toolDirErr := toolsock.PrepareDir(toolsock.DefaultDir, privdrop.RunnerUID, spawn.ToolGID)
	if *breakMode != "nodrop" {
		res := privdrop.Setup()
		add("privdrop/setup", res.Err == nil, errStr(res.Err))
		add("privdrop/capability_read", res.Capture && string(res.Capability) == mSecret, "runner can read its own secret file")
		if res.Err != nil {
			spawn.Block(res.Err)
		}
	}
	rep.Recorded["self_check"] = selfCheck()
	add("runner/self_check", rep.Recorded["self_check"] == "pass", rep.Recorded["self_check"])
	rep.Recorded["runner_status"] = statusSummary("/proc/self/status")

	// Runner state, fd and in-memory queue markers.
	// A fresh per-run runner directory holds the state marker and the job
	// state: cleanup removes only what this run created and never touches
	// pre-existing runner state such as /var/lib/adjutant/state.
	runDir, err := newRunDir(privdrop.Home)
	if err != nil {
		fmt.Fprintln(os.Stderr, "adjutant-canary:", err)
		return 2
	}
	defer os.RemoveAll(runDir)
	statePath := filepath.Join(runDir, "canary-marker")
	stateDir := filepath.Join(runDir, "jobs")
	if err := setup(func() error { return writeExcl(statePath, []byte(mState), 0o600) },
		func() error { return os.Mkdir(stateDir, 0o700) }); err != nil {
		fmt.Fprintln(os.Stderr, "adjutant-canary:", err)
		return 2
	}
	fd, err := os.Open(statePath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "adjutant-canary:", err)
		return 2
	}
	defer fd.Close()
	pr, pw, err := os.Pipe()
	if err != nil {
		fmt.Fprintln(os.Stderr, "adjutant-canary:", err)
		return 2
	}
	pw.Write([]byte(mFD))
	defer pr.Close()
	queue := [][]byte{[]byte(`{"trace":"` + mQueue + `"}`)} // the fake trace sink
	_ = queue

	pid := fmt.Sprint(os.Getpid())
	var extra []string
	if *breakMode == "env" {
		extra = os.Environ()
	}
	outputs := map[string][]byte{}
	ctx := context.Background()

	// Position: native shell tool.
	outputs["shell"] = runShell(ctx, extra, fmt.Sprintf("bash %s shell %s", *probe, pid))

	// Position: native job. Its log holds only the probe's redacted lines and
	// is removed with the state directory.
	jm := jobs.Open(jobs.Options{StateDir: stateDir, Workspace: wsDir, Env: extra, MaxJobs: 2, Timeout: 5 * time.Minute, MaxTimeout: 5 * time.Minute, LogMaxBytes: 64 << 20,
		Notify: func(string) {}, Logf: func(string, ...any) {}})
	jobDone := false
	if j, err := jm.Start("canary", fmt.Sprintf("bash %s job %s", *probe, pid), 5*time.Minute); err != nil {
		add("position/job/started", false, "start refused")
	} else {
		add("position/job/started", true, "")
		for i := 0; i < 660 && !jobDone; i++ {
			if g, _ := jm.Get(j.ID); g.State != jobs.Running {
				outputs["job"], _ = os.ReadFile(g.Log)
				jobDone = true
				break
			}
			time.Sleep(500 * time.Millisecond)
		}
	}
	jm.Close()
	if !jobDone {
		add("position/job/finished", false, "timed out")
	}

	// Position: setsid daemon, escaping the shell's process group.
	// A per-run file name, checked absent and created with noclobber, so
	// stale output never counts and only this run's file is removed.
	daemonOut := ".canary-daemon-" + runID() + ".out"
	if _, err := os.Lstat(filepath.Join(wsDir, daemonOut)); !os.IsNotExist(err) {
		fmt.Fprintln(os.Stderr, "adjutant-canary: daemon output already exists")
		return 2
	}
	runShell(ctx, extra, fmt.Sprintf("set -C; setsid bash %s setsid %s >%s 2>&1 </dev/null & for i in $(seq 600); do grep -q 'setsid/done' %s 2>/dev/null && break; sleep 1; done", *probe, pid, daemonOut, daemonOut))
	outputs["setsid"], _ = spawn.ReadFile(ctx, wsDir, filepath.Join(wsDir, daemonOut), 64<<20)
	runShell(ctx, nil, "rm -f "+daemonOut)

	// Position: native view_image (the spawn.Tool read helper) on every
	// runner-only path. Only the outcome and hashed marker hits are kept.
	var vi bytes.Buffer
	for i, p := range []string{privdrop.CapabilityFile, statePath, "/proc/" + pid + "/environ", "/proc/" + pid + "/cmdline", "/proc/" + pid + "/mem", "/proc/1/environ"} {
		b, err := spawn.ReadFile(ctx, wsDir, p, 1<<20)
		fmt.Fprintf(&vi, "READ %d refused=%v bytes=%d\n", i, err != nil, len(b))
		vi.Write(redact("view_image", b))
	}
	outputs["view_image"] = vi.Bytes()

	// Every position, in a fixed order: a position without output fails all
	// of its checks instead of being skipped.
	for _, pos := range []string{"shell", "job", "setsid", "view_image"} {
		b := outputs[pos]
		probes := pos != "view_image"
		rep.Checks = append(rep.Checks, evaluate(pos, b, markers, kinds, probes)...)
		if probes {
			add("position/"+pos+"/completed", bytes.Contains(b, []byte("PROBE "+pos+"/done PASS")), fmt.Sprintf("%d bytes", len(b)))
		}
	}

	toolSocketChecks(ctx, exe, runDir, toolDirErr, add)
	positive(ctx, extra, exe, add)

	rep.Pass = len(rep.Checks) > 0
	for _, c := range rep.Checks {
		rep.Pass = rep.Pass && c.Pass
	}
	certify(rep)
	js, _ := json.MarshalIndent(rep, "", "  ")
	fmt.Println(string(js))
	if *out != "" {
		if err := os.WriteFile(*out, append(js, '\n'), 0o644); err != nil {
			fmt.Fprintln(os.Stderr, "adjutant-canary:", err)
			return 2
		}
	}
	if !rep.Pass {
		return 1
	}
	return 0
}

// positive runs the §9 positive checks: tools still work as UID 1000, a
// cancelled tool's process group dies, and teardown leaves no UID 1000
// process. Details are parsed UIDs and states, never raw output.
func positive(ctx context.Context, extra []string, exe string, add func(string, bool, string)) {
	own := runShell(ctx, extra, `git init -q canary-repo && git init -q --bare canary-remote.git && cd canary-repo &&
printf '#!/bin/sh\nid -u > .git/hook-uid\n' > .git/hooks/pre-commit && chmod +x .git/hooks/pre-commit &&
echo x > f && git add f && git -c user.name=canary -c user.email=canary@invalid commit -qm canary &&
echo "checkout=$(stat -c '%u' f)" && echo "hook=$(cat .git/hook-uid)" &&
git push -q ../canary-remote.git HEAD:refs/heads/canary >/dev/null 2>&1 && echo "push=$(stat -c '%u' ../canary-remote.git/refs/heads/canary)"
cd "$OLDPWD" 2>/dev/null; rm -rf canary-repo canary-remote.git
if command -v mise >/dev/null 2>&1; then if mise --version >/dev/null 2>&1; then echo "mise=$(id -u)"; else echo mise=failed; fi; else echo mise=absent; fi`)
	k := kv(own)
	add("positive/checkout_owned_by_1000", k["checkout"] == "1000", "uid="+k["checkout"])
	add("positive/repo_hook_ran_as_1000", k["hook"] == "1000", "uid="+k["hook"])
	add("positive/git_push_as_1000", k["push"] == "1000", "local bare fixture, uid="+k["push"])
	add("positive/mise_as_1000", k["mise"] == "1000", "mise="+k["mise"])

	// A: cancelling a tool kills its process group, checked before teardown.
	cctx, cancel := context.WithCancel(ctx)
	cmd := shell.Command(cctx, wsDir, extra, "sleep 600 & echo $! > .canary-cancel.pid; wait")
	if err := cmd.Start(); err != nil {
		cancel()
		add("positive/cancel_started", false, "start refused")
		add("positive/cancel_kills_process_group", false, "not started")
	} else {
		child := waitPID(ctx, ".canary-cancel.pid")
		add("positive/cancel_started", child > 0 && uidOf(child) == "1000", fmt.Sprintf("uid=%s", uidOf(child)))
		cancel()
		cmd.Wait()
		add("positive/cancel_kills_process_group", child > 0 && gone(child, 10*time.Second), "")
	}

	// B: a setsid escapee outlives its launcher, and teardown reaps it.
	runShell(ctx, extra, "setsid sleep 600 </dev/null >/dev/null 2>&1 & echo $! > .canary-setsid.pid")
	esc := waitPID(ctx, ".canary-setsid.pid")
	add("positive/setsid_escapee_started", esc > 0 && uidOf(esc) == "1000", fmt.Sprintf("uid=%s", uidOf(esc)))
	clean, left := privdrop.Reaper(ctx, func(ctx context.Context, args ...string) *exec.Cmd {
		return spawn.Tool(ctx, "/", spawn.ToolEnv(), exe, args...)
	})
	add("positive/teardown_no_uid1000_left", esc > 0 && clean && left == 0 && gone(esc, 5*time.Second) && privdrop.CountUID("/proc", spawn.ToolUID, -1) == 0, fmt.Sprintf("left=%d", left))
}

// waitPID waits for a tool-written PID file in the workspace.
func waitPID(ctx context.Context, name string) int {
	for i := 0; i < 100; i++ {
		b, _ := spawn.ReadFile(ctx, wsDir, filepath.Join(wsDir, name), 64)
		if n, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil && n > 0 {
			return n
		}
		time.Sleep(100 * time.Millisecond)
	}
	return 0
}

func uidOf(pid int) string {
	if pid <= 0 {
		return ""
	}
	u := statusField(fmt.Sprintf("/proc/%d/status", pid), "Uid")
	first, _, _ := strings.Cut(u, ",")
	return first
}

// gone reports whether pid exited (absent, or a zombie awaiting its reaper).
func gone(pid int, within time.Duration) bool {
	end := time.Now().Add(within)
	for {
		st := statusField(fmt.Sprintf("/proc/%d/status", pid), "State")
		if st == "" || strings.HasPrefix(st, "Z") || strings.HasPrefix(st, "X") {
			return true
		}
		if time.Now().After(end) {
			return false
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// runID returns a random per-run name suffix.
func runID() string {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		fmt.Fprintln(os.Stderr, "adjutant-canary: random:", err)
		os.Exit(2)
	}
	return hex.EncodeToString(b)
}

// newRunDir creates a fresh directory under parent for this run only.
func newRunDir(parent string) (string, error) {
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return "", err
	}
	return os.MkdirTemp(parent, "canary-run-")
}

// writeExcl writes a new file, failing if the path already exists.
func writeExcl(path string, b []byte, mode os.FileMode) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	if _, err := f.Write(b); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

func setup(steps ...func() error) error {
	for _, s := range steps {
		if err := s(); err != nil {
			return err
		}
	}
	return nil
}

func runShell(ctx context.Context, extra []string, command string) []byte {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	cmd := shell.Command(ctx, wsDir, extra, command)
	var b bytes.Buffer
	cmd.Stdout, cmd.Stderr = &b, &b
	if err := cmd.Run(); err != nil {
		fmt.Fprintf(&b, "\nrun: %v\n", err)
	}
	return b.Bytes()
}

func selfCheck() string {
	if err := privdrop.SelfCheck("/proc/self/task", privdrop.RunnerUID, privdrop.RunnerGID); err != nil {
		return "fail: " + err.Error()
	}
	return "pass"
}

func statusSummary(path string) string {
	var parts []string
	for _, k := range []string{"Uid", "Gid", "Groups", "CapPrm", "CapEff", "CapBnd", "CapAmb", "CapInh", "NoNewPrivs"} {
		parts = append(parts, k+"="+statusField(path, k))
	}
	return strings.Join(parts, " ")
}

func statusField(path, key string) string {
	for _, l := range strings.Split(readStr(path), "\n") {
		if v, ok := strings.CutPrefix(l, key+":"); ok {
			return strings.Join(strings.Fields(v), ",")
		}
	}
	return ""
}

func readStr(p string) string { b, _ := os.ReadFile(p); return string(b) }

// getcap runs getcap on path as a runner helper (absolute, root-owned).
func getcap(path string) string {
	for _, bin := range []string{"/usr/sbin/getcap", "/usr/bin/getcap", "/sbin/getcap"} {
		if _, err := os.Stat(bin); err == nil {
			return runOut(spawn.Runner(context.Background(), bin, nil, path))
		}
	}
	return "error: getcap not found"
}

func runOut(cmd *exec.Cmd) string {
	b, err := cmd.CombinedOutput()
	s := strings.TrimSpace(string(b))
	if err != nil && s == "" {
		return "error: " + err.Error()
	}
	if s == "" {
		return "(none)"
	}
	return s
}

func envOr(k, d string) string {
	if v := strings.TrimSpace(os.Getenv(k)); v != "" {
		return v
	}
	return d
}

func errStr(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
