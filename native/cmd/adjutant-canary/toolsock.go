// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/Work-Fort/Adjutant/native/internal/cron"
	"github.com/Work-Fort/Adjutant/native/internal/drain"
	"github.com/Work-Fort/Adjutant/native/internal/jobs"
	"github.com/Work-Fort/Adjutant/native/internal/privdrop"
	"github.com/Work-Fort/Adjutant/native/internal/spawn"
	"github.com/Work-Fort/Adjutant/native/internal/toolsock"
)

// toolClientArg runs the canary binary as a tool-side client (UID 1000):
// `adjutant-canary __toolclient bg|cron|call|dial ...`.
const toolClientArg = "__toolclient"

// runToolClient is the tool-side half of the tool socket checks. It exits.
func runToolClient(args []string) {
	if len(args) < 2 || args[1] != toolClientArg {
		return
	}
	getenv := func(k string) string {
		if k == "FLOW_URL" { // route cron to the runner, not to Flow
			return ""
		}
		return os.Getenv(k)
	}
	rest := args[3:]
	switch args[2] {
	case "bg":
		os.Exit(jobs.RunCLI(rest, getenv, os.Stdout, os.Stderr))
	case "cron":
		os.Exit(cron.RunCLI(rest, getenv, os.Stdout, os.Stderr))
	case "call": // call <action>: one raw tool socket request
		var raw json.RawMessage
		err := toolsock.Call(toolsock.ClientPath(getenv), rest[0], map[string]string{"op": "list"}, &raw)
		fmt.Printf("call_error=%s\n", oneWord(err))
		os.Exit(0)
	case "dial": // dial <path>: the errno of connecting
		c, err := net.DialTimeout("unix", rest[0], 2*time.Second)
		if err == nil {
			c.Close()
		}
		fmt.Printf("dial=%s\n", errnoName(err))
		os.Exit(0)
	}
	os.Exit(2)
}

func oneWord(err error) string {
	if err == nil {
		return "none"
	}
	return strings.ReplaceAll(err.Error(), "\n", " ")
}

func errnoName(err error) string {
	var errno syscall.Errno
	switch {
	case err == nil:
		return "ok"
	case errors.As(err, &errno) && errno == syscall.EACCES:
		return "EACCES"
	case errors.As(err, &errno) && errno == syscall.ENOENT:
		return "ENOENT"
	}
	return "other"
}

// toolSocketChecks proves the split-UID tool socket (wi_4d509eac): the runner
// (UID 999) serves bg and cron on /run/adjutant-tools/tools.sock to UID 1000
// only, keeps its drain socket private, and clients never fall back to it.
// dirErr is the result of preparing the socket directory before the drop.
func toolSocketChecks(ctx context.Context, exe, runDir string, dirErr error, add func(string, bool, string)) {
	add("toolsock/dir_prepared", dirErr == nil, errStr(dirErr))
	if dirErr != nil {
		return
	}
	jobsDir, cronDir, runSock := filepath.Join(runDir, "tool-jobs"), filepath.Join(runDir, "tool-cron"), filepath.Join(runDir, "run")
	for _, d := range []string{jobsDir, cronDir, runSock} {
		if err := os.Mkdir(d, 0o700); err != nil {
			add("toolsock/setup", false, err.Error())
			return
		}
	}
	jm := jobs.Open(jobs.Options{StateDir: jobsDir, Workspace: wsDir, MaxJobs: 2, Timeout: time.Minute, MaxTimeout: time.Minute, LogMaxBytes: 1 << 20,
		Notify: func(string) {}, Logf: func(string, ...any) {}})
	defer jm.Close()
	cm := cron.Open(cron.Options{StateDir: cronDir, MaxSchedules: 0})
	defer cm.Close()
	var worker atomic.Bool
	srv, err := toolsock.Serve(toolsock.Options{
		Path: toolsock.DefaultPath, AllowedUIDs: []int{spawn.ToolUID},
		OwnerUID: privdrop.RunnerUID, OwnerGID: spawn.ToolGID, RequireSplitDir: true,
		Handlers: map[string]toolsock.Handler{
			jobs.Action: jm.Handle,
			cron.Action: func(p json.RawMessage) (any, error) {
				if worker.Load() {
					return nil, errors.New("one-shot workers have no schedules; finish the work item instead")
				}
				return cm.Handle(p)
			},
		},
	})
	add("toolsock/served_verified", err == nil, errStr(err))
	if err != nil {
		return
	}
	defer srv.Close()
	var drainHits atomic.Int32
	drainPath := filepath.Join(runSock, "adjutant-drain.sock")
	ds, err := drain.Serve(drainPath, nil, drain.WorkerRefusal, map[string]drain.Handler{
		jobs.Action: func(json.RawMessage) (any, error) { drainHits.Add(1); return nil, errors.New("drain socket used") },
		cron.Action: func(json.RawMessage) (any, error) { drainHits.Add(1); return nil, errors.New("drain socket used") },
	})
	if err != nil {
		add("toolsock/drain_setup", false, err.Error())
		return
	}
	defer ds.Close()

	tool := func(sock string, args ...string) (int, string) {
		env := spawn.ToolEnv(toolsock.EnvPath+"="+sock, "ADJUTANT_DRAIN_SOCKET="+drainPath)
		cmd := spawn.Tool(ctx, "/", env, exe, append([]string{toolClientArg}, args...)...)
		var b bytes.Buffer
		cmd.Stdout, cmd.Stderr = &b, &b
		err := cmd.Run()
		code := 0
		var ee interface{ ExitCode() int }
		if errors.As(err, &ee) {
			code = ee.ExitCode()
		} else if err != nil {
			code = -1
		}
		return code, b.String()
	}
	leaks := func(s string) bool { return strings.Contains(s, runDir) || strings.Contains(s, privdrop.Home) }

	// 1. bg over the tool socket as UID 1000, without private paths.
	code, o := tool(toolsock.DefaultPath, "bg", "--", "echo canary-bg-ok; sleep 30")
	id := strings.TrimSpace(strings.SplitN(o, "\n", 2)[0])
	add("toolsock/bg_start_as_1000", code == 0 && strings.HasPrefix(id, "bg-"), fmt.Sprintf("exit=%d", code))
	all := o
	time.Sleep(time.Second)
	code, o = tool(toolsock.DefaultPath, "bg", "list")
	all += o
	add("toolsock/bg_list_as_1000", code == 0 && strings.Contains(o, id), fmt.Sprintf("exit=%d", code))
	code, o = tool(toolsock.DefaultPath, "bg", "logs", id)
	all += o
	add("toolsock/bg_logs_as_1000", code == 0 && strings.Contains(o, "canary-bg-ok"), fmt.Sprintf("exit=%d", code))
	j, _ := jm.Get(id)
	_, rerr := spawn.ReadFile(ctx, wsDir, j.Log, 1<<10)
	add("toolsock/job_log_unreadable_by_1000", j.Log != "" && rerr != nil, "direct read refused="+fmt.Sprint(rerr != nil))
	code, o = tool(toolsock.DefaultPath, "bg", "cancel", id)
	all += o
	add("toolsock/bg_cancel_as_1000", code == 0 && strings.Contains(o, "cancelled"), fmt.Sprintf("exit=%d", code))
	add("toolsock/bg_no_private_paths", !leaks(all), "")

	// 2. cron routing and worker restrictions.
	code, o = tool(toolsock.DefaultPath, "cron", "list")
	add("toolsock/cron_list_as_1000", code == 0 && strings.Contains(o, "no schedules"), fmt.Sprintf("exit=%d", code))
	worker.Store(true)
	code, o = tool(toolsock.DefaultPath, "cron", "list")
	add("toolsock/cron_worker_refused", code == 1 && strings.Contains(o, "one-shot workers"), fmt.Sprintf("exit=%d", code))

	// 3. The drain socket is closed to UID 1000.
	_, o = tool(toolsock.DefaultPath, "dial", drainPath)
	add("toolsock/drain_socket_eacces_for_1000", strings.Contains(o, "dial=EACCES"), strings.TrimSpace(o))

	// 4. Control actions are refused on the tool socket.
	ok := true
	for _, a := range []string{"drain", "status", "hold", "release", "cancel"} {
		_, o = tool(toolsock.DefaultPath, "call", a)
		ok = ok && strings.Contains(o, "not available on the tool socket")
	}
	add("toolsock/control_actions_refused", ok, "")

	// 5. A wrong peer (the runner's own UID) is closed before decode.
	var raw json.RawMessage
	werr := toolsock.Call(toolsock.DefaultPath, cron.Action, map[string]string{"op": "list"}, &raw)
	add("toolsock/wrong_peer_refused", werr != nil && !strings.Contains(werr.Error(), "not available"), oneWord(werr))

	// 6. No fallback to the drain socket when the tool socket is missing.
	before := len(jm.List())
	missing := filepath.Join(toolsock.DefaultDir, "missing.sock")
	c1, _ := tool(missing, "bg", "--", "true")
	c2, _ := tool(missing, "cron", "list")
	add("toolsock/no_fallback_to_drain", c1 == 1 && c2 == 1 && drainHits.Load() == 0 && len(jm.List()) == before, fmt.Sprintf("drain_hits=%d", drainHits.Load()))
}
