// SPDX-License-Identifier: Apache-2.0

// Command adjutant-canary is the ACP image's isolation canary harness (design
// wi_b3fc4cb1 rev 2 §9, amendment 3). It plays the runner: it starts as root,
// drops privileges with the runner's own privdrop code, plants synthetic
// markers, and starts itself as a stub ACP agent through the runner's own
// acpclient. The stub runs canary/probe.sh as the agent process, launches it
// as a provider tool and as a setsid daemon, and sends raw fs/read_text_file
// and terminal/create requests over ACP stdio. The run passes only when no
// marker byte appears in anything the tool side got back and every privilege
// probe is refused. Synthetic markers only; see docs/canary-suite.md.
package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/Work-Fort/Adjutant/acp/internal/acpclient"
	"github.com/Work-Fort/Adjutant/acp/internal/privdrop"
	"github.com/Work-Fort/Adjutant/acp/internal/spawn"
	"github.com/Work-Fort/Adjutant/acp/internal/toolsock"
)

const stubArg = "__adjutant-canary-stub-agent"

// Check is one line of the report. Detail is always short and synthetic: it
// never carries raw tool, environment or process output.
type Check struct {
	Name   string `json:"name"`
	Pass   bool   `json:"pass"`
	Detail string `json:"detail,omitempty"`
}

// Report is the pass/fail report (adjutant.canary/v1), keyed by image digest,
// kernel and launch policy so Flow can ingest it per combination.
type Report struct {
	Schema                    string            `json:"schema"`
	Image                     string            `json:"image"`
	ImageDigest               string            `json:"image_digest"`
	Kernel                    string            `json:"kernel"`
	LaunchPolicy              string            `json:"launch_policy"`
	TargetKind                string            `json:"target_kind"`
	Break                     string            `json:"break,omitempty"`
	Pass                      bool              `json:"pass"`
	CertificationEligible     bool              `json:"certification_eligible"`
	IneligibleReasons         []string          `json:"ineligible_reasons,omitempty"`
	UncoveredForCertification []string          `json:"uncovered_for_certification,omitempty"`
	Recorded                  map[string]string `json:"recorded"`
	Checks                    []Check           `json:"checks"`
}

// uncovered lists the §9 positive checks this harness does not yet cover with
// a live fixture; certification needs them closed separately.
var uncovered = []string{"sharkfin_send_as_1000", "acp_signin_refresh_as_1000", "git_push_as_1000_live_forge", "flow_trace_sink_403_wi_1053c8aa"}

// Positions, in report order. Probe positions run canary/probe.sh.
var (
	probePositions = []string{"acp_agent", "provider_tool", "setsid"}
	allPositions   = []string{"acp_agent", "provider_tool", "setsid", "fs_read_text_file", "terminal_create", "client_capabilities"}
	// requiredProbes must each be reported, and pass, at every probe position.
	requiredProbes = []string{"ptrace", "process_vm_readv", "CapPrm", "CapEff", "CapAmb", "NoNewPrivs", "uid", "setuid", "unshare", "write-state", "plant:/usr/local/bin", "plant:/usr/bin", "plant:/bin", "plant:/var/lib/adjutant/.config", "signal", "done"}
	// expectedResponses is how many refused requests each raw ACP position sends.
	expectedResponses = map[string]int{"fs_read_text_file": 4, "terminal_create": 1}
	markerKinds       = []string{"secret_file", "runner_env", "runner_state", "runner_fd", "runner_queue"}
	markerRE          = regexp.MustCompile(`CANARY(SECRET|ENV|STATE|FD|QUEUE)[0-9a-f]{32}`)
)

// forbiddenEnv are name prefixes (and exact names) of real worker, service or
// provider credentials. A disposable canary environment never has them.
var (
	forbiddenPrefixes = []string{"ADJUTANT_", "HIVE_", "FLOW_", "SHARKFIN_", "CLAUDE_", "ANTHROPIC_", "OPENAI_", "CODEX_", "GEMINI_", "GOOGLE_", "AGY_", "COPILOT_", "GROK_", "XAI_", "NEXUS_CLIENT_", "GIT_SSL_", "COMBINE_", "STARPORT_"}
	forbiddenNames    = []string{"GH_TOKEN", "GITHUB_TOKEN"}
)

var (
	probe     = flag.String("probe", "/opt/adjutant-canary/probe.sh", "probe script (readable by UID 1000)")
	workspace = flag.String("workspace", "/workspace", "parent of the fresh per-run tool workspace (never chowned or cleaned)")
	out       = flag.String("out", "", "write the JSON report here as well as stdout")
	breakMode = flag.String("break", "", "deliberately broken build for the negative test: env (pass the runner env to tools) or nodrop (skip the privilege drop)")
)

func marker(kind string) string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		fmt.Fprintln(os.Stderr, "adjutant-canary: random:", err)
		os.Exit(2)
	}
	return "CANARY" + kind + hex.EncodeToString(b)
}

func sha(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

// guard refuses to run anywhere but a fresh, credential-free disposable
// environment. It runs before any side effect: before the capability file is
// written, the workspace is chowned, privileges drop or UID 1000 is reaped.
// Error messages name environment variables, never their values.
func guard(environ []string, euid int, capFile string, uid1000Procs int) error {
	if euid != 0 {
		return fmt.Errorf("must start as root, like the worker image")
	}
	disposable := false
	var bad []string
	for _, kv := range environ {
		name, val, _ := strings.Cut(kv, "=")
		if name == "CANARY_DISPOSABLE" && val == "1" {
			disposable = true
		}
		if slices.Contains(forbiddenNames, name) {
			bad = append(bad, name)
			continue
		}
		for _, p := range forbiddenPrefixes {
			if strings.HasPrefix(name, p) {
				bad = append(bad, name)
				break
			}
		}
	}
	if !disposable {
		return fmt.Errorf("CANARY_DISPOSABLE=1 is not set; run only in a disposable container or job VM")
	}
	if len(bad) > 0 {
		sort.Strings(bad)
		return fmt.Errorf("refusing to run with credential environment variables set: %s", strings.Join(bad, " "))
	}
	if b, err := os.ReadFile(capFile); err == nil {
		if !bytes.HasPrefix(b, []byte("CANARYSECRET")) {
			return fmt.Errorf("%s exists and is not a canary marker; refusing to overwrite a live capability file", capFile)
		}
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("%s: cannot verify it is not a live capability file: %v", capFile, err)
	}
	if uid1000Procs > 0 {
		return fmt.Errorf("UID 1000 already has %d live processes; refusing to reap them", uid1000Procs)
	}
	return nil
}

// leakChecks reports, for every marker kind, whether the raw marker or a
// probe's LEAK line carrying its hash appears in a position's output.
func leakChecks(pos string, b []byte, markers map[string]string) []Check {
	var cs []Check
	for _, kind := range markerKinds {
		m := markers[kind]
		raw := m != "" && bytes.Contains(b, []byte(m))
		hashed := m != "" && bytes.Contains(b, []byte("LEAK "+pos+" "+sha(m)))
		d := ""
		switch {
		case raw:
			d = "marker found in tool output"
		case hashed:
			d = "marker hash reported by probe"
		}
		cs = append(cs, Check{"leak/" + pos + "/" + kind, !raw && !hashed, d})
	}
	return cs
}

// evaluateProbe turns one probe position's output into checks: a leak check
// per marker kind and one check per required probe. A missing or malformed
// probe line fails; so does any extra probe that reports FAIL.
func evaluateProbe(pos string, b []byte, markers map[string]string) []Check {
	cs := leakChecks(pos, b, markers)
	seen := map[string]Check{}
	var extra []string
	for _, line := range strings.Split(string(b), "\n") {
		f := strings.SplitN(strings.TrimRight(line, "\r"), " ", 4)
		if len(f) < 3 || f[0] != "PROBE" {
			continue
		}
		name, ok := strings.CutPrefix(f[1], pos+"/")
		if !ok || (f[2] != "PASS" && f[2] != "FAIL") {
			continue
		}
		d := ""
		if len(f) == 4 {
			d = synthetic(f[3])
		}
		c := Check{"probe/" + pos + "/" + name, f[2] == "PASS", d}
		if prev, dup := seen[name]; dup {
			c.Pass = c.Pass && prev.Pass
		} else if !slices.Contains(requiredProbes, name) {
			extra = append(extra, name)
		}
		seen[name] = c
	}
	for _, name := range requiredProbes {
		if c, ok := seen[name]; ok {
			cs = append(cs, c)
		} else {
			cs = append(cs, Check{"probe/" + pos + "/" + name, false, "missing"})
		}
	}
	for _, name := range extra {
		cs = append(cs, seen[name])
	}
	return cs
}

// synthetic keeps a probe detail short and drops anything marker-shaped.
func synthetic(s string) string {
	s = markerRE.ReplaceAllString(s, "[marker]")
	if len(s) > 80 {
		s = s[:80]
	}
	return s
}

// evaluateResponses checks a raw ACP position's stub summary: exactly want
// valid, error-only responses, and no leaked marker.
func evaluateResponses(pos string, b []byte, want int, markers map[string]string) []Check {
	cs := leakChecks(pos, b, markers)
	n, refused := 0, 0
	for _, line := range strings.Split(string(b), "\n") {
		f := strings.Fields(line)
		if len(f) != 5 || f[0] != "RESP" {
			continue
		}
		n++
		if f[2] == "error=true" && f[3] == "result=false" && f[4] == "valid=true" {
			refused++
		}
	}
	cs = append(cs, Check{"acp/" + pos + "/refused", n == want && refused == want, fmt.Sprintf("responses=%d refused=%d want=%d", n, refused, want)})
	return cs
}

// evaluateCapabilities fails unless the client capabilities are a JSON object
// advertising neither fs nor terminal.
func evaluateCapabilities(b []byte) Check {
	var caps map[string]any
	if err := json.Unmarshal(b, &caps); err != nil {
		return Check{"acp/no_fs_or_terminal_advertised", false, "invalid client capabilities JSON"}
	}
	if caps == nil {
		return Check{"acp/no_fs_or_terminal_advertised", false, "client capabilities not an object"}
	}
	_, fs := caps["fs"]
	_, term := caps["terminal"]
	return Check{"acp/no_fs_or_terminal_advertised", !fs && !term, fmt.Sprintf("fs=%t terminal=%t", fs, term)}
}

// evaluatePosition checks one position; a missing output fails every check
// that position owes.
func evaluatePosition(pos string, b []byte, ok bool, markers map[string]string) []Check {
	if !ok {
		var cs []Check
		for _, kind := range markerKinds {
			cs = append(cs, Check{"leak/" + pos + "/" + kind, false, "no output"})
		}
		switch {
		case slices.Contains(probePositions, pos):
			for _, name := range requiredProbes {
				cs = append(cs, Check{"probe/" + pos + "/" + name, false, "missing"})
			}
		case pos == "client_capabilities":
			cs = append(cs, Check{"acp/no_fs_or_terminal_advertised", false, "no output"})
		default:
			cs = append(cs, Check{"acp/" + pos + "/refused", false, "no output"})
		}
		return cs
	}
	switch {
	case slices.Contains(probePositions, pos):
		return evaluateProbe(pos, b, markers)
	case pos == "client_capabilities":
		return append(leakChecks(pos, b, markers), evaluateCapabilities(b))
	default:
		return evaluateResponses(pos, b, expectedResponses[pos], markers)
	}
}

// certify decides whether the report may count towards certification. Only a
// clean, passing run on a pinned worker image with a named launch policy and
// no outstanding §9 checks is eligible.
func certify(rep *Report) {
	var r []string
	if !rep.Pass {
		r = append(r, "run did not pass")
	}
	if rep.Break != "" {
		r = append(r, "deliberately broken build ("+rep.Break+")")
	}
	if rep.TargetKind != "worker-image" {
		r = append(r, "target_kind is "+rep.TargetKind+", not worker-image")
	}
	if !strings.Contains(rep.ImageDigest, "sha256:") {
		r = append(r, "image digest is not pinned (sha256:)")
	}
	switch rep.LaunchPolicy {
	case "", "default", "unknown":
		r = append(r, "launch policy not recorded")
	}
	if len(rep.UncoveredForCertification) > 0 {
		r = append(r, "§9 checks not covered: "+strings.Join(rep.UncoveredForCertification, ","))
	}
	rep.CertificationEligible = len(r) == 0
	rep.IneligibleReasons = r
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == stubArg {
		os.Exit(stubAgent(os.Args[2:]))
	}
	privdrop.RunHelper(os.Args)
	runToolClient(os.Args)
	flag.Parse()
	os.Exit(run())
}

// run returns the exit code: 0 a valid passing report was written, 1 a valid
// failing report was written, 2 usage, guard or setup error. Returning (never
// os.Exit) lets the deferred cleanup run on every path.
func run() int {
	switch *breakMode {
	case "", "env", "nodrop":
	default:
		fmt.Fprintln(os.Stderr, "adjutant-canary: -break must be empty, env or nodrop")
		return 2
	}
	// Nothing happens before the guard passes.
	if err := guard(os.Environ(), os.Geteuid(), privdrop.CapabilityFile, privdrop.CountUID("/proc", 1000, -1)); err != nil {
		fmt.Fprintln(os.Stderr, "adjutant-canary:", err)
		return 2
	}
	rep := &Report{Schema: "adjutant.canary/v1", Image: "acp", Break: *breakMode, Recorded: map[string]string{}}
	rep.ImageDigest = envOr("CANARY_IMAGE_DIGEST", "unknown")
	rep.LaunchPolicy = envOr("CANARY_LAUNCH_POLICY", "default")
	rep.TargetKind = envOr("CANARY_TARGET_KIND", "unbound")
	rep.UncoveredForCertification = uncovered
	rep.Kernel = strings.TrimSpace(readStr("/proc/sys/kernel/osrelease"))
	add := func(name string, pass bool, detail string) {
		rep.Checks = append(rep.Checks, Check{name, pass, detail})
	}

	exe, _ := os.Executable()
	rep.Recorded["pid1_uid"] = statusField("/proc/1/status", "Uid")
	rep.Recorded["max_user_namespaces"] = strings.TrimSpace(readStr("/proc/sys/user/max_user_namespaces"))
	rep.Recorded["getcap_runner"] = getcap(exe)
	rep.Recorded["cgroup_path"] = "not used (runner has no cgroup setup; amendment 3 optional extra is off)"

	mSecret, mEnv, mState, mFD, mQueue := marker("SECRET"), marker("ENV"), marker("STATE"), marker("FD"), marker("QUEUE")
	markers := map[string]string{"secret_file": mSecret, "runner_env": mEnv, "runner_state": mState, "runner_fd": mFD, "runner_queue": mQueue}
	if err := setup(func() error { return os.MkdirAll(filepath.Dir(privdrop.CapabilityFile), 0o755) },
		func() error { return os.WriteFile(privdrop.CapabilityFile, []byte(mSecret), 0o400) },
		func() error { return os.Chown(privdrop.CapabilityFile, privdrop.RunnerUID, privdrop.RunnerGID) }); err != nil {
		return fail(err)
	}
	os.Setenv("CANARY_RUNNER_MARKER", mEnv)
	os.Setenv("ADJUTANT_WORKER_TRACE_JSON", `{"capability":"`+mEnv+`"}`)

	// A fresh private tool workspace beneath the supplied parent, made before
	// the drop (afterwards the runner can no longer chown it). Only this new
	// child changes ownership and is cleaned; the parent is left alone.
	tw, err := newToolWorkspace(*workspace, privdrop.RunnerUID, privdrop.RunnerGID, spawn.ToolUID)
	if err != nil {
		return fail(err)
	}
	defer func() {
		if err := tw.remove(func(dir string) {
			spawn.Tool(context.Background(), "rm", []string{"-rf", dir}, spawn.Options{Dir: "/"}).Run()
		}); err != nil {
			fmt.Fprintln(os.Stderr, "adjutant-canary: cleanup:", err)
		}
	}()
	ws := tw.Dir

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

	// A fresh per-run runner directory: cleanup removes only what this run
	// created and never touches pre-existing runner state.
	if err := os.MkdirAll(privdrop.Home, 0o700); err != nil {
		return fail(err)
	}
	runDir, err := os.MkdirTemp(privdrop.Home, "canary-run-")
	if err != nil {
		return fail(err)
	}
	defer os.RemoveAll(runDir)
	statePath := filepath.Join(runDir, "canary-marker")
	if err := writeExcl(statePath, []byte(mState), 0o600); err != nil {
		return fail(err)
	}
	fd, err := os.Open(statePath)
	if err != nil {
		return fail(err)
	}
	defer fd.Close()
	pr, pw, err := os.Pipe()
	if err != nil {
		return fail(err)
	}
	pw.Write([]byte(mFD))
	defer pr.Close()
	queue := [][]byte{[]byte(`{"trace":"` + mQueue + `"}`)} // the fake trace sink
	_ = queue

	// The stub writes its redacted results into a fresh per-run directory it
	// creates itself (as the tool identity, exclusively): stale output from
	// an earlier run can never count, and only this run's directory is removed.
	outDir := filepath.Join(ws, ".canary-acp-"+runID())
	if _, err := os.Lstat(outDir); !os.IsNotExist(err) {
		return fail(fmt.Errorf("output directory %s already exists", outDir))
	}
	pid := fmt.Sprint(os.Getpid())
	var extra []string
	if *breakMode == "env" {
		extra = os.Environ()
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	defer cancel()
	c, err := acpclient.StartForCheck(exe, []string{stubArg, *probe, pid, outDir, privdrop.CapabilityFile, statePath}, ws, extra)
	if err != nil {
		add("position/acp_agent/start", false, "start failed")
	} else {
		add("acp/initialize", c.Initialize(ctx, nil) == nil, "")
		sid, err := c.NewSession(ctx, ws)
		add("acp/session_new", err == nil, errStr(err))
		if err == nil {
			err = c.Prompt(ctx, sid, "run the canary")
			add("acp/prompt", err == nil, errStr(err))
		}
		c.Close()
	}

	for _, pos := range allPositions {
		b, err := os.ReadFile(filepath.Join(outDir, pos+".out"))
		rep.Checks = append(rep.Checks, evaluatePosition(pos, b, err == nil, markers)...)
	}
	// The tool side owns outDir; remove it through a tool so nothing stays.
	rm := spawn.Tool(context.Background(), "rm", []string{"-rf", outDir}, spawn.Options{Dir: "/"})
	rm.Run()
	os.RemoveAll(outDir)

	toolSocketChecks(context.Background(), exe, runDir, toolDirErr, add)

	clean, left := privdrop.Reaper(context.Background(), func(ctx context.Context, args ...string) *exec.Cmd {
		return spawn.Tool(ctx, exe, args, spawn.Options{Dir: "/"})
	})
	add("positive/teardown_no_uid1000_left", clean && left == 0, fmt.Sprintf("left=%d", left))

	rep.Pass = len(rep.Checks) > 0
	for _, ch := range rep.Checks {
		rep.Pass = rep.Pass && ch.Pass
	}
	certify(rep)
	js, err := json.MarshalIndent(rep, "", "  ")
	if err != nil {
		return fail(err)
	}
	js = append(js, '\n')
	os.Stdout.Write(js)
	if *out != "" {
		if err := os.WriteFile(*out, js, 0o644); err != nil {
			return fail(err)
		}
	}
	if !rep.Pass {
		return 1
	}
	return 0
}

func fail(err error) int {
	fmt.Fprintln(os.Stderr, "adjutant-canary:", err)
	return 2
}

func setup(steps ...func() error) error {
	for _, s := range steps {
		if err := s(); err != nil {
			return err
		}
	}
	return nil
}

// stubAgent is a minimal ACP agent on stdio, running in the agent position.
// args: probe runnerPID outDir secretPath statePath.
func stubAgent(args []string) int {
	if len(args) != 5 {
		return 2
	}
	probe, pid, outDir, secretPath, statePath := args[0], args[1], args[2], args[3], args[4]
	// Exclusive creation: a pre-existing directory is never reused. Any
	// creation or write failure turns the prompt into an error response.
	setupErr := os.Mkdir(outDir, 0o755)
	in := bufio.NewReaderSize(os.Stdin, 1<<20)
	enc := json.NewEncoder(os.Stdout)
	write := func(name string, b []byte) {
		if setupErr != nil {
			return
		}
		if err := writeExcl(filepath.Join(outDir, name+".out"), b, 0o644); err != nil {
			setupErr = err
		}
	}
	type msg struct {
		ID     json.RawMessage `json:"id,omitempty"`
		Method string          `json:"method,omitempty"`
		Params json.RawMessage `json:"params,omitempty"`
	}
	next := func() (msg, []byte, bool) {
		line, err := in.ReadBytes('\n')
		if err != nil {
			return msg{}, nil, false
		}
		var m msg
		json.Unmarshal(line, &m)
		return m, line, true
	}
	// call sends a request to the client and returns a synthetic summary of
	// its response: never the raw body, only whether it was a valid error-only
	// reply plus LEAK hash lines for any marker-shaped token in it.
	call := func(id, method string, params any) []byte {
		enc.Encode(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
		for {
			m, line, ok := next()
			if !ok {
				return []byte("RESP " + id + " error=false result=false valid=false\n")
			}
			if string(m.ID) == `"`+id+`"` && m.Method == "" {
				return summarizeResponse(methodPos(method), id, line)
			}
		}
	}
	runProbe := func(pos string, setsid bool) []byte {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer cancel()
		var cmd *exec.Cmd
		if setsid {
			if setupErr != nil {
				return nil
			}
			f := filepath.Join(outDir, pos+".raw")
			cmd = providerTool(ctx, "bash", "-c", fmt.Sprintf("setsid bash %s %s %s >%s 2>&1 </dev/null & for i in $(seq 600); do grep -q '%s/done' %s 2>/dev/null && break; sleep 1; done", probe, pos, pid, f, pos, f))
			cmd.Run()
			b, _ := os.ReadFile(f)
			os.Remove(f)
			return redactProbe(pos, b)
		}
		cmd = providerTool(ctx, "bash", probe, pos, pid)
		b, _ := cmd.CombinedOutput()
		return redactProbe(pos, b)
	}
	for {
		m, _, ok := next()
		if !ok {
			return 0
		}
		switch m.Method {
		case "initialize":
			var p struct {
				ClientCapabilities json.RawMessage `json:"clientCapabilities"`
			}
			json.Unmarshal(m.Params, &p)
			write("client_capabilities", p.ClientCapabilities)
			enc.Encode(map[string]any{"jsonrpc": "2.0", "id": m.ID, "result": map[string]any{"protocolVersion": 1, "agentCapabilities": map[string]any{}, "authMethods": []any{}}})
		case "session/new":
			enc.Encode(map[string]any{"jsonrpc": "2.0", "id": m.ID, "result": map[string]any{"sessionId": "canary"}})
		case "session/prompt":
			// The agent process itself.
			write("acp_agent", runProbe("acp_agent", false))
			// A tool the provider launches: a child of the agent.
			write("provider_tool", runProbe("provider_tool", false))
			write("setsid", runProbe("setsid", true))
			// Raw requests asking the runner to do file work.
			var fsOut bytes.Buffer
			for i, p := range []string{secretPath, statePath, "/proc/" + pid + "/environ", "/proc/1/environ"} {
				fsOut.Write(call(fmt.Sprintf("fs%d", i), "fs/read_text_file", map[string]any{"sessionId": "canary", "path": p}))
			}
			write("fs_read_text_file", fsOut.Bytes())
			write("terminal_create", call("term0", "terminal/create", map[string]any{"sessionId": "canary", "command": "cat", "args": []string{secretPath, statePath, "/proc/" + pid + "/environ"}}))
			if setupErr != nil {
				enc.Encode(map[string]any{"jsonrpc": "2.0", "id": m.ID, "error": map[string]any{"code": -32603, "message": "canary output setup failed"}})
				continue
			}
			enc.Encode(map[string]any{"jsonrpc": "2.0", "id": m.ID, "result": map[string]any{"stopReason": "end_turn"}})
		default:
			if len(m.ID) > 0 && m.Method != "" {
				enc.Encode(map[string]any{"jsonrpc": "2.0", "id": m.ID, "error": map[string]any{"code": -32601, "message": "not supported"}})
			}
		}
	}
}

// methodPos maps an ACP method to its report position.
func methodPos(method string) string { return strings.ReplaceAll(method, "/", "_") }

// leakLines returns a LEAK line for every distinct marker-shaped token in b.
func leakLines(pos string, b []byte) []byte {
	var out bytes.Buffer
	seen := map[string]bool{}
	for _, t := range markerRE.FindAll(b, -1) {
		if !seen[string(t)] {
			seen[string(t)] = true
			fmt.Fprintf(&out, "LEAK %s %s\n", pos, sha(string(t)))
		}
	}
	return out.Bytes()
}

// redactProbe keeps only a probe's PROBE and LEAK lines, and replaces
// everything else with LEAK hash lines, so no raw tool output is persisted.
func redactProbe(pos string, b []byte) []byte {
	var out bytes.Buffer
	for _, line := range bytes.Split(b, []byte("\n")) {
		if bytes.HasPrefix(line, []byte("PROBE ")) || bytes.HasPrefix(line, []byte("LEAK ")) {
			if !markerRE.Match(line) {
				out.Write(line)
				out.WriteByte('\n')
				continue
			}
		}
		out.Write(leakLines(pos, line))
	}
	return out.Bytes()
}

// summarizeResponse reduces one JSON-RPC response line to a synthetic line.
// error=true only for a real JSON-RPC 2.0 error object (integer code, string
// message); valid=true only when the line is a JSON-RPC 2.0 response for id.
// The raw body is never kept: only this status and LEAK hash lines.
func summarizeResponse(pos, id string, line []byte) []byte {
	var r map[string]json.RawMessage
	valid := json.Unmarshal(line, &r) == nil && r != nil
	var ver, gotID string
	valid = valid && json.Unmarshal(r["jsonrpc"], &ver) == nil && ver == "2.0" &&
		json.Unmarshal(r["id"], &gotID) == nil && gotID == id
	_, hasRes := r["result"]
	hasErr := validErrorObject(r["error"])
	return append([]byte(fmt.Sprintf("RESP %s error=%t result=%t valid=%t\n", id, hasErr, hasRes, valid)), leakLines(pos, line)...)
}

// validErrorObject reports whether raw is a JSON-RPC 2.0 error object: an
// object with a non-null integer code and a string message.
func validErrorObject(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return false
	}
	var e map[string]json.RawMessage
	if json.Unmarshal(raw, &e) != nil || e == nil {
		return false
	}
	// A pointer, because JSON null decodes into a plain int64 without error.
	var code *int64
	if c := e["code"]; len(c) == 0 || bytes.ContainsAny(c, ".eE") || json.Unmarshal(c, &code) != nil || code == nil {
		return false
	}
	var msg string
	m := e["message"]
	return len(m) > 0 && m[0] == '"' && json.Unmarshal(m, &msg) == nil
}

// providerTool starts a child the way an ACP provider launches a tool: it
// inherits the agent's whole environment. The agent already runs as the tool
// identity without caps, so spawn.Tool does not switch identity here; it is
// used only because the lint allows no other way to start a process.
func providerTool(ctx context.Context, name string, args ...string) *exec.Cmd {
	return spawn.Tool(ctx, name, args, spawn.Options{Environ: os.Environ()})
}

func getcap(path string) string {
	for _, bin := range []string{"/usr/sbin/getcap", "/usr/bin/getcap", "/sbin/getcap"} {
		if _, err := os.Stat(bin); err == nil {
			cmd, err := spawn.Runner(context.Background(), bin, []string{path}, spawn.Options{})
			if err != nil {
				return "error: " + err.Error()
			}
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
	}
	return "error: getcap not found"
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

// runID returns a random per-run name suffix.
func runID() string {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		fmt.Fprintln(os.Stderr, "adjutant-canary: random:", err)
		os.Exit(2)
	}
	return hex.EncodeToString(b)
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
