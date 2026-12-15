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
	ioTimeout       = 3 * time.Second
	maxMessageBytes = 16 << 10
)

// WorkerRefusal is the error returned for ephemeral Flow workers.
const WorkerRefusal = "ephemeral Flow workers cannot be drained (FLOW_WORK_ITEM_ID is set); they finish their work item and exit on their own"

type request struct {
	Action string `json:"action"`
}

type response struct {
	State State     `json:"state,omitempty"`
	Since time.Time `json:"since,omitzero"`
	Error string    `json:"error,omitempty"` // the request was refused

	ProfileRevision int64  `json:"profile_revision"`
	Ready           bool   `json:"ready"`
	BootError       string `json:"boot_error,omitempty"`
	Health          Health `json:"health"`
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
	return filepath.Join(stateDir, "run", "adjutant-drain.sock")
}

// Server answers drain control requests on a unix socket.
type Server struct {
	ln net.Listener
}

// Serve listens on path (socket mode 0600, in a directory created 0700) and
// answers requests against ctl. A non-empty refusal rejects every request with
// that message, and ctl may then be nil.
func Serve(path string, ctl *Controller, refusal string) (*Server, error) {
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
			go handle(conn, ctl, refusal)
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

func handle(conn net.Conn, ctl *Controller, refusal string) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(ioTimeout))
	var req request
	if err := json.NewDecoder(io.LimitReader(conn, maxMessageBytes)).Decode(&req); err != nil {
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
	}
	_ = json.NewEncoder(conn).Encode(resp)
}

// call performs one control exchange with the runner listening on path.
func call(path, action string) (response, error) {
	conn, err := net.DialTimeout("unix", path, ioTimeout)
	if err != nil {
		return response{}, fmt.Errorf("runner unreachable (not running, or still starting): %w", err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(ioTimeout))
	if err := json.NewEncoder(conn).Encode(request{Action: action}); err != nil {
		return response{}, fmt.Errorf("runner unreachable: send request: %w", err)
	}
	var resp response
	if err := json.NewDecoder(io.LimitReader(conn, maxMessageBytes)).Decode(&resp); err != nil {
		return response{}, fmt.Errorf("runner unreachable: read response: %w", err)
	}
	if resp.Error != "" {
		return response{}, errors.New(resp.Error)
	}
	switch resp.State {
	case Running, Draining, Drained:
		return resp, nil
	}
	return response{}, fmt.Errorf("runner returned unknown state %q", resp.State)
}
