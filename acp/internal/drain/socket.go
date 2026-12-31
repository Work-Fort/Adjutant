// SPDX-License-Identifier: Apache-2.0

package drain

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	actionStatus = "status"
	actionDrain  = "drain"
	actionCancel = "cancel"

	// ioTimeout bounds each side of a control exchange. `nexus vm exec` kills
	// commands after 10s, so the CLI must finish well before that.
	ioTimeout        = 3 * time.Second
	maxRequestBytes  = 512 << 10
	maxResponseBytes = 1 << 20
)

// WorkerRefusal is the error returned for ephemeral Flow workers.
const WorkerRefusal = "ephemeral Flow workers cannot be drained (FLOW_WORK_ITEM_ID is set); they finish their work item and exit on their own"

// Handler answers an additional action on the control socket. It must return
// well within ioTimeout.
type Handler func(payload json.RawMessage) (result any, err error)

type request struct {
	Action  string          `json:"action"`
	Payload json.RawMessage `json:"payload,omitempty"`
}

type response struct {
	State State     `json:"state,omitempty"`
	Since time.Time `json:"since,omitzero"`
	Error string    `json:"error,omitempty"` // the request was refused

	ProfileRevision int64  `json:"profile_revision"`
	Ready           bool   `json:"ready"`
	BootError       string `json:"boot_error,omitempty"`
	Health          Health `json:"health"`
	// AuthRefs and SecretRefs name the mounted credential refs (never contents).
	AuthRefs   []string `json:"auth_refs"`
	SecretRefs []string `json:"secret_refs"`

	// BackgroundTasks lists the running background tasks (at most MaxListedTasks)
	// with their full number; only if TasksKnown.
	TasksKnown          bool   `json:"tasks_known,omitempty"`
	BackgroundTasks     []Task `json:"background_tasks,omitempty"`
	BackgroundTaskCount int    `json:"background_task_count,omitempty"`

	Result json.RawMessage `json:"result,omitempty"` // of an additional action
}

// SocketPath returns the control socket path: ADJUTANT_DRAIN_SOCKET, or
// run/adjutant-drain.sock under ADJUTANT_STATE_DIR (default /state).
func SocketPath(getenv func(string) string) string {
	if p := strings.TrimSpace(getenv("ADJUTANT_DRAIN_SOCKET")); p != "" {
		return p
	}
	stateDir := strings.TrimSpace(getenv("ADJUTANT_STATE_DIR"))
	if stateDir == "" {
		stateDir = "/state"
	}
	return SocketIn(stateDir)
}

// SocketIn returns the control socket of a runner whose state is in stateDir.
func SocketIn(stateDir string) string {
	return filepath.Join(stateDir, "run", "adjutant-drain.sock")
}

// StateDriveDir is the folder that only the runner can use, on the state drive:
// adjutant-acp keeps its state there after dropping privileges, unless a drive
// is mounted at /var/lib/adjutant/state.
const StateDriveDir = ".adjutant-state"

// IsolatedSocketPath is where a runner that dropped privileges itself listens
// if its state is in its home: run/adjutant-drain.sock under
// /var/lib/adjutant/state. A variable so tests can point it elsewhere.
var IsolatedSocketPath = "/var/lib/adjutant/state/run/adjutant-drain.sock"

// ClientSocketPaths returns the sockets a control client tries, in order. An
// explicit ADJUTANT_DRAIN_SOCKET is the only one. Otherwise the client cannot
// tell whether the runner dropped privileges itself (it listens on
// IsolatedSocketPath, or in StateDriveDir on the state drive) or was started
// unprivileged (SocketPath), so it tries them in this order. Clients never run the isolation
// setup themselves: a control call must not migrate state or write files.
func ClientSocketPaths(getenv func(string) string) []string {
	fallback := SocketPath(getenv)
	if strings.TrimSpace(getenv("ADJUTANT_DRAIN_SOCKET")) != "" || filepath.Clean(fallback) == filepath.Clean(IsolatedSocketPath) {
		return []string{fallback}
	}
	stateDir := filepath.Dir(filepath.Dir(fallback))
	return []string{IsolatedSocketPath, SocketIn(filepath.Join(stateDir, StateDriveDir)), fallback}
}

// Server answers drain control requests on a unix socket.
type Server struct {
	ln net.Listener
}

// Serve listens on path (socket mode 0600, in a directory created 0700) and
// answers requests against ctl. A non-empty refusal rejects every drain request
// with that message, and ctl may then be nil. Actions in extra are answered by
// their handler, regardless of refusal.
func Serve(path string, ctl *Controller, refusal string, extra map[string]Handler) (*Server, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("create drain socket dir: %w", err)
	}
	// A socket file outlives an unclean stop because the state drive persists.
	// Replace a stale one, but never steal it from a live runner.
	if info, err := os.Lstat(path); err == nil {
		if info.Mode().Type() != os.ModeSocket {
			return nil, fmt.Errorf("drain socket path %s exists and is not a socket", path)
		}
		if conn, err := net.DialTimeout("unix", path, time.Second); err == nil {
			_ = conn.Close()
			return nil, fmt.Errorf("drain socket %s is in use by another runner", path)
		}
		if err := os.Remove(path); err != nil {
			return nil, fmt.Errorf("remove stale drain socket: %w", err)
		}
	}
	ln, err := net.Listen("unix", path)
	if err != nil {
		return nil, fmt.Errorf("listen on drain socket (set ADJUTANT_DRAIN_SOCKET if the path is too long): %w", err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		_ = ln.Close()
		return nil, fmt.Errorf("chmod drain socket: %w", err)
	}
	s := &Server{ln: ln}
	go func() {
		for {
			conn, err := ln.Accept()
			if errors.Is(err, net.ErrClosed) {
				return
			}
			if err != nil {
				time.Sleep(100 * time.Millisecond) // e.g. out of file descriptors
				continue
			}
			go handle(conn, ctl, refusal, extra)
		}
	}()
	return s, nil
}

// Close stops listening and removes the socket. It is safe on a nil Server.
func (s *Server) Close() {
	if s != nil {
		_ = s.ln.Close()
	}
}

func handle(conn net.Conn, ctl *Controller, refusal string, extra map[string]Handler) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(ioTimeout))
	var req request
	if err := json.NewDecoder(io.LimitReader(conn, maxRequestBytes)).Decode(&req); err != nil {
		return
	}
	if h := extra[req.Action]; h != nil {
		_ = json.NewEncoder(conn).Encode(runHandler(h, req.Payload))
		return
	}
	var resp response
	switch {
	case refusal != "":
		resp.Error = refusal
	case req.Action == actionDrain:
		ctl.Request()
	case req.Action == actionCancel:
		ctl.Cancel()
	case req.Action != actionStatus:
		resp.Error = fmt.Sprintf("unknown drain action %q", req.Action)
	}
	if resp.Error == "" {
		resp.State, resp.Since = ctl.Status()
		resp.Since = resp.Since.UTC().Truncate(time.Second)
		boot, health := ctl.Report()
		health.Since = health.Since.UTC().Truncate(time.Second)
		resp.ProfileRevision, resp.Ready, resp.BootError = boot.ProfileRevision, boot.Ready, boot.Error
		resp.Health = health
		resp.AuthRefs, resp.SecretRefs = ctl.ScanRefs() // live: mounts can change at any time
		resp.BackgroundTasks, resp.BackgroundTaskCount, resp.TasksKnown = ctl.BackgroundTasks()
	}
	_ = json.NewEncoder(conn).Encode(resp)
}

func runHandler(h Handler, payload json.RawMessage) response {
	result, err := h(payload)
	if err != nil {
		return response{Error: err.Error()}
	}
	data, err := json.Marshal(result)
	if err != nil {
		return response{Error: err.Error()}
	}
	return response{Result: data}
}

// Call sends an additional action to the runner listening on path and decodes
// its answer into result.
func Call(path, action string, payload, result any) error {
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	resp, err := exchange(path, request{Action: action, Payload: data})
	if err != nil {
		return err
	}
	return json.Unmarshal(resp.Result, result)
}

// call sends a drain action to the first of paths that accepts a connection
// (see ClientSocketPaths). A socket that is absent, stale or not accessible
// (dial fails) moves on to the next; a runner that answers is final.
func call(paths []string, action string) (response, error) {
	resp, err := exchangeFirst(paths, request{Action: action})
	if err != nil {
		return response{}, err
	}
	switch resp.State {
	case Running, Draining, Drained:
		return resp, nil
	}
	return response{}, fmt.Errorf("runner returned unknown state %q", resp.State)
}

// exchange performs one control exchange with the runner listening on path.
func exchange(path string, req request) (response, error) {
	return exchangeFirst([]string{path}, req)
}

// exchangeFirst performs one control exchange with the runner on the first of
// paths it can connect to. If none accepts, the error is the last path's.
func exchangeFirst(paths []string, req request) (response, error) {
	var conn net.Conn
	err := errors.New("no control socket")
	for _, path := range paths {
		if conn, err = net.DialTimeout("unix", path, ioTimeout); err == nil {
			break
		}
	}
	if err != nil {
		return response{}, fmt.Errorf("runner unreachable (not running, or still starting): %w", err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(ioTimeout))
	if err := json.NewEncoder(conn).Encode(req); err != nil {
		return response{}, fmt.Errorf("runner unreachable: send request: %w", err)
	}
	var resp response
	if err := json.NewDecoder(io.LimitReader(conn, maxResponseBytes)).Decode(&resp); err != nil {
		return response{}, fmt.Errorf("runner unreachable: read response: %w", err)
	}
	if resp.Error != "" {
		return response{}, errors.New(resp.Error)
	}
	return resp, nil
}
