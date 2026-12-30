// SPDX-License-Identifier: Apache-2.0

package device

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	// adbVersion is the version of the adb protocol between client and server;
	// it has been 41 since 2018. A client that gets another one tries to
	// replace the server.
	adbVersion = "0029"

	requestTimeout = 30 * time.Second // for a client to send its request
	replyTimeout   = 10 * time.Second // for a client to take a short reply
	queryTimeout   = 2 * time.Second  // for the internal server's device list
	lingerTimeout  = time.Second      // for a client to hang up after the end
)

// front is the adb server that tools see with Options.OnDemand. It lists the
// lent phones from the snapshot, and connects one only when a request needs it.
// Nexus lends a phone to several VMs but lets one at a time connect, so an idle
// VM must not hold a connection.
//
// The runner's real adb server, with the persistent key, listens on another
// loopback port. Requests go there after the phone is connected.
//
// Locks are taken in the order endpoint.op, srvMu, mu.
type front struct {
	ctx context.Context
	o   Options

	srvMu      sync.Mutex
	adb        *watcher // supervises the internal server; it has no phones itself
	pickPort   bool     // the port of the internal server is ours to choose
	removeHome bool     // the internal server has a temporary home

	mu       sync.Mutex
	closed   bool
	ln       net.Listener
	bind     retry
	port     int // of the internal server, 0 until it runs
	phones   map[string]*endpoint
	changing chan struct{} // closed at the next change of the device list
	wg       sync.WaitGroup
}

// endpoint is a phone that is or was lent. The fields are guarded by front.mu.
type endpoint struct {
	op   sync.Mutex // held while adb connects or disconnects the phone
	addr string

	lease         string
	lent          bool
	ctx           context.Context // ends the streams of the current lease
	cut           context.CancelFunc
	attached      bool // the internal server has, or may have, a connection
	stale         bool // that connection must go, whoever uses the phone
	releaseOnIdle bool // disconnect when the last stream closes
	streams       int  // active streams, and requests that wait for the phone
	fails         retry
}

// due reports whether adb must disconnect the phone now.
func (e *endpoint) due() bool {
	return e.attached && (e.stale || !e.lent || (e.releaseOnIdle && e.streams == 0))
}

func newFront(ctx context.Context, o Options) *front {
	inner := o
	inner.ServerPort = 0
	f := &front{
		ctx:        ctx,
		pickPort:   o.Server == nil,
		removeHome: o.ADBHome == "" && !split(),
		adb:        newWatcher(inner),
		phones:     map[string]*endpoint{},
		changing:   make(chan struct{}),
	}
	o.defaults()
	f.o = o
	return f
}

// --- the listener ---

func (f *front) addr() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.ln == nil {
		return ""
	}
	return f.ln.Addr().String()
}

// listen opens the proxy's port unless it is open. The watcher calls it in each
// step, so a port that is taken is tried again.
func (f *front) listen() {
	if f.addr() != "" || f.ctx.Err() != nil || f.o.Now().Before(f.bind.retryAt) {
		return
	}
	port := max(f.o.ServerPort, 0) // negative: any free port
	address := fmt.Sprintf("127.0.0.1:%d", port)
	ln, err := net.Listen("tcp4", address)
	if errors.Is(err, syscall.EADDRINUSE) {
		// A tool may have started an adb server before the runner.
		f.o.Logf("device: port %d is taken; stopping the adb server there", port)
		if _, err := runADB(f.ctx, f.o, "kill-server"); err != nil {
			f.o.Logf("device: adb kill-server failed: %v", err)
		}
		for range 10 {
			if ln, err = net.Listen("tcp4", address); err == nil || !sleep(f.ctx, rereadDelay) {
				break
			}
		}
	}
	if err != nil {
		if f.bind.failed(err, f.o.Now(), f.adb.retryDelay) {
			f.o.Logf("device: the adb proxy cannot listen, will retry: %v", err)
		}
		return
	}
	f.mu.Lock()
	f.ln = ln
	f.mu.Unlock()
	f.o.Logf("device: the adb proxy listens on %s", ln.Addr())
	f.spawn(func() { f.accept(ln) })
}

func (f *front) accept(ln net.Listener) {
	for {
		c, err := ln.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) || !sleep(f.ctx, rereadDelay) {
				return
			}
			continue
		}
		if !f.spawn(func() { f.handle(c.(*net.TCPConn)) }) {
			c.Close()
		}
	}
}

// spawn runs fn in a goroutine that close waits for, unless close has begun.
func (f *front) spawn(fn func()) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return false
	}
	f.wg.Go(fn)
	return true
}

// close ends every stream, disconnects every phone and stops the internal
// server. f.ctx has ended.
func (f *front) close() {
	f.mu.Lock()
	f.closed = true
	if f.ln != nil {
		f.ln.Close()
	}
	f.mu.Unlock()
	f.wg.Wait()

	f.mu.Lock()
	phones := slices.Collect(maps.Values(f.phones))
	f.mu.Unlock()
	for _, e := range phones {
		e.op.Lock()
		f.mu.Lock()
		attached := e.attached
		f.mu.Unlock()
		if attached {
			if err := f.detach(e); err != nil {
				f.o.Logf("device: adb disconnect %s failed: %v", e.addr, err)
			}
		}
		e.op.Unlock()
	}

	f.srvMu.Lock()
	defer f.srvMu.Unlock()
	if f.adb.serverID != "" {
		if srv, err := f.adb.o.Server(); err == nil && srv.ID == f.adb.serverID {
			if _, err := runADB(context.WithoutCancel(f.ctx), f.adb.o, "kill-server"); err != nil {
				f.o.Logf("device: adb kill-server failed: %v", err)
			}
		}
	}
	if f.removeHome && f.adb.o.ADBHome != "" {
		_ = os.RemoveAll(f.adb.o.ADBHome)
	}
}

// --- the phones ---

// offer makes the lent phones (endpoint to lease ID) the ones that tools can
// use. The streams of a phone that is no longer lent end at once.
func (f *front) offer(want map[string]string) {
	f.mu.Lock()
	changed := false
	for addr, e := range f.phones {
		lease, lent := want[addr]
		if lent && e.lent && e.lease == "" {
			e.lease = lease // offered from NEXUS_DEVICE_ADB before the snapshot
		}
		if !e.lent || (lent && e.lease == lease) {
			continue
		}
		e.cut()
		e.lent, e.stale, e.releaseOnIdle = false, e.attached, false
		changed = true
		f.o.Logf("device: %s is no longer lent (lease %s)", addr, e.lease)
		if !e.attached && e.streams == 0 {
			delete(f.phones, addr)
		}
	}
	for addr, lease := range want {
		e := f.phones[addr]
		if e == nil {
			e = &endpoint{addr: addr}
			f.phones[addr] = e
		}
		if !e.lent {
			e.lent, e.lease = true, lease
			e.ctx, e.cut = context.WithCancel(f.ctx)
			changed = true
		}
	}
	var due []*endpoint
	for _, e := range f.phones {
		if changed && e.due() {
			due = append(due, e)
		}
	}
	if changed {
		f.notify()
	}
	f.mu.Unlock()
	for _, e := range due {
		f.spawn(func() { f.settle(e) })
	}
}

// notify wakes everyone who waits for changes. f.mu is held.
func (f *front) notify() {
	close(f.changing)
	f.changing = make(chan struct{})
}

func (f *front) changes() <-chan struct{} {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.changing
}

func (f *front) releaseIdle() {
	f.mu.Lock()
	var due []*endpoint
	for _, e := range f.phones {
		if e.attached || e.streams > 0 {
			e.releaseOnIdle = true
		}
		if e.due() {
			due = append(due, e)
		}
	}
	f.mu.Unlock()
	var wg sync.WaitGroup
	for _, e := range due {
		wg.Go(func() { f.tryRelease(e) })
	}
	wg.Wait()
}

// tryRelease disconnects the phone if that is due, and leaves later tries to
// the background.
func (f *front) tryRelease(e *endpoint) {
	if delay, again := f.releaseOnce(e); again {
		f.spawn(func() {
			if sleep(f.ctx, delay) {
				f.settle(e)
			}
		})
	}
}

// settle tries until the phone does not need to be disconnected any more.
func (f *front) settle(e *endpoint) {
	for {
		delay, again := f.releaseOnce(e)
		if !again || !sleep(f.ctx, delay) {
			return
		}
	}
}

func (f *front) releaseOnce(e *endpoint) (delay time.Duration, again bool) {
	e.op.Lock()
	defer e.op.Unlock()
	f.mu.Lock()
	due := e.due()
	f.mu.Unlock()
	var err error
	if due {
		err = f.detach(e)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if err != nil {
		now := f.o.Now()
		if e.fails.failed(err, now, f.adb.retryDelay) {
			f.o.Logf("device: adb disconnect %s failed, will retry: %v", e.addr, err)
		}
		return e.fails.retryAt.Sub(now), true
	}
	if !e.lent && !e.attached && e.streams == 0 && f.phones[e.addr] == e {
		delete(f.phones, e.addr)
	}
	return 0, false
}

// detach makes adb disconnect the phone. e.op is held.
func (f *front) detach(e *endpoint) error {
	if f.serverRuns() { // else the connection ended with the server
		out, err := runADB(context.WithoutCancel(f.ctx), f.adbOptions(), "disconnect", e.addr)
		if err != nil && !strings.Contains(out, "no such device") && !errors.Is(err, exec.ErrNotFound) {
			return err
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	e.attached, e.stale, e.releaseOnIdle, e.fails = false, false, false, retry{}
	f.notify()
	f.o.Logf("device: adb disconnected from %s", e.addr)
	return nil
}

// hold is the use of a phone by one request.
type hold struct {
	ctx     context.Context // ends when the phone is revoked
	release func()
}

// claim connects adb to the lent phone unless it is connected, and keeps it so
// until the hold is released.
func (f *front) claim(addr string) (*hold, error) {
	f.mu.Lock()
	e := f.phones[addr]
	if e == nil || !e.lent {
		f.mu.Unlock()
		return nil, notFound(addr)
	}
	e.streams++
	h := &hold{ctx: e.ctx, release: sync.OnceFunc(func() { f.unhold(e) })}
	f.mu.Unlock()
	if err := f.attach(h.ctx, e); err != nil {
		h.release()
		return nil, err
	}
	return h, nil
}

func (f *front) unhold(e *endpoint) {
	f.mu.Lock()
	e.streams--
	if e.streams == 0 && !e.attached {
		e.releaseOnIdle = false
	}
	check := e.due() || !e.lent
	f.mu.Unlock()
	if check {
		f.tryRelease(e)
	}
}

func (f *front) attach(lease context.Context, e *endpoint) error {
	e.op.Lock()
	defer e.op.Unlock()
	if lease.Err() != nil {
		return notFound(e.addr)
	}
	state := func() (attached, stale bool) {
		f.mu.Lock()
		defer f.mu.Unlock()
		return e.attached, e.stale
	}
	if attached, stale := state(); attached && !stale && f.serverRuns() {
		// adb drops a phone that it cannot reach for a while.
		if _, known := f.live(false)[e.addr]; known {
			return nil
		}
	}
	if err := f.ensureServer(); err != nil {
		return err
	}
	if attached, stale := state(); attached && stale {
		if err := f.detach(e); err != nil {
			return fmt.Errorf("cannot end the old connection to %s: %w", e.addr, err)
		}
	}
	f.mu.Lock()
	e.attached = true // from now on adb may have a connection
	f.mu.Unlock()
	out, err := connectOnce(f.ctx, f.adbOptions(), e.addr)
	if err != nil && strings.Contains(strings.ToLower(out), "failed to authenticate") {
		// Connected, but the user has not approved the key on the phone yet.
		// adb's own answer to the request says so.
		err = nil
	}
	if err != nil {
		f.o.Logf("device: adb connect %s failed: %v", e.addr, err)
		f.mu.Lock()
		e.stale = true
		f.mu.Unlock()
		// After a timeout adb may still have the phone, and block others. If
		// this fails too, releasing the hold tries again.
		_ = f.detach(e)
		return fmt.Errorf("cannot connect to %s: %w", e.addr, err)
	}
	f.o.Logf("device: adb connected to %s: %s", e.addr, out)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.notify()
	if e.stale = lease.Err() != nil; e.stale {
		return notFound(e.addr)
	}
	return nil
}

// drop ends the streams and the connection of a lent phone, for "adb
// disconnect". The phone stays lent. It reports whether adb was connected.
func (f *front) drop(addr string) (bool, error) {
	f.mu.Lock()
	e := f.phones[addr]
	if e == nil || !e.lent || !e.attached {
		f.mu.Unlock()
		return false, nil
	}
	e.cut()
	e.ctx, e.cut = context.WithCancel(f.ctx)
	e.stale = true
	f.mu.Unlock()
	if _, again := f.releaseOnce(e); again {
		f.spawn(func() { f.settle(e) })
		return true, fmt.Errorf("adb could not disconnect %s yet", addr)
	}
	return true, nil
}

// --- the internal server ---

func (f *front) adbOptions() Options {
	f.srvMu.Lock()
	defer f.srvMu.Unlock()
	return f.adb.o
}

// serverRuns reports whether the server that the runner started still runs.
func (f *front) serverRuns() bool {
	f.srvMu.Lock()
	defer f.srvMu.Unlock()
	srv, err := f.adb.o.Server()
	return err == nil && srv.ID != "" && !srv.Foreign && srv.ID == f.adb.serverID
}

// ensureServer starts the internal server with the persistent key when it does
// not run. It connects no phone.
func (f *front) ensureServer() error {
	f.srvMu.Lock()
	defer f.srvMu.Unlock()
	if err := f.ctx.Err(); err != nil {
		return err
	}
	if !f.adb.keyReady() {
		return errors.New("the persistent ADB key is not available")
	}
	if f.pickPort && f.adb.serverID == "" {
		port, err := freePort()
		if err != nil {
			return err
		}
		f.adb.o.ServerPort = port
		f.adb.o.Server = func() (Server, error) { return findServer(port) }
	}
	before := f.adb.serverID
	// A start that is cut short could leave a server that nobody stops.
	err := f.adb.ensureServer(context.WithoutCancel(f.ctx))
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.adb.serverID != before {
		for _, e := range f.phones { // the connections ended with the old server
			e.attached, e.stale = false, false
		}
		f.port = 0
		if err == nil {
			f.port = f.adb.o.ServerPort
		}
		f.notify()
	}
	if err != nil {
		f.o.Logf("device: no usable adb server: %v", err)
		return fmt.Errorf("no usable adb server: %w", err)
	}
	return nil
}

func freePort() (int, error) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port, nil
}

// serverPort is the port of the internal server, 0 if none was started.
func (f *front) serverPort() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.port
}

func (f *front) dial() (*net.TCPConn, error) {
	d := net.Dialer{Timeout: queryTimeout}
	c, err := d.DialContext(f.ctx, "tcp4", fmt.Sprintf("127.0.0.1:%d", f.serverPort()))
	if err != nil {
		return nil, err
	}
	return c.(*net.TCPConn), nil
}

// query sends the internal server a request with a short answer.
func (f *front) query(request string) (string, error) {
	c, err := f.dial()
	if err != nil {
		return "", err
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(queryTimeout))
	if _, err := io.WriteString(c, frame(request)); err != nil {
		return "", err
	}
	status := make([]byte, 4)
	if _, err := io.ReadFull(c, status); err != nil {
		return "", err
	}
	text, err := readFrame(c)
	if err == nil && string(status) != "OKAY" {
		err = errors.New(text)
	}
	return text, err
}

// live returns the internal server's lines of "adb devices", by serial.
func (f *front) live(long bool) map[string]string {
	if f.serverPort() == 0 {
		return nil
	}
	request := "host:devices"
	if long {
		request += "-l"
	}
	text, err := f.query(request)
	if err != nil {
		return nil
	}
	lines := map[string]string{}
	for line := range strings.Lines(text) {
		if fields := strings.Fields(line); len(fields) >= 2 {
			lines[fields[0]] = line
		}
	}
	return lines
}

// list is what "adb devices" shows: the lent phones, connected or not, and
// what a tool itself connected.
func (f *front) list(long bool) string {
	live := f.live(long)
	f.mu.Lock()
	defer f.mu.Unlock()
	for addr, e := range f.phones {
		if _, known := live[addr]; known && e.lent && e.attached && !e.stale {
			continue
		}
		delete(live, addr)
		if !e.lent {
			continue
		}
		if live == nil {
			live = map[string]string{}
		}
		if long {
			live[addr] = fmt.Sprintf("%-22s device\n", addr)
		} else {
			live[addr] = addr + "\tdevice\n"
		}
	}
	var b strings.Builder
	for _, serial := range slices.Sorted(maps.Keys(live)) {
		b.WriteString(live[serial])
	}
	return b.String()
}

// --- the protocol ---

// frame is a string in the adb host protocol: four hex digits of length first.
func frame(s string) string {
	s = s[:min(len(s), 0xffff)]
	return fmt.Sprintf("%04x%s", len(s), s)
}

func readFrame(r io.Reader) (string, error) {
	head := make([]byte, 4)
	if _, err := io.ReadFull(r, head); err != nil {
		return "", err
	}
	n, err := strconv.ParseUint(string(head), 16, 16)
	if err != nil {
		return "", fmt.Errorf("bad length %q", head)
	}
	data := make([]byte, n)
	_, err = io.ReadFull(r, data)
	return string(data), err
}

func notFound(serial string) error { return fmt.Errorf("device '%s' not found", serial) }

var (
	errNoDevice = errors.New("no devices/emulators found")
	errSeveral  = errors.New("more than one device/emulator")
)

// client is one connection of a tool; it carries one request.
type client struct {
	*net.TCPConn
	r *bufio.Reader
}

func (c *client) reply(s string) {
	_ = c.SetWriteDeadline(time.Now().Add(replyTimeout))
	_, _ = io.WriteString(c.TCPConn, s)
}

func (c *client) okay(text string) { c.reply("OKAY" + frame(text)) }
func (c *client) fail(err error)   { c.reply("FAIL" + frame(oneLine(err.Error()))) }

func (f *front) handle(conn *net.TCPConn) {
	defer conn.Close()
	defer context.AfterFunc(f.ctx, func() { conn.Close() })()
	c := &client{conn, bufio.NewReader(conn)}
	_ = conn.SetReadDeadline(time.Now().Add(requestTimeout))
	request, err := readFrame(c.r)
	if err != nil {
		return
	}
	_ = conn.SetReadDeadline(time.Time{})

	switch request {
	case "host:version":
		c.okay(adbVersion)
	case "host:kill":
		c.fail(errors.New("this adb server belongs to the runner and cannot be stopped"))
	case "host:devices":
		c.okay(f.list(false))
	case "host:devices-l":
		c.okay(f.list(true))
	case "host:track-devices":
		f.track(c, false)
	case "host:track-devices-l":
		f.track(c, true)
	case "host:host-features":
		f.hostFeatures(c)
	default:
		if strings.HasPrefix(request, "host:track-devices") { // as protobuf
			c.fail(errors.New("this format of track-devices is not supported"))
		} else if addr, ok := strings.CutPrefix(request, "host:connect:"); ok && f.isLent(addr) {
			f.connect(c, addr)
		} else if addr, ok := strings.CutPrefix(request, "host:disconnect:"); ok {
			f.disconnect(c, request, addr)
		} else {
			f.use(c, request)
		}
	}
}

// track sends the device list now and after each change until the client hangs
// up. A phone's own state (such as unauthorized) is polled.
func (f *front) track(c *client, long bool) {
	gone := make(chan struct{})
	go func() {
		defer close(gone)
		_, _ = io.Copy(io.Discard, c.r)
	}()
	defer func() {
		c.Close()
		<-gone
	}()
	c.reply("OKAY")
	last, first := "", true
	for {
		changed := f.changes()
		if list := f.list(long); first || list != last {
			c.reply(frame(list))
			last, first = list, false
		}
		poll := time.NewTimer(f.o.Poll)
		select {
		case <-changed:
		case <-poll.C:
		case <-gone:
		case <-f.ctx.Done():
		}
		poll.Stop()
		select {
		case <-gone:
			return
		case <-f.ctx.Done():
			return
		default:
		}
	}
}

// hostFeatures answers with the internal server's features, without the one
// that makes clients ask for a track-devices format that the proxy lacks.
func (f *front) hostFeatures(c *client) {
	err := f.ensureServer()
	if err != nil {
		c.fail(err)
		return
	}
	text, err := f.query("host:host-features")
	if err != nil {
		c.fail(err)
		return
	}
	features := slices.DeleteFunc(strings.Split(text, ","), func(s string) bool { return s == "devicetracker_proto_format" })
	c.okay(strings.Join(features, ","))
}

// connect is "adb connect" for a lent phone. As in adb, a failure is an answer.
func (f *front) connect(c *client, addr string) {
	h, err := f.claim(addr)
	if err != nil {
		c.okay(fmt.Sprintf("failed to connect to '%s': %s", addr, oneLine(err.Error())))
		return
	}
	defer h.release()
	c.okay("connected to " + addr)
}

// disconnect is "adb disconnect", for one address or, if empty, for all.
func (f *front) disconnect(c *client, request, addr string) {
	addrs := []string{addr}
	if addr == "" {
		addrs = f.lent()
	}
	dropped := false
	for _, a := range addrs {
		ok, err := f.drop(a)
		if err != nil {
			c.fail(err)
			return
		}
		dropped = dropped || ok
	}
	switch {
	case addr != "" && dropped:
		c.okay("disconnected " + addr)
	case addr != "" && (f.isLent(addr) || f.serverPort() == 0):
		c.fail(fmt.Errorf("no such device '%s'", addr))
	case f.serverPort() == 0:
		c.okay("disconnected everything")
	default: // what a tool itself connected
		f.forwardAny(c, request)
	}
}

func (f *front) lent() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for addr, e := range f.phones {
		if e.lent {
			out = append(out, addr)
		}
	}
	slices.Sort(out)
	return out
}

func (f *front) isLent(addr string) bool { return slices.Contains(f.lent(), addr) }

// use handles every request that may need a phone.
func (f *front) use(c *client, request string) {
	addr, pinned, err := f.route(request)
	if waits(request) && (addr != "" || f.unlentOnly() == 0) {
		f.wait(c, request)
		return
	}
	switch {
	case err != nil:
		c.fail(err)
	case addr == "":
		f.forwardAny(c, request)
	default:
		h, err := f.claim(addr)
		if err != nil {
			c.fail(err)
			return
		}
		defer h.release()
		f.forward(c, pinned, h)
	}
}

// waits reports whether the request is "adb wait-for-...", which must not fail
// because no phone is there yet.
func waits(request string) bool {
	_, state, ok := strings.Cut(request, ":wait-for-")
	return ok && !strings.HasSuffix(state, "-disconnect")
}

// unlentOnly counts the devices that only the internal server knows.
func (f *front) unlentOnly() int {
	live := f.live(false)
	for _, addr := range f.lent() {
		delete(live, addr)
	}
	return len(live)
}

// wait waits until the phone is lent and connects, and forwards the request.
func (f *front) wait(c *client, request string) {
	gone := make(chan struct{})
	go func() {
		defer close(gone)
		_, _ = c.r.Peek(1) // returns when the client hangs up
	}()
	var h *hold
	var pinned string
	for h == nil {
		changed := f.changes()
		var addr string
		var err error
		if addr, pinned, err = f.route(request); errors.Is(err, errSeveral) {
			c.fail(err)
			break
		} else if err == nil && addr != "" {
			if h, err = f.claim(addr); err == nil {
				break
			}
			changed = nil // the failure itself is a change; wait for the timer
		}
		retry := time.NewTimer(max(f.o.Poll, f.adb.retryDelay))
		select {
		case <-changed:
		case <-retry.C:
		case <-gone:
		case <-f.ctx.Done():
		}
		retry.Stop()
		select {
		case <-gone:
			return
		case <-f.ctx.Done():
			c.Close()
			<-gone
			return
		default:
		}
	}
	_ = c.SetReadDeadline(time.Now()) // ends Peek without losing data
	<-gone
	_ = c.SetReadDeadline(time.Time{})
	if h != nil {
		defer h.release()
		f.forward(c, pinned, h)
	}
}

// route finds the lent phone that a request is for. A request that leaves the
// choice to the server ("any", "local", "usb") comes back with the serial in
// it: a phone lent over TCP is never "usb" for the internal server, and another
// phone may be connected there. An empty address means that the request is for
// no lent phone.
func (f *front) route(request string) (addr, pinned string, err error) {
	bySerial := func(serial string) (string, string, error) {
		if f.isLent(serial) {
			return serial, request, nil
		}
		if f.serverPort() == 0 {
			return "", "", notFound(serial)
		}
		return "", request, nil
	}
	byID := func(id string) (string, string, error) {
		for serial, line := range f.live(true) {
			if slices.Contains(strings.Fields(line), "transport_id:"+id) && f.isLent(serial) {
				return serial, request, nil
			}
		}
		if f.serverPort() == 0 {
			return "", "", fmt.Errorf("no device with transport id '%s'", id)
		}
		return "", request, nil
	}
	only := func(prefix, suffix string) (string, string, error) {
		addr, err := f.only()
		if err != nil || addr == "" {
			return "", request, err
		}
		return addr, prefix + addr + suffix, nil
	}

	if rest, ok := strings.CutPrefix(request, "host-serial:"); ok {
		for _, addr := range f.lent() {
			if strings.HasPrefix(rest, addr+":") {
				return addr, request, nil
			}
		}
		serial := rest
		if i := strings.LastIndex(rest, ":"); i >= 0 {
			serial = rest[:i]
		}
		return bySerial(serial)
	}
	if rest, ok := strings.CutPrefix(request, "host-transport-id:"); ok {
		id, _, _ := strings.Cut(rest, ":")
		return byID(id)
	}
	for _, prefix := range []string{"host-usb:", "host-local:"} {
		if command, ok := strings.CutPrefix(request, prefix); ok {
			return only("host-serial:", ":"+anyKind(command))
		}
	}
	command, ok := strings.CutPrefix(request, "host:")
	if !ok {
		return "", "", errors.New("unknown host service")
	}
	switch command {
	case "transport-any", "transport-local", "transport-usb":
		return only("host:transport:", "")
	case "tport:any", "tport:local", "tport:usb":
		return only("host:tport:serial:", "")
	}
	for _, prefix := range []string{"transport:", "tport:serial:"} {
		if serial, ok := strings.CutPrefix(command, prefix); ok {
			return bySerial(serial)
		}
	}
	for _, prefix := range []string{"transport-id:", "tport:id:"} {
		if id, ok := strings.CutPrefix(command, prefix); ok {
			return byID(id)
		}
	}
	for _, c := range deviceCommands {
		if command == c || (strings.HasSuffix(c, ":") || strings.HasSuffix(c, "-")) && strings.HasPrefix(command, c) {
			return only("host-serial:", ":"+anyKind(command))
		}
	}
	return "", request, nil // such as host:list-forward or host:mdns:check
}

// deviceCommands are the "host:" requests that adb runs for the only device;
// those that end in ":" or "-" have arguments.
var deviceCommands = []string{
	"features", "get-state", "get-serialno", "get-devpath", "reconnect",
	"forward:", "killforward:", "wait-for-",
}

// anyKind makes "adb -d wait-for-device" match a phone lent over TCP.
func anyKind(command string) string {
	for _, kind := range []string{"usb", "local"} {
		if state, ok := strings.CutPrefix(command, "wait-for-"+kind+"-"); ok {
			return "wait-for-any-" + state
		}
	}
	return command
}

// only returns the one lent phone, or the one that ANDROID_SERIAL selects among
// several. It returns "" if a tool may have connected another device instead.
func (f *front) only() (string, error) {
	lent := f.lent()
	switch len(lent) {
	case 0:
		if f.serverPort() == 0 {
			return "", errNoDevice
		}
		return "", nil
	case 1:
		return lent[0], nil
	}
	if serial := f.o.Getenv(SerialEnv); slices.Contains(lent, serial) {
		return serial, nil
	}
	return "", errSeveral
}

// forwardAny passes on a request that is for no lent phone.
func (f *front) forwardAny(c *client, request string) {
	if err := f.ensureServer(); err != nil {
		c.fail(err)
		return
	}
	f.forward(c, request, &hold{ctx: f.ctx, release: func() {}})
}

// forward passes the request to the internal server and then copies both ways
// until one side ends or the phone is revoked.
func (f *front) forward(c *client, request string, h *hold) {
	server, err := f.dial()
	if err != nil {
		c.fail(err)
		return
	}
	defer server.Close()
	defer context.AfterFunc(h.ctx, func() {
		server.Close()
		c.Close()
	})()
	if _, err := io.WriteString(server, frame(request)); err != nil {
		c.fail(err)
		return
	}
	_ = c.SetWriteDeadline(time.Time{})
	sent := make(chan struct{})
	go func() {
		defer close(sent)
		if _, err := io.Copy(server, c.r); err != nil {
			server.Close() // the client is gone, or the server is
			return
		}
		_ = server.CloseWrite()
	}()
	_, _ = io.Copy(c.TCPConn, server)
	server.Close()
	h.release()
	// Closing with unread input would reset the connection, and the client
	// could lose the end of the output.
	_ = c.CloseWrite()
	_ = c.SetReadDeadline(time.Now().Add(lingerTimeout))
	<-sent
	_, _ = io.Copy(io.Discard, c.r)
}
