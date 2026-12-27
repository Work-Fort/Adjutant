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
	// SnapshotFileEnv overrides SnapshotFile, for tests.
	SnapshotFileEnv = "ADJUTANT_REMOTE_DEVICES_FILE"
	// DefaultPoll is how often the snapshot is read again. A rename on the host
	// raises no inotify event in the VM (Kata virtiofs), so it is polled.
	DefaultPoll = 2 * time.Second

	kindADB         = "adb"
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
func Start(ctx context.Context, o Options) {
	w := newWatcher(o)
	w.boot(ctx)
	go w.run(ctx)
}

// phone is an endpoint this runner told adb to connect to. No other endpoint is
// ever disconnected.
type phone struct {
	lease     string
	connected bool
	removing  bool // no longer lent, but adb has not disconnected it yet
	tries     int  // failures in a row
	retryAt   time.Time
	lastErr   string
}

// failed plans the next try, later after each failure. It reports whether the
// failure is a new one, worth a log line.
func (p *phone) failed(err error, now time.Time, delay time.Duration) bool {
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
	keyDone    bool // ADB_VENDOR_KEYS needs no more work
	restart    bool // the key appeared after startup: restart the adb server
	phones     map[string]*phone
	want       map[string]string // lent now: endpoint to lease ID
	lastState  string            // last logged snapshot state
	readFailed bool
}

func newWatcher(o Options) *watcher {
	o.defaults()
	w := &watcher{o: o, retryDelay: o.RetryDelay, phones: map[string]*phone{}}
	if w.retryDelay == 0 {
		w.retryDelay = DefaultRetryDelay
	}
	serial := o.Getenv(SerialEnv)
	w.keepSerial = serial != "" && serial != strings.TrimSpace(o.Getenv(AddrEnv))
	return w
}

// boot does the first reconcile, with a few tries for phones that do not
// connect at once.
func (w *watcher) boot(ctx context.Context) {
	w.keyDone = w.o.Getenv(VendorKeysEnv) != "" || w.o.useKey()
	if _, err := os.Stat(w.o.File); errors.Is(err, fs.ErrNotExist) {
		addr := strings.TrimSpace(w.o.Getenv(AddrEnv))
		if ok := Connect(ctx, w.o); ok || validEndpoint(addr) == nil {
			w.phones[addr] = &phone{connected: ok}
		}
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

// settled reports whether each lent phone is connected or had its tries.
func (w *watcher) settled() bool {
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
	if !w.keyDone && w.o.useKey() {
		// adb reads the key only when its server starts.
		w.keyDone, w.restart = true, true
	}
	data, err := w.read()
	if !w.adopted {
		if errors.Is(err, fs.ErrNotExist) {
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
		w.logState(fmt.Sprintf("device snapshot revision %d: %d phone(s) lent", snap.revision, len(snap.phones)))
	}
	w.want = snap.phones

	w.updateEnv() // first, so that nothing new selects a removed phone
	w.disconnectRemoved(ctx)
	w.connectNext(ctx)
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
	if len(w.want) == 0 || ctx.Err() != nil {
		return
	}
	if w.restart {
		w.restart = false
		w.o.Logf("device: %s appeared; restarting the adb server to use it", w.o.KeyFile)
		if _, err := runADB(ctx, w.o, "kill-server"); err != nil {
			w.o.Logf("device: adb kill-server failed: %v", err)
		}
		for _, p := range w.phones {
			p.connected, p.retryAt = false, time.Time{}
		}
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
// clears the selection otherwise.
func (w *watcher) updateEnv() {
	selected := ""
	if len(w.want) == 1 {
		for addr, lease := range w.want {
			if p := w.phones[addr]; p != nil && p.connected && p.lease == lease {
				selected = addr
			}
		}
	}
	w.setenv(AddrEnv, selected)
	if !w.keepSerial {
		w.setenv(SerialEnv, selected)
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
	for addr := range w.want {
		if w.due(addr) {
			d = 0
		}
	}
	for _, p := range w.phones {
		if !p.connected {
			d = min(d, p.retryAt.Sub(now))
		}
	}
	return max(d, 10*time.Millisecond)
}

// snapshot is what the runner uses of a RemoteDeviceEndpointSnapshot.
type snapshot struct {
	revision   uint64
	phones     map[string]string // unexpired adb endpoints: endpoint to lease ID
	nextExpiry time.Time         // the first of them to expire; zero if none does
}

// parseSnapshot decodes and checks a snapshot. One bad adb entry makes the
// whole snapshot invalid; entries of other kinds are ignored. Unknown fields are
// ignored too, so that a newer Nexus can add some without disconnecting phones.
func parseSnapshot(data []byte, now time.Time) (*snapshot, error) {
	var msg nexusv1.RemoteDeviceEndpointSnapshot
	if err := wire.Unmarshal(data, &msg); err != nil {
		return nil, err
	}
	if msg.GetRevision() == 0 {
		return nil, errors.New("revision 0 is invalid")
	}
	s := &snapshot{revision: msg.GetRevision(), phones: map[string]string{}}
	for _, e := range msg.GetEndpoints() {
		if e.GetKind() != kindADB {
			continue
		}
		if err := validEndpoint(e.GetEndpoint()); err != nil {
			return nil, err
		}
		if e.GetExpiresAt() != "" {
			expiry, err := time.Parse(time.RFC3339, e.GetExpiresAt())
			if err != nil {
				return nil, fmt.Errorf("expires_at of %s is not an RFC 3339 time", e.GetEndpoint())
			}
			if !expiry.After(now) {
				continue
			}
			if s.nextExpiry.IsZero() || expiry.Before(s.nextExpiry) {
				s.nextExpiry = expiry
			}
		}
		if _, dup := s.phones[e.GetEndpoint()]; dup {
			return nil, fmt.Errorf("%s is listed twice", e.GetEndpoint())
		}
		s.phones[e.GetEndpoint()] = e.GetLeaseId()
	}
	return s, nil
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
