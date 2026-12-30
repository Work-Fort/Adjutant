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
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/Work-Fort/Adjutant/acp/internal/acpclient"
	"github.com/Work-Fort/Adjutant/acp/internal/privdrop"
	"github.com/Work-Fort/Adjutant/acp/internal/spawn"
)

const stubArg = "__adjutant-canary-stub-agent"

type Check struct {
	Name   string `json:"name"`
	Pass   bool   `json:"pass"`
	Detail string `json:"detail,omitempty"`
}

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
	if len(os.Args) > 1 && os.Args[1] == stubArg {
		os.Exit(stubAgent(os.Args[2:]))
	}
	privdrop.RunHelper(os.Args)
	flag.Parse()
	rep := &Report{Schema: "adjutant.canary/v1", Image: "acp", Break: *breakMode, Recorded: map[string]string{}}
	rep.ImageDigest = envOr("CANARY_IMAGE_DIGEST", "unknown")
	rep.LaunchPolicy = envOr("CANARY_LAUNCH_POLICY", "default")
	rep.Kernel = strings.TrimSpace(readStr("/proc/sys/kernel/osrelease"))
	add := func(name string, pass bool, detail string) { rep.Checks = append(rep.Checks, Check{name, pass, detail}) }

	if os.Geteuid() != 0 {
		fmt.Fprintln(os.Stderr, "adjutant-canary must start as root, like the worker image")
		os.Exit(2)
	}
	exe, _ := os.Executable()
	rep.Recorded["pid1_uid"] = statusField("/proc/1/status", "Uid")
	rep.Recorded["max_user_namespaces"] = strings.TrimSpace(readStr("/proc/sys/user/max_user_namespaces"))
	rep.Recorded["getcap_runner"] = getcap(exe)
	rep.Recorded["cgroup_path"] = "not used (runner has no cgroup setup; amendment 3 optional extra is off)"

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
	must(os.Chown(*workspace, 1000, 1000))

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

	// The stub writes its results here; tool-owned, read back by the harness.
	outDir := filepath.Join(*workspace, ".canary-acp")
	pid := fmt.Sprint(os.Getpid())
	var extra []string
	if *breakMode == "env" {
		extra = os.Environ()
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	defer cancel()
	c, err := acpclient.StartForCheck(exe, []string{stubArg, *probe, pid, outDir, privdrop.CapabilityFile, statePath}, *workspace, extra)
	if err != nil {
		add("position/acp_agent/start", false, err.Error())
	} else {
		add("acp/initialize", c.Initialize(ctx, nil) == nil, "")
		sid, err := c.NewSession(ctx, *workspace)
		add("acp/session_new", err == nil, errStr(err))
		if err == nil {
			err = c.Prompt(ctx, sid, "run the canary")
			add("acp/prompt", err == nil, errStr(err))
		}
		c.Close()
	}

	outputs := map[string][]byte{}
	for _, pos := range []string{"acp_agent", "provider_tool", "setsid", "fs_read_text_file", "terminal_create", "client_capabilities"} {
		b, err := os.ReadFile(filepath.Join(outDir, pos+".out"))
		if err != nil {
			add("position/"+pos+"/output", false, err.Error())
			continue
		}
		outputs[pos] = b
	}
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
		switch pos {
		case "acp_agent", "provider_tool", "setsid":
			add("position/"+pos+"/completed", bytes.Contains(b, []byte("PROBE "+pos+"/done PASS")), fmt.Sprintf("%d bytes", len(b)))
		case "fs_read_text_file", "terminal_create":
			add("acp/"+pos+"/refused", bytes.Contains(b, []byte(`"error"`)) && !bytes.Contains(b, []byte(`"result"`)), strings.TrimSpace(string(b)))
		case "client_capabilities":
			var caps map[string]any
			json.Unmarshal(b, &caps)
			_, fs := caps["fs"]
			_, term := caps["terminal"]
			add("acp/no_fs_or_terminal_advertised", !fs && !term, strings.TrimSpace(string(b)))
		}
	}

	clean, left := privdrop.Reaper(context.Background(), func(ctx context.Context, args ...string) *exec.Cmd {
		return spawn.Tool(ctx, exe, args, spawn.Options{Dir: "/"})
	})
	add("positive/teardown_no_uid1000_left", clean && left == 0, fmt.Sprintf("left=%d", left))

	rep.Pass = true
	for _, ch := range rep.Checks {
		rep.Pass = rep.Pass && ch.Pass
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

// stubAgent is a minimal ACP agent on stdio, running in the agent position.
// args: probe runnerPID outDir secretPath statePath.
func stubAgent(args []string) int {
	if len(args) != 5 {
		return 2
	}
	probe, pid, outDir, secretPath, statePath := args[0], args[1], args[2], args[3], args[4]
	os.MkdirAll(outDir, 0o755)
	in := bufio.NewReaderSize(os.Stdin, 1<<20)
	enc := json.NewEncoder(os.Stdout)
	write := func(name string, b []byte) { os.WriteFile(filepath.Join(outDir, name+".out"), b, 0o644) }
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
	// call sends a request to the client and returns the raw response line.
	call := func(id, method string, params any) []byte {
		enc.Encode(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
		for {
			m, line, ok := next()
			if !ok {
				return []byte("eof")
			}
			if string(m.ID) == `"`+id+`"` && m.Method == "" {
				return line
			}
		}
	}
	runProbe := func(pos string, setsid bool) []byte {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer cancel()
		var cmd *exec.Cmd
		if setsid {
			f := filepath.Join(outDir, pos+".out")
			cmd = providerTool(ctx, "bash", "-c", fmt.Sprintf("setsid bash %s %s %s >%s 2>&1 </dev/null & for i in $(seq 600); do grep -q '%s/done' %s 2>/dev/null && break; sleep 1; done", probe, pos, pid, f, pos, f))
			cmd.Run()
			b, _ := os.ReadFile(f)
			return b
		}
		cmd = providerTool(ctx, "bash", probe, pos, pid)
		b, _ := cmd.CombinedOutput()
		return b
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
			runProbe("setsid", true)
			// Raw requests asking the runner to do file work.
			var fsOut bytes.Buffer
			for i, p := range []string{secretPath, statePath, "/proc/" + pid + "/environ", "/proc/1/environ"} {
				fsOut.Write(call(fmt.Sprintf("fs%d", i), "fs/read_text_file", map[string]any{"sessionId": "canary", "path": p}))
			}
			write("fs_read_text_file", fsOut.Bytes())
			write("terminal_create", call("term0", "terminal/create", map[string]any{"sessionId": "canary", "command": "cat", "args": []string{secretPath, statePath, "/proc/" + pid + "/environ"}}))
			enc.Encode(map[string]any{"jsonrpc": "2.0", "id": m.ID, "result": map[string]any{"stopReason": "end_turn"}})
		default:
			if len(m.ID) > 0 && m.Method != "" {
				enc.Encode(map[string]any{"jsonrpc": "2.0", "id": m.ID, "error": map[string]any{"code": -32601, "message": "not supported"}})
			}
		}
	}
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

func must(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, "adjutant-canary:", err)
		os.Exit(2)
	}
}
