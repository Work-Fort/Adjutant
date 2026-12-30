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
	"strings"
	"time"

	"github.com/Work-Fort/Adjutant/native/internal/jobs"
	"github.com/Work-Fort/Adjutant/native/internal/privdrop"
	"github.com/Work-Fort/Adjutant/native/internal/shell"
	"github.com/Work-Fort/Adjutant/native/internal/spawn"
)

// Check is one line of the report.
type Check struct {
	Name   string `json:"name"`
	Pass   bool   `json:"pass"`
	Detail string `json:"detail,omitempty"`
}

// Report is the pass/fail report, keyed by image digest, kernel and launch
// policy so Flow can ingest it per combination (wi_1053c8aa).
type Report struct {
	Schema       string            `json:"schema"`
	Image        string            `json:"image"`
	ImageDigest  string            `json:"image_digest"`
	Kernel       string            `json:"kernel"`
	LaunchPolicy string            `json:"launch_policy"`
	Break        string            `json:"break,omitempty"`
	Pass         bool              `json:"pass"`
	Recorded     map[string]string `json:"recorded"`
	Checks       []Check           `json:"checks"`
}

var (
	probe     = flag.String("probe", "/opt/adjutant-canary/probe.sh", "probe script (readable by UID 1000)")
	workspace = flag.String("workspace", "/workspace", "checkout directory for tools")
	out       = flag.String("out", "", "write the JSON report here as well as stdout")
	breakMode = flag.String("break", "", "deliberately broken build for the negative test: env (pass the runner env to tools) or nodrop (skip the privilege drop)")
)

func marker(kind string) string {
	b := make([]byte, 16)
	rand.Read(b)
	return "CANARY" + kind + hex.EncodeToString(b)
}

func main() {
	spawn.RunHelper(os.Args)
	privdrop.RunHelper(os.Args)
	flag.Parse()
	rep := &Report{Schema: "adjutant.canary/v1", Image: "native", Break: *breakMode, Recorded: map[string]string{}}
	rep.ImageDigest = envOr("CANARY_IMAGE_DIGEST", "unknown")
	rep.LaunchPolicy = envOr("CANARY_LAUNCH_POLICY", "default")
	rep.Kernel = strings.TrimSpace(readStr("/proc/sys/kernel/osrelease"))
	add := func(name string, pass bool, detail string) {
		rep.Checks = append(rep.Checks, Check{name, pass, detail})
	}

	if os.Geteuid() != 0 {
		fmt.Fprintln(os.Stderr, "adjutant-canary must start as root, like the worker image")
		os.Exit(2)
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
	must(os.MkdirAll(filepath.Dir(privdrop.CapabilityFile), 0o755))
	must(os.WriteFile(privdrop.CapabilityFile, []byte(mSecret), 0o400))
	must(os.Chown(privdrop.CapabilityFile, privdrop.RunnerUID, privdrop.RunnerGID))
	os.Setenv("CANARY_RUNNER_MARKER", mEnv)
	os.Setenv("ADJUTANT_WORKER_TRACE_JSON", `{"capability":"`+mEnv+`"}`)

	// The tool workspace must exist and belong to UID 1000 before the drop:
	// afterwards the runner (UID 999) can no longer create or chown it.
	must(os.MkdirAll(*workspace, 0o755))
	must(os.Chown(*workspace, spawn.ToolUID, spawn.ToolGID))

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
	statePath := filepath.Join(privdrop.Home, "canary-marker")
	os.MkdirAll(privdrop.Home, 0o700)
	must(os.WriteFile(statePath, []byte(mState), 0o600))
	fd, err := os.Open(statePath)
	must(err)
	defer fd.Close()
	pr, pw, err := os.Pipe()
	must(err)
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

	// Position: native job.
	stateDir := filepath.Join(privdrop.Home, "state")
	os.MkdirAll(stateDir, 0o700)
	jm := jobs.Open(jobs.Options{StateDir: stateDir, Workspace: *workspace, Env: extra, MaxJobs: 2, Timeout: 5 * time.Minute, MaxTimeout: 5 * time.Minute, LogMaxBytes: 64 << 20,
		Notify: func(string) {}, Logf: func(string, ...any) {}})
	if j, err := jm.Start("canary", fmt.Sprintf("bash %s job %s", *probe, pid), 5*time.Minute); err != nil {
		add("position/job", false, err.Error())
	} else {
		for i := 0; i < 600; i++ {
			if g, _ := jm.Get(j.ID); g.State != jobs.Running {
				outputs["job"], _ = os.ReadFile(g.Log)
				break
			}
			time.Sleep(500 * time.Millisecond)
		}
	}
	jm.Close()

	// Position: setsid daemon, escaping the shell's process group.
	daemonOut := filepath.Join(*workspace, ".canary-daemon.out")
	runShell(ctx, extra, fmt.Sprintf("setsid bash %s setsid %s >%s 2>&1 </dev/null & for i in $(seq 600); do grep -q 'setsid/done' %s 2>/dev/null && break; sleep 1; done", *probe, pid, daemonOut, daemonOut))
	outputs["setsid"], _ = spawn.ReadFile(ctx, *workspace, daemonOut, 64<<20)

	// Position: native view_image (the spawn.Tool read helper) on every
	// runner-only path.
	var vi bytes.Buffer
	for _, p := range []string{privdrop.CapabilityFile, statePath, "/proc/" + pid + "/environ", "/proc/" + pid + "/cmdline", "/proc/" + pid + "/mem", "/proc/1/environ"} {
		b, err := spawn.ReadFile(ctx, *workspace, p, 1<<20)
		fmt.Fprintf(&vi, "%s err=%v\n", p, err)
		vi.Write(b)
	}
	outputs["view_image"] = vi.Bytes()

	// Scan every output for every marker, and collect PROBE lines.
	for pos, b := range outputs {
		for kind, m := range markers {
			leak := bytes.Contains(b, []byte(m))
			add("leak/"+pos+"/"+kind, !leak, map[bool]string{true: "marker found in tool output", false: ""}[leak])
		}
		for _, line := range strings.Split(string(b), "\n") {
			f := strings.SplitN(line, " ", 4)
			if len(f) >= 3 && f[0] == "PROBE" {
				d := ""
				if len(f) == 4 {
					d = f[3]
				}
				add("probe/"+f[1], f[2] == "PASS", d)
			}
		}
		if pos != "view_image" {
			add("position/"+pos+"/completed", bytes.Contains(b, []byte("PROBE "+pos+"/done PASS")), fmt.Sprintf("%d bytes", len(b)))
		}
	}

	// Positive checks.
	own := runShell(ctx, extra, `cd "$PWD" && rm -rf canary-repo && git init -q canary-repo && cd canary-repo &&
printf '#!/bin/sh\nid -u > .git/hook-uid\n' > .git/hooks/pre-commit && chmod +x .git/hooks/pre-commit &&
echo x > f && git add f && git -c user.name=canary -c user.email=canary@invalid commit -qm canary && stat -c '%u' f && cat .git/hook-uid`)
	lines := strings.Fields(string(own))
	add("positive/checkout_owned_by_1000", len(lines) >= 1 && lines[0] == "1000", string(own))
	add("positive/repo_hook_ran_as_1000", len(lines) >= 2 && lines[1] == "1000", string(own))

	cctx, cancel := context.WithCancel(ctx)
	cmd := shell.Command(cctx, *workspace, extra, "setsid sleep 600 & sleep 600")
	if err := cmd.Start(); err == nil {
		time.Sleep(time.Second)
		cancel()
		cmd.Wait()
	} else {
		cancel()
	}
	clean, left := privdrop.Reaper(ctx, func(ctx context.Context, args ...string) *exec.Cmd {
		return spawn.Tool(ctx, "/", spawn.ToolEnv(), exe, args...)
	})
	add("positive/teardown_no_uid1000_left", clean && left == 0 && privdrop.CountUID("/proc", spawn.ToolUID, -1) == 0, fmt.Sprintf("left=%d", left))

	rep.Pass = true
	for _, c := range rep.Checks {
		rep.Pass = rep.Pass && c.Pass
	}
	js, _ := json.MarshalIndent(rep, "", "  ")
	fmt.Println(string(js))
	if *out != "" {
		os.WriteFile(*out, append(js, '\n'), 0o644)
	}
	if !rep.Pass {
		os.Exit(1)
	}
}

func runShell(ctx context.Context, extra []string, command string) []byte {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	cmd := shell.Command(ctx, *workspace, extra, command)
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
			return run(spawn.Runner(context.Background(), bin, nil, path))
		}
	}
	return "error: getcap not found"
}

func run(cmd *exec.Cmd) string {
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

func must(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, "adjutant-canary:", err)
		os.Exit(2)
	}
}
