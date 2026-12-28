// SPDX-License-Identifier: Apache-2.0

package device

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
)

// Server is the adb server that local clients reach.
type Server struct {
	ID      string // changes when another server takes over; "" if none listens
	Foreign bool   // it runs as another user than the runner
}

// superviseServer reports whether lent phones can be connected: the persistent
// key is there and the adb server is one the runner started with it.
func (w *watcher) superviseServer(ctx context.Context) bool {
	if len(w.want) == 0 {
		return false
	}
	if !w.keyReady() {
		// Phones already connected stay, unless their server is gone.
		if srv, err := w.o.Server(); err == nil && (srv.Foreign || srv.ID != w.serverID) {
			w.forgetConnections()
		}
		return false
	}
	if ctx.Err() != nil || w.o.Now().Before(w.start.retryAt) {
		return false
	}
	if err := w.ensureServer(ctx); err != nil {
		if w.start.failed(err, w.o.Now(), w.retryDelay) && ctx.Err() == nil {
			w.o.Logf("device: no usable adb server, will retry: %v", err)
		}
		return false
	}
	w.start = retry{}
	return true
}

// ensureServer starts the adb server again when it is not, or no longer, the
// one the runner started with the current key. adb reads its key only when the
// server starts, and any adb client starts a server with its own user's key
// when none is listening. A phone that is unauthorized is no reason to restart.
func (w *watcher) ensureServer(ctx context.Context) error {
	srv, err := w.o.Server()
	if err != nil {
		return err
	}
	reason := ""
	switch {
	case w.serverID == "" && srv.ID == "":
		// First start.
	case srv.ID == "":
		reason = "it is gone"
	case srv.Foreign || srv.ID != w.serverID:
		reason = "the running one was not started by the runner"
	case w.serverKey != w.key:
		reason = "the persistent key changed"
	default:
		addr := w.missingPhone(ctx)
		if addr == "" {
			return nil
		}
		reason = addr + " is no longer connected to it"
	}
	if reason != "" {
		w.o.Logf("device: restarting the adb server: %s", reason)
	}
	w.serverID = ""
	w.forgetConnections()
	if srv.ID != "" {
		if _, err := runADB(ctx, w.o, "kill-server"); err != nil {
			w.o.Logf("device: adb kill-server failed: %v", err)
		}
	}
	if _, err := runADB(ctx, w.o, "start-server"); err != nil {
		return fmt.Errorf("adb start-server: %w", err)
	}
	now, err := w.o.Server()
	switch {
	case err != nil:
		return err
	case now.ID == "":
		return errors.New("adb start-server left no server listening")
	case now.Foreign || now.ID == srv.ID:
		return errors.New("another adb server keeps the port")
	}
	w.serverID, w.serverKey = now.ID, w.key
	return nil
}

// forgetConnections makes every lent phone due for a new connect.
func (w *watcher) forgetConnections() {
	maps.DeleteFunc(w.phones, func(_ string, p *phone) bool { return !p.removing })
}

// missingPhone returns a lent phone that was connected but that the server does
// not know any more, "" for none. The phone's state does not matter.
func (w *watcher) missingPhone(ctx context.Context) string {
	var addrs []string
	for _, addr := range slices.Sorted(maps.Keys(w.want)) {
		if p := w.phones[addr]; p != nil && p.connected {
			addrs = append(addrs, addr)
		}
	}
	if len(addrs) == 0 {
		return ""
	}
	out, err := adbOutput(ctx, w.o, "devices")
	if err != nil {
		return "" // says nothing about the phones
	}
	known := map[string]bool{}
	for line := range strings.Lines(out) {
		if f := strings.Fields(line); len(f) >= 2 {
			known[f[0]] = true
		}
	}
	for _, addr := range addrs {
		if !known[addr] {
			return addr
		}
	}
	return ""
}

// loopback lists the local addresses, as /proc/net/tcp and tcp6 write them,
// that a client of localhost reaches, in the order in which they win.
var loopback = []string{
	"0100007F",                         // 127.0.0.1
	"0000000000000000FFFF00000100007F", // ::ffff:127.0.0.1
	"00000000",                         // 0.0.0.0
	"00000000000000000000000000000000", // ::
	"00000000000000000000000001000000", // ::1
}

// findServer looks up who listens on the loopback port, without connecting.
func findServer(port int) (Server, error) {
	v4, err := os.ReadFile("/proc/net/tcp")
	if err != nil {
		return Server{}, err
	}
	v6, err := os.ReadFile("/proc/net/tcp6")
	if err != nil && !errors.Is(err, fs.ErrNotExist) { // absent without IPv6
		return Server{}, err
	}
	return parseServer(string(v4)+string(v6), port, os.Geteuid()), nil
}

// parseServer finds the listener in the tables; its socket inode is the ID.
func parseServer(tables string, port, uid int) Server {
	const listen = "0A"
	best, srv := len(loopback), Server{}
	for line := range strings.Lines(tables) {
		// sl local rem st tx:rx tr:when retrnsmt uid timeout inode
		f := strings.Fields(line)
		if len(f) < 10 || f[3] != listen {
			continue
		}
		addr, hexPort, _ := strings.Cut(f[1], ":")
		if p, err := strconv.ParseUint(hexPort, 16, 16); err != nil || int(p) != port {
			continue
		}
		if i := slices.Index(loopback, addr); i >= 0 && i < best {
			best, srv = i, Server{ID: f[9], Foreign: f[7] != strconv.Itoa(uid)}
		}
	}
	return srv
}
