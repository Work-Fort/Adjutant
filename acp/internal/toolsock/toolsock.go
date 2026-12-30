// SPDX-License-Identifier: Apache-2.0

// Package toolsock is the runner's tool-only Unix socket (wi_4d509eac,
// #adjutant#2569). Tools (UID 1000 in split-UID mode) reach `adjutant cron` and
// `adjutant bg` through it; the drain control socket stays private to the
// runner. The server is a minimal allowlist dispatcher: it checks the peer UID
// with SO_PEERCRED before it reads a byte, bounds the request size and the
// exchange time, and answers only the actions it was given. Clients dial only
// the tool socket and never fall back to the drain socket.
package toolsock

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const (
	// EnvPath overrides the socket path, for the runner and its clients alike.
	EnvPath = "ADJUTANT_TOOLS_SOCKET"
	// DefaultDir and DefaultPath are where a split-UID runner listens.
	DefaultDir  = "/run/adjutant-tools"
	DefaultPath = DefaultDir + "/tools.sock"

	// DirMode is the split-UID socket directory mode: setgid, so the socket
	// the runner creates inherits the tool group without CAP_CHOWN.
	DirMode = os.ModeDir | os.ModeSetgid | 0o750
	// SocketMode is the socket's permission bits.
	SocketMode = 0o660

	// MaxRequestBytes bounds one request; IOTimeout bounds each exchange.
	// MaxRequestBytes fits a 64 KiB command, also after JSON escaping.
	MaxRequestBytes  = 512 << 10
	maxResponseBytes = 1 << 20
	IOTimeout        = 5 * time.Second
)

// Handler answers one allowed action. It must return well within IOTimeout.
type Handler func(payload json.RawMessage) (result any, err error)

type request struct {
	Action  string          `json:"action"`
	Payload json.RawMessage `json:"payload,omitempty"`
}

type response struct {
	Error  string          `json:"error,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
}

// ClientPath is the socket a tool-side client dials: EnvPath, or DefaultPath.
// There is no second candidate: a missing or denied socket is an error.
func ClientPath(getenv func(string) string) string {
	if p := strings.TrimSpace(getenv(EnvPath)); p != "" {
		return p
	}
	return DefaultPath
}

// ServerPath is the socket the runner listens on: EnvPath; DefaultPath when the
// runner dropped privileges itself (split UID); otherwise
// run/adjutant-tools.sock next to the drain socket in stateDir (single UID).
func ServerPath(getenv func(string) string, split bool, stateDir string) string {
	if p := strings.TrimSpace(getenv(EnvPath)); p != "" {
		return p
	}
	if split {
		return DefaultPath
	}
	return filepath.Join(stateDir, "run", "adjutant-tools.sock")
}

// PrepareDir creates dir owned uid:gid with DirMode. It runs as root before
// the privilege drop. It refuses a symlink at dir, a parent that is a symlink
// or writable by others without the sticky bit, and an existing dir that is
// not a directory.
func PrepareDir(dir string, uid, gid int) error {
	if !filepath.IsAbs(dir) {
		return fmt.Errorf("tool socket dir %s is not an absolute path", dir)
	}
	dir = filepath.Clean(dir)
	if err := checkAncestors(dir, uid); err != nil {
		return err
	}
	parent := filepath.Dir(dir)
	pi, err := os.Lstat(parent)
	if err != nil {
		return fmt.Errorf("tool socket parent %s: %w", parent, err)
	}
	if err := safeParent(parent, pi); err != nil {
		return err
	}
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return fmt.Errorf("create tool socket dir: %w", err)
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return fmt.Errorf("tool socket dir: %w", err)
	}
	if !info.IsDir() {
		return fmt.Errorf("tool socket dir %s is not a directory (symlinks are refused)", dir)
	}
	if err := os.Lchown(dir, uid, gid); err != nil {
		return fmt.Errorf("chown tool socket dir: %w", err)
	}
	if err := os.Chmod(dir, DirMode); err != nil {
		return fmt.Errorf("chmod tool socket dir: %w", err)
	}
	return checkDir(dir, uid, gid)
}

func safeParent(path string, info os.FileInfo) error {
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("tool socket parent %s is a symlink", path)
	}
	if !info.IsDir() {
		return fmt.Errorf("tool socket parent %s is not a directory", path)
	}
	if info.Mode().Perm()&0o002 != 0 && info.Mode()&os.ModeSticky == 0 {
		return fmt.Errorf("tool socket parent %s is world-writable without the sticky bit", path)
	}
	return nil
}

// checkAncestors walks every ancestor directory of path up to "/" and refuses
// a symlink, a non-directory, an owner other than root or trustedUID, or one
// writable by group or others unless it is a root-owned sticky directory (such
// as /tmp). Anyone who can rename an ancestor could swap the socket directory.
func checkAncestors(path string, trustedUID int) error {
	for dir := filepath.Dir(path); ; dir = filepath.Dir(dir) {
		info, err := os.Lstat(dir)
		if err != nil {
			return fmt.Errorf("tool socket ancestor %s: %w", dir, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("tool socket ancestor %s is a symlink", dir)
		}
		if !info.IsDir() {
			return fmt.Errorf("tool socket ancestor %s is not a directory", dir)
		}
		st, ok := info.Sys().(*syscall.Stat_t)
		if !ok {
			return fmt.Errorf("tool socket ancestor %s: no owner information", dir)
		}
		owner := int(st.Uid)
		if owner != 0 && (trustedUID < 0 || owner != trustedUID) {
			return fmt.Errorf("tool socket ancestor %s is owned by untrusted uid %d", dir, owner)
		}
		if info.Mode().Perm()&0o022 != 0 && (owner != 0 || info.Mode()&os.ModeSticky == 0) {
			return fmt.Errorf("tool socket ancestor %s is writable by group or others (mode %v)", dir, info.Mode())
		}
		if dir == "/" {
			return nil
		}
	}
}

// checkDir verifies dir is a real directory owned uid:gid with DirMode (uid or
// gid < 0 skips that check).
func checkDir(dir string, uid, gid int) error {
	info, err := os.Lstat(dir)
	if err != nil {
		return fmt.Errorf("tool socket dir: %w", err)
	}
	if !info.IsDir() {
		return fmt.Errorf("tool socket dir %s is not a directory", dir)
	}
	if got := info.Mode() & (os.ModePerm | os.ModeSetgid | os.ModeSticky); got != DirMode&^os.ModeDir {
		return fmt.Errorf("tool socket dir %s has mode %v, want %v", dir, info.Mode(), DirMode)
	}
	return checkOwner(dir, info, uid, gid)
}

func checkOwner(path string, info os.FileInfo, uid, gid int) error {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("%s: no owner information", path)
	}
	if (uid >= 0 && int(st.Uid) != uid) || (gid >= 0 && int(st.Gid) != gid) {
		return fmt.Errorf("%s is owned %d:%d, want %d:%d", path, st.Uid, st.Gid, uid, gid)
	}
	return nil
}

// dial probes an existing socket before Serve replaces it (a hook for tests).
var dial = func(path string, timeout time.Duration) (net.Conn, error) {
	return net.DialTimeout("unix", path, timeout)
}

// Options configure Serve.
type Options struct {
	// Path is the socket path. Its directory must exist unless MakeDir is set.
	Path string
	// MakeDir creates a missing directory 0700 (single-UID mode only).
	MakeDir bool
	// AllowedUIDs are the only peer UIDs answered; any other peer is closed
	// before a byte is read. Must not be empty.
	AllowedUIDs []int
	// OwnerUID and OwnerGID are the expected socket owner (-1: not checked).
	OwnerUID, OwnerGID int
	// RequireSplitDir (split-UID mode) requires the socket directory to be a
	// real directory owned OwnerUID:OwnerGID with DirMode (02750), so the
	// socket inherits the tool group, and requires both owner checks.
	RequireSplitDir bool
	// Handlers are the only actions answered.
	Handlers map[string]Handler
	// Logf reports refused peers (optional).
	Logf func(format string, args ...any)
}

// Server is a running tool socket.
type Server struct {
	ln   net.Listener
	path string
}

// Serve listens on opts.Path and answers the allowed actions. It refuses a
// symlink or a non-socket at the path, never steals a live socket, and
// verifies the socket's type, mode and owner before it accepts a connection.
func Serve(opts Options) (*Server, error) {
	if len(opts.AllowedUIDs) == 0 {
		return nil, errors.New("tool socket: no allowed peer UID")
	}
	if opts.RequireSplitDir {
		if !filepath.IsAbs(opts.Path) {
			return nil, fmt.Errorf("tool socket path %s is not absolute", opts.Path)
		}
		opts.Path = filepath.Clean(opts.Path)
	}
	dir := filepath.Dir(opts.Path)
	if opts.MakeDir {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, fmt.Errorf("create tool socket dir: %w", err)
		}
	}
	di, err := os.Lstat(dir)
	if err != nil {
		return nil, fmt.Errorf("tool socket dir: %w", err)
	}
	if !di.IsDir() {
		return nil, fmt.Errorf("tool socket dir %s is not a directory (symlinks are refused)", dir)
	}
	if di.Mode().Perm()&0o002 != 0 && di.Mode()&os.ModeSticky == 0 {
		return nil, fmt.Errorf("tool socket dir %s is world-writable without the sticky bit", dir)
	}
	if opts.RequireSplitDir {
		if opts.OwnerUID < 0 || opts.OwnerGID < 0 {
			return nil, errors.New("tool socket: split-UID mode needs the owner UID and GID checked")
		}
		if err := checkAncestors(dir, opts.OwnerUID); err != nil {
			return nil, err
		}
		if err := checkDir(dir, opts.OwnerUID, opts.OwnerGID); err != nil {
			return nil, err
		}
	}
	if info, err := os.Lstat(opts.Path); err == nil {
		if info.Mode().Type() != os.ModeSocket {
			return nil, fmt.Errorf("tool socket path %s exists and is not a socket", opts.Path)
		}
		// Only a socket this runner could have made is considered at all, and
		// only one that is confirmed dead (ECONNREFUSED) is removed.
		if err := verifySocket(opts.Path, opts.OwnerUID, opts.OwnerGID); err != nil {
			return nil, fmt.Errorf("existing tool socket left untouched: %w", err)
		}
		conn, err := dial(opts.Path, time.Second)
		if err == nil {
			_ = conn.Close()
			return nil, fmt.Errorf("tool socket %s is in use by another runner", opts.Path)
		}
		if !errors.Is(err, syscall.ECONNREFUSED) {
			return nil, fmt.Errorf("tool socket %s exists and is not confirmed stale; left untouched: %w", opts.Path, err)
		}
		if err := os.Remove(opts.Path); err != nil {
			return nil, fmt.Errorf("remove stale tool socket: %w", err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("tool socket path: %w", err)
	}
	ln, err := net.Listen("unix", opts.Path)
	if err != nil {
		return nil, fmt.Errorf("listen on tool socket (set %s if the path is too long): %w", EnvPath, err)
	}
	ln.(*net.UnixListener).SetUnlinkOnClose(true)
	fail := func(err error) (*Server, error) {
		_ = ln.Close()
		return nil, err
	}
	if err := os.Chmod(opts.Path, SocketMode); err != nil {
		return fail(fmt.Errorf("chmod tool socket: %w", err))
	}
	if err := verifySocket(opts.Path, opts.OwnerUID, opts.OwnerGID); err != nil {
		return fail(err)
	}
	s := &Server{ln: ln, path: opts.Path}
	allowed := slices.Clone(opts.AllowedUIDs)
	handlers := make(map[string]Handler, len(opts.Handlers))
	for k, v := range opts.Handlers {
		handlers[k] = v
	}
	go func() {
		for {
			conn, err := ln.Accept()
			if errors.Is(err, net.ErrClosed) {
				return
			}
			if err != nil {
				time.Sleep(100 * time.Millisecond)
				continue
			}
			go serveConn(conn, allowed, handlers, opts.Logf)
		}
	}()
	return s, nil
}

// verifySocket checks that path is a socket with SocketMode owned uid:gid.
func verifySocket(path string, uid, gid int) error {
	info, err := os.Lstat(path)
	if err != nil {
		return fmt.Errorf("tool socket: %w", err)
	}
	if info.Mode().Type() != os.ModeSocket {
		return fmt.Errorf("tool socket %s is not a socket", path)
	}
	if info.Mode().Perm() != SocketMode {
		return fmt.Errorf("tool socket %s has mode %v, want %o", path, info.Mode().Perm(), SocketMode)
	}
	return checkOwner(path, info, uid, gid)
}

// Path is the socket the server listens on.
func (s *Server) Path() string {
	if s == nil {
		return ""
	}
	return s.path
}

// Close stops listening and removes the socket. It is safe on a nil Server.
func (s *Server) Close() {
	if s != nil {
		_ = s.ln.Close()
	}
}

// PeerUID returns the UID of the process on the other end of conn.
func PeerUID(conn net.Conn) (int, error) {
	uc, ok := conn.(*net.UnixConn)
	if !ok {
		return -1, errors.New("not a unix connection")
	}
	raw, err := uc.SyscallConn()
	if err != nil {
		return -1, err
	}
	var cred *unix.Ucred
	var credErr error
	if err := raw.Control(func(fd uintptr) {
		cred, credErr = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
	}); err != nil {
		return -1, err
	}
	if credErr != nil {
		return -1, credErr
	}
	return int(cred.Uid), nil
}

func serveConn(conn net.Conn, allowed []int, handlers map[string]Handler, logf func(string, ...any)) {
	defer conn.Close()
	// The peer is checked before a single request byte is read.
	uid, err := PeerUID(conn)
	if err != nil || !slices.Contains(allowed, uid) {
		if logf != nil {
			logf("tool socket: refused peer uid %d (%v)", uid, err)
		}
		return
	}
	_ = conn.SetDeadline(time.Now().Add(IOTimeout))
	var req request
	if err := json.NewDecoder(io.LimitReader(conn, MaxRequestBytes)).Decode(&req); err != nil {
		_ = json.NewEncoder(conn).Encode(response{Error: "malformed or oversized request"})
		return
	}
	h := handlers[req.Action]
	if h == nil {
		_ = json.NewEncoder(conn).Encode(response{Error: fmt.Sprintf("action %q is not available on the tool socket", req.Action)})
		return
	}
	_ = json.NewEncoder(conn).Encode(run(h, req.Payload))
}

func run(h Handler, payload json.RawMessage) response {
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

// Call sends action to the runner on path (only that path: no fallback, no
// retry) and decodes its answer into result.
func Call(path, action string, payload, result any) error {
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	conn, err := net.DialTimeout("unix", path, IOTimeout)
	if err != nil {
		return fmt.Errorf("runner unreachable on its tool socket (not running, still starting, or access denied): %w", err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(IOTimeout))
	if err := json.NewEncoder(conn).Encode(request{Action: action, Payload: data}); err != nil {
		return fmt.Errorf("runner tool socket: send request: %w", err)
	}
	var resp response
	if err := json.NewDecoder(io.LimitReader(conn, maxResponseBytes)).Decode(&resp); err != nil {
		return fmt.Errorf("runner tool socket: read response (connection refused or closed): %w", err)
	}
	if resp.Error != "" {
		return errors.New(resp.Error)
	}
	return json.Unmarshal(resp.Result, result)
}
