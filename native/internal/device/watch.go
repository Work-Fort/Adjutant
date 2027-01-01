// SPDX-License-Identifier: Apache-2.0

package device

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	nexusv1 "github.com/Work-Fort/Proto/gen/go/workfort/nexus/v1"
	"github.com/Work-Fort/Proto/wire"
)

const (
	// SnapshotFile is the RemoteDeviceEndpointSnapshot (ProtoJSON) that Nexus
	// keeps current in a running VM.
	SnapshotFile = "/run/nexus/remote-devices/endpoints.json"
	// SnapshotFileEnv overrides SnapshotFile.
	SnapshotFileEnv = "ADJUTANT_REMOTE_DEVICES_FILE"
	// ToolSnapshotFileEnv tells tools such as scope-browser where the snapshot
	// is. The runner sets it when SnapshotFileEnv is set, which tools don't get.
	ToolSnapshotFileEnv = "NEXUS_REMOTE_DEVICES_FILE"
	// DefaultPoll is how often the snapshot is read again. A rename on the host
	// raises no inotify event in the VM (Kata virtiofs), so it is polled.
	DefaultPoll = 2 * time.Second

	// SerialAddrEnv is the literal <ip>:<port> of the one RFC 2217 serial port
	// lent to this VM (rfc2217://<ip>:<port>); unset with none or several.
	SerialAddrEnv = "NEXUS_DEVICE_SERIAL"
	// BrowserAddrEnv is the address of a workfort.scope.v1 browser. The runner
	// only ever removes it: a program that runs for long would keep the address
	// of a browser that is gone, and scope-browser prefers it to the snapshot,
	// which it reads again on every run.
	BrowserAddrEnv = "NEXUS_DEVICE_BROWSER"

	kindADB         = "adb"
	kindSerial      = "serial"
	kindBrowser     = "browser"
	maxSnapshotSize = 1 << 20
	maxRetryDelay   = time.Minute
	rereadDelay     = 50 * time.Millisecond
)

// Start connects adb to the phones lent to this VM and keeps following the
// snapshot in the background until ctx ends. The first reconcile is done when
// it returns, so programs started afterwards inherit the variables.
//
// Without a snapshot file (a VM without the mount) it runs Connect for
// NEXUS_DEVICE_ADB once, until a snapshot file appears. From then on only the
// snapshot counts: a missing or invalid one means that no phone is lent.
func Start(ctx context.Context, o Options) { StartController(ctx, o) }

// phone is an endpoint this runner told adb to connect to. No other endpoint is
// ever disconnected.
type phone struct {
	retry
	lease     string
	connected bool
	removing  bool // no longer lent, but adb has not disconnected it yet
}

// retry spaces out the tries of something that fails.
type retry struct {
	tries   int // failures in a row
	retryAt time.Time
	lastErr string
}

// failed plans the next try, later after each failure. It reports whether the
// failure is a new one, worth a log line.
func (p *retry) failed(err error, now time.Time, delay time.Duration) bool {
	for i := 0; i < p.tries && delay < maxRetryDelay; i++ {
		delay *= 2
	}
	p.tries++
	p.retryAt = now.Add(min(delay, maxRetryDelay))
	isNew := err.Error() != p.lastErr
	p.lastErr = err.Error()
	return isNew
}

// watcher is used by one goroutine at a time.
type watcher struct {
	o          Options
	retryDelay time.Duration
	keepSerial bool // ANDROID_SERIAL was set by someone else: leave it alone
	adopted    bool // a snapshot file was seen: NEXUS_DEVICE_ADB is ours now
	envPending bool // NEXUS_DEVICE_ADB waits for the persistent key
	key        keyID
	keyErr     string // why the key is not ready, as last logged
	attach     bool   // the last step had the key and a server to connect lent phones
	serverID   string // the adb server the runner started; "" for none
	serverKey  keyID  // the key it loaded
	start      retry  // failed starts of the server
	phones     map[string]*phone
	want       map[string]string // lent now: endpoint to lease ID
	guests     map[string]string // guest kind to its selected endpoint, as last set
	lastState  string            // last logged snapshot state
	readFailed bool
	front      *front // connects the phones on demand; nil: they are connected here
}

func newWatcher(o Options) *watcher {
	o.defaults()
	w := &watcher{o: o, retryDelay: o.RetryDelay, phones: map[string]*phone{}, guests: map[string]string{}}
	if w.retryDelay == 0 {
		w.retryDelay = DefaultRetryDelay
	}
	serial := o.Getenv(SerialEnv)
	w.keepSerial = serial != "" && serial != strings.TrimSpace(o.Getenv(AddrEnv))
	w.shareSnapshotPath()
	return w
}

// shareSnapshotPath points tools to the snapshot this runner follows when it is
// not the default one. The path is absolute: tools run in other folders.
func (w *watcher) shareSnapshotPath() {
	path := w.o.Getenv(SnapshotFileEnv)
	if path == "" {
		return
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		w.o.Logf("device: cannot tell tools where the device snapshot is: %v", err)
		return
	}
	w.setenv(ToolSnapshotFileEnv, abs)
}

// boot does the first reconcile, with a few tries for phones that do not
// connect at once.
func (w *watcher) boot(ctx context.Context) {
	if w.front != nil {
		w.step(ctx) // connects nothing, so there is nothing to try again
		return
	}
	if _, err := os.Stat(w.o.File); errors.Is(err, fs.ErrNotExist) {
		w.updateGuests(&snapshot{}) // only a snapshot selects a serial port
		w.attachEnv(ctx)
		return
	}
	limit := time.Now().Add(time.Duration(w.o.Attempts) * (w.o.AttemptTimeout + w.retryDelay))
	for {
		delay := w.step(ctx)
		if w.settled() || time.Now().Add(delay).After(limit) || !sleep(ctx, delay) {
			return
		}
	}
}

// attachEnv connects the phone of NEXUS_DEVICE_ADB, or leaves it for a later
// step when the persistent key is not there yet.
func (w *watcher) attachEnv(ctx context.Context) {
	addr := strings.TrimSpace(w.o.Getenv(AddrEnv))
	ok := w.connectEnv(ctx)
	w.envPending = addr != "" && w.keyErr != ""
	if ok || (!w.envPending && validEndpoint(addr) == nil) {
		w.phones[addr] = &phone{connected: ok}
	}
}

// offerEnv offers the phone of NEXUS_DEVICE_ADB on demand.
func (w *watcher) offerEnv() {
	addr := strings.TrimSpace(w.o.Getenv(AddrEnv))
	if addr == "" || w.want != nil {
		return
	}
	w.want = map[string]string{}
	if err := validEndpoint(addr); err != nil {
		w.o.Logf("device: continuing without the phone of %s: %v", AddrEnv, err)
		return
	}
	w.want[addr] = "" // its lease is not known yet
	w.updateEnv()
	w.front.offer(w.want)
}

// settled reports whether each lent phone is connected or had its tries. A
// missing key is not waited for.
func (w *watcher) settled() bool {
	if len(w.want) > 0 && !w.attach {
		return w.keyErr != "" || w.start.tries >= w.o.Attempts
	}
	for addr := range w.want {
		if p := w.phones[addr]; p == nil || p.removing || (!p.connected && p.tries < w.o.Attempts) {
			return false
		}
	}
	return true
}

func (w *watcher) run(ctx context.Context) {
	for ctx.Err() == nil {
		if !sleep(ctx, w.step(ctx)) {
			return
		}
	}
}

func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// step reads the snapshot and makes adb and the variables follow it. It
// connects at most one phone, so that a slow one does not delay a removal, and
// returns how long to wait before the next step.
func (w *watcher) step(ctx context.Context) time.Duration {
	if w.front != nil {
		w.front.listen()
	}
	data, err := w.read()
	if !w.adopted {
		if errors.Is(err, fs.ErrNotExist) {
			w.updateGuests(&snapshot{})
			if w.front != nil {
				w.offerEnv()
			} else if w.envPending {
				w.attachEnv(ctx)
			}
			return w.o.Poll
		}
		w.adopted = true
	}
	var snap *snapshot
	if err == nil {
		snap, err = parseSnapshot(data, w.o.Now())
	}
	if err != nil {
		snap = &snapshot{}
		w.logState(fmt.Sprintf("no usable device snapshot, no phone is lent: %v", err))
	} else {
		state := fmt.Sprintf("device snapshot revision %d: %d phone(s), %d serial port(s), %d browser(s) lent",
			snap.revision, len(snap.phones), len(snap.guests[kindSerial]), len(snap.guests[kindBrowser]))
		for _, g := range guestKinds {
			if err := snap.guestErr[g.kind]; err != nil {
				state += fmt.Sprintf("; %s entries are unusable: %v", g.kind, err)
			}
		}
		w.logState(state)
	}
	w.want = snap.phones
	w.updateGuests(snap) // serial and browser do not wait for adb

	if w.front != nil {
		w.updateEnv()
		w.front.offer(w.want)
		return w.delay(snap.nextExpiry)
	}
	w.updateEnv() // first, so that nothing new selects a removed phone
	w.disconnectRemoved(ctx)
	if w.attach = w.superviseServer(ctx); w.attach {
		w.connectNext(ctx)
	}
	w.updateEnv()
	return w.delay(snap.nextExpiry)
}

func (w *watcher) logState(s string) {
	if s != w.lastState {
		w.lastState = s
		w.o.Logf("device: %s", s)
	}
}

// read returns the snapshot. A read that fails after a good one is tried once
// more: a rename on the host can break a single read over virtiofs.
func (w *watcher) read() ([]byte, error) {
	data, err := readSnapshot(w.o.File)
	if err != nil && w.adopted && !w.readFailed {
		time.Sleep(rereadDelay)
		data, err = readSnapshot(w.o.File)
	}
	w.readFailed = err != nil
	return data, err
}

func readSnapshot(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxSnapshotSize+1))
	if err == nil && len(data) > maxSnapshotSize {
		err = errors.New("the file is too large")
	}
	return data, err
}

func (w *watcher) disconnectRemoved(ctx context.Context) {
	for _, addr := range slices.Sorted(maps.Keys(w.phones)) {
		p := w.phones[addr]
		lease, lent := w.want[addr]
		if lent && p.lease == "" {
			p.lease = lease // connected from NEXUS_DEVICE_ADB before the snapshot
		}
		if lent && p.lease == lease {
			p.removing = false
			continue
		}
		// Not lent any more, or the port now belongs to another lease.
		if !p.removing {
			*p = phone{lease: p.lease, removing: true}
		}
		if srv, err := w.o.Server(); err == nil && srv.ID == "" {
			// The connection ended with the server; adb would start a new one.
			delete(w.phones, addr)
			w.o.Logf("device: %s is no longer lent; no adb server is running", addr)
			continue
		}
		if ctx.Err() != nil || w.o.Now().Before(p.retryAt) {
			continue
		}
		out, err := runADB(ctx, w.o, "disconnect", addr)
		if err != nil && !strings.Contains(out, "no such device") && !errors.Is(err, exec.ErrNotFound) {
			if p.failed(err, w.o.Now(), w.retryDelay) {
				w.o.Logf("device: adb disconnect %s failed, will retry: %v", addr, err)
			}
			continue
		}
		delete(w.phones, addr)
		w.o.Logf("device: %s is no longer lent; adb disconnected", addr)
	}
}

func (w *watcher) connectNext(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	for _, addr := range slices.Sorted(maps.Keys(w.want)) {
		if !w.due(addr) {
			continue
		}
		p := w.phones[addr]
		if p == nil {
			p = &phone{lease: w.want[addr]}
			w.phones[addr] = p
		}
		out, err := connectOnce(ctx, w.o, addr)
		if err != nil {
			if p.failed(err, w.o.Now(), w.retryDelay) && ctx.Err() == nil {
				w.o.Logf("device: adb connect %s failed, will retry: %v", addr, err)
			}
			return
		}
		*p = phone{lease: p.lease, connected: true}
		w.o.Logf("device: adb connected to %s: %s", addr, out)
		return
	}
}

// due reports whether the lent phone at addr should be connected now.
func (w *watcher) due(addr string) bool {
	p := w.phones[addr]
	return p == nil || (!p.connected && !p.removing && !w.o.Now().Before(p.retryAt))
}

// updateEnv selects the phone when exactly one is lent and connected, and
// clears the selection otherwise. On demand it need not be connected, and
// ANDROID_SERIAL stays unset: the proxy finds the one phone without it, and a
// running program would keep the old address when the phone changes its port.
func (w *watcher) updateEnv() {
	selected := ""
	if len(w.want) == 1 {
		for addr, lease := range w.want {
			if p := w.phones[addr]; w.front != nil || (p != nil && p.connected && p.lease == lease) {
				selected = addr
			}
		}
	}
	w.setenv(AddrEnv, selected)
	if w.keepSerial {
		return
	}
	if w.front != nil {
		selected = ""
	}
	w.setenv(SerialEnv, selected)
}

// guestKinds are the kinds the runner never connects to, and they never touch
// adb. It selects a serial port through a variable. Browsers have none: tools
// find them in the snapshot, and the runner only logs them.
var guestKinds = []struct{ kind, env string }{
	{kindSerial, SerialAddrEnv},
	{kindBrowser, ""},
}

// updateGuests follows the serial port and the browser when exactly one of its
// kind is lent, and none otherwise. It sets the variable of the serial port and
// removes an inherited one of a browser.
func (w *watcher) updateGuests(snap *snapshot) {
	w.setenv(BrowserAddrEnv, "")
	for _, g := range guestKinds {
		selected, lease := "", ""
		if len(snap.guests[g.kind]) == 1 {
			for addr, l := range snap.guests[g.kind] {
				selected, lease = addr, l
			}
		}
		if prev := w.guests[g.kind]; prev != selected+" "+lease {
			switch {
			case selected != "" && g.env == "":
				w.o.Logf("device: %s %s is lent (lease %s); tools find it in the snapshot", g.kind, selected, lease)
			case selected != "":
				w.o.Logf("device: %s %s is lent (lease %s); %s selects it", g.kind, selected, lease, g.env)
			case prev != "":
				w.o.Logf("device: %s %s is no longer selected (%d lent)", g.kind, strings.Fields(prev)[0], len(snap.guests[g.kind]))
			}
		}
		if selected == "" {
			delete(w.guests, g.kind)
		} else {
			w.guests[g.kind] = selected + " " + lease
		}
		if g.env != "" {
			w.setenv(g.env, selected)
		}
	}
}

// setenv sets or, for "", removes a variable: adb takes an empty
// ANDROID_SERIAL for the name of a phone.
func (w *watcher) setenv(key, value string) {
	if w.o.Getenv(key) == value {
		return
	}
	var err error
	if value == "" {
		err = w.o.Unsetenv(key)
	} else {
		err = w.o.Setenv(key, value)
	}
	if err != nil {
		w.o.Logf("device: cannot change %s: %v", key, err)
	}
}

// delay is the time until the next poll, expiry or retry.
func (w *watcher) delay(expiry time.Time) time.Duration {
	now, d := w.o.Now(), w.o.Poll
	if !expiry.IsZero() {
		d = min(d, expiry.Sub(now))
	}
	if w.front != nil {
		return max(d, 10*time.Millisecond)
	}
	for addr := range w.want {
		if w.attach && w.due(addr) {
			d = 0
		}
	}
	if len(w.want) > 0 && !w.attach && w.keyErr == "" {
		d = min(d, w.start.retryAt.Sub(now))
	}
	for _, p := range w.phones {
		if !p.connected && (w.attach || p.removing) {
			d = min(d, p.retryAt.Sub(now))
		}
	}
	return max(d, 10*time.Millisecond)
}

// snapshot is what the runner uses of a RemoteDeviceEndpointSnapshot.
type snapshot struct {
	revision uint64
	phones   map[string]string // unexpired adb endpoints: endpoint to lease ID
	// unexpired serial and browser endpoints, by kind: endpoint to lease ID
	guests map[string]map[string]string
	// why a guest kind was dropped; its endpoints are then all left out
	guestErr   map[string]error
	nextExpiry time.Time // the first endpoint to expire; zero if none does
}

// parseSnapshot decodes and checks a snapshot. One bad adb entry makes the
// whole snapshot invalid. One bad serial or browser entry drops every endpoint
// of its kind but leaves the phones alone. Entries of other kinds are ignored.
// Unknown fields are ignored too, so that a newer Nexus can add some without
// disconnecting phones.
func parseSnapshot(data []byte, now time.Time) (*snapshot, error) {
	var msg nexusv1.RemoteDeviceEndpointSnapshot
	if err := wire.Unmarshal(data, &msg); err != nil {
		return nil, err
	}
	if msg.GetRevision() == 0 {
		return nil, errors.New("revision 0 is invalid")
	}
	s := &snapshot{
		revision: msg.GetRevision(),
		phones:   map[string]string{},
		guests:   map[string]map[string]string{kindSerial: {}, kindBrowser: {}},
		guestErr: map[string]error{},
	}
	var expiries []struct {
		kind string
		at   time.Time
	}
	for _, e := range msg.GetEndpoints() {
		kind := e.GetKind()
		var into map[string]string
		switch kind {
		case kindADB:
			into = s.phones
		case kindSerial, kindBrowser:
			if s.guestErr[kind] != nil {
				continue
			}
			into = s.guests[kind]
		default:
			continue
		}
		active, expiry, err := parseEndpoint(e, now)
		if err == nil {
			if _, dup := into[e.GetEndpoint()]; dup && active {
				err = fmt.Errorf("%s is listed twice", e.GetEndpoint())
			}
		}
		if err != nil {
			if kind == kindADB {
				return nil, err
			}
			s.guestErr[kind] = err
			s.guests[kind] = map[string]string{}
			continue
		}
		if !active {
			continue
		}
		if !expiry.IsZero() {
			expiries = append(expiries, struct {
				kind string
				at   time.Time
			}{kind, expiry})
		}
		into[e.GetEndpoint()] = e.GetLeaseId()
	}
	for _, x := range expiries {
		if s.guestErr[x.kind] == nil && (s.nextExpiry.IsZero() || x.at.Before(s.nextExpiry)) {
			s.nextExpiry = x.at
		}
	}
	return s, nil
}

// parseEndpoint checks one entry. It reports whether the lease is still active
// and when it expires: zero for until_revoked, and for an older Nexus that
// sends neither field (the lease then lasts while it is listed).
func parseEndpoint(e *nexusv1.RemoteDeviceEndpoint, now time.Time) (bool, time.Time, error) {
	if err := validEndpoint(e.GetEndpoint()); err != nil {
		return false, time.Time{}, err
	}
	if e.GetExpiresAt() == "" {
		return true, time.Time{}, nil
	}
	if e.GetUntilRevoked() {
		return false, time.Time{}, fmt.Errorf("%s is until_revoked and has expires_at", e.GetEndpoint())
	}
	expiry, err := time.Parse(time.RFC3339, e.GetExpiresAt())
	if err != nil {
		return false, time.Time{}, fmt.Errorf("expires_at of %s is not an RFC 3339 time", e.GetEndpoint())
	}
	return expiry.After(now), expiry, nil
}

// validEndpoint accepts only a literal <ip>:<port>, written the way adb names
// the device, so it can be neither a host name nor a flag.
func validEndpoint(s string) error {
	bad := fmt.Errorf("endpoint %.64q is not a literal <ip>:<port>", s)
	host, port, err := net.SplitHostPort(s)
	if err != nil {
		return bad
	}
	ip, err := netip.ParseAddr(host)
	if err != nil || ip.Zone() != "" {
		return bad
	}
	n, err := strconv.ParseUint(port, 10, 16)
	if err != nil || n == 0 || netip.AddrPortFrom(ip, uint16(n)).String() != s {
		return bad
	}
	return nil
}
