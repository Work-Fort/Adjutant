// SPDX-License-Identifier: Apache-2.0

package toolsock

import (
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func shortDir(t *testing.T) string {
	t.Helper()
	d, err := os.MkdirTemp("/tmp", "ts")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(d) })
	return d
}

type echo struct{ N int }

func serve(t *testing.T, allowed []int, calls *atomic.Int32) *Server {
	t.Helper()
	path := filepath.Join(shortDir(t), "tools.sock")
	s, err := Serve(Options{
		Path: path, AllowedUIDs: allowed, OwnerUID: os.Geteuid(), OwnerGID: -1,
		Handlers: map[string]Handler{"cron": func(p json.RawMessage) (any, error) {
			calls.Add(1)
			var e echo
			if err := json.Unmarshal(p, &e); err != nil {
				return nil, err
			}
			return e, nil
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s
}

func TestAllowedPeerAndAction(t *testing.T) {
	var calls atomic.Int32
	s := serve(t, []int{os.Geteuid()}, &calls)
	var got echo
	if err := Call(s.Path(), "cron", echo{N: 7}, &got); err != nil || got.N != 7 {
		t.Fatalf("got %+v, %v", got, err)
	}
	info, err := os.Lstat(s.Path())
	if err != nil || info.Mode().Perm() != SocketMode || info.Mode().Type() != os.ModeSocket {
		t.Fatalf("socket mode %v, %v", info.Mode(), err)
	}
}

func TestControlActionsRejected(t *testing.T) {
	var calls atomic.Int32
	s := serve(t, []int{os.Geteuid()}, &calls)
	for _, a := range []string{"drain", "status", "hold", "release", "cancel", "reconfigure", "bg", "nope", ""} {
		var got echo
		err := Call(s.Path(), a, echo{}, &got)
		if err == nil || !strings.Contains(err.Error(), "not available on the tool socket") {
			t.Errorf("%q: %v", a, err)
		}
	}
	if calls.Load() != 0 {
		t.Fatal("handler ran for a rejected action")
	}
}

func TestWrongPeerRejectedBeforeDecode(t *testing.T) {
	var calls atomic.Int32
	s := serve(t, []int{os.Geteuid() + 4242}, &calls)
	var got echo
	err := Call(s.Path(), "cron", echo{N: 1}, &got)
	if err == nil {
		t.Fatal("wrong peer was answered")
	}
	// The server closes without reading: a raw peer sees EOF and no reply.
	conn, err := net.Dial("unix", s.Path())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, 1)
	if n, err := conn.Read(buf); n != 0 || err == nil {
		t.Fatalf("read %d bytes, %v", n, err)
	}
	if calls.Load() != 0 {
		t.Fatal("handler ran for a wrong peer")
	}
}

func TestOversizedRequestRejected(t *testing.T) {
	var calls atomic.Int32
	s := serve(t, []int{os.Geteuid()}, &calls)
	big := strings.Repeat("x", MaxRequestBytes+10)
	var got echo
	err := Call(s.Path(), "cron", map[string]string{"pad": big}, &got)
	if err == nil {
		t.Fatal("oversized request accepted")
	}
	if calls.Load() != 0 {
		t.Fatal("handler ran for an oversized request")
	}
}

func TestDeadlineClosesIdlePeer(t *testing.T) {
	if testing.Short() {
		t.Skip("waits for the I/O deadline")
	}
	var calls atomic.Int32
	s := serve(t, []int{os.Geteuid()}, &calls)
	conn, err := net.Dial("unix", s.Path())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_, _ = conn.Write([]byte(`{"action":"cron"`)) // never finished
	_ = conn.SetReadDeadline(time.Now().Add(IOTimeout + 3*time.Second))
	start := time.Now()
	_, _ = conn.Read(make([]byte, 256))
	if time.Since(start) > IOTimeout+2*time.Second {
		t.Fatal("server kept an idle peer past its deadline")
	}
}

func TestRefusesSymlinkAndRegularFile(t *testing.T) {
	d := shortDir(t)
	reg := filepath.Join(d, "reg.sock")
	if err := os.WriteFile(reg, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	opts := Options{AllowedUIDs: []int{os.Geteuid()}, OwnerUID: -1, OwnerGID: -1}
	opts.Path = reg
	if _, err := Serve(opts); err == nil {
		t.Fatal("regular file was replaced")
	}
	if b, _ := os.ReadFile(reg); string(b) != "keep" {
		t.Fatal("regular file changed")
	}
	link := filepath.Join(d, "link.sock")
	if err := os.Symlink(reg, link); err != nil {
		t.Fatal(err)
	}
	opts.Path = link
	if _, err := Serve(opts); err == nil {
		t.Fatal("symlink was accepted")
	}
	// A symlinked directory is refused too.
	real := filepath.Join(d, "real")
	_ = os.Mkdir(real, 0o700)
	ldir := filepath.Join(d, "ldir")
	_ = os.Symlink(real, ldir)
	opts.Path = filepath.Join(ldir, "tools.sock")
	if _, err := Serve(opts); err == nil {
		t.Fatal("symlinked dir was accepted")
	}
}

func TestNeverStealsLiveSocket(t *testing.T) {
	var calls atomic.Int32
	s := serve(t, []int{os.Geteuid()}, &calls)
	_, err := Serve(Options{Path: s.Path(), AllowedUIDs: []int{os.Geteuid()}, OwnerUID: -1, OwnerGID: -1})
	if err == nil || !strings.Contains(err.Error(), "in use") {
		t.Fatalf("got %v", err)
	}
}

func TestWrongOwnerRefused(t *testing.T) {
	path := filepath.Join(shortDir(t), "tools.sock")
	_, err := Serve(Options{Path: path, AllowedUIDs: []int{os.Geteuid()}, OwnerUID: os.Geteuid() + 1, OwnerGID: -1})
	if err == nil {
		t.Fatal("socket with unexpected owner was served")
	}
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("refused socket left behind: %v", err)
	}
}

func TestNoFallback(t *testing.T) {
	d := shortDir(t)
	// A live listener at another path (standing in for the drain socket) must
	// never be reached when the tool socket is missing.
	other := filepath.Join(d, "adjutant-drain.sock")
	ln, err := net.Listen("unix", other)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	var hits atomic.Int32
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			hits.Add(1)
			c.Close()
		}
	}()
	t.Setenv("ADJUTANT_DRAIN_SOCKET", other)
	var got echo
	if err := Call(ClientPath(func(string) string { return filepath.Join(d, "missing.sock") }), "cron", echo{}, &got); err == nil {
		t.Fatal("missing tool socket did not fail")
	}
	time.Sleep(50 * time.Millisecond)
	if hits.Load() != 0 {
		t.Fatal("client fell back to another socket")
	}
}

func TestPaths(t *testing.T) {
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	if got := ClientPath(env(nil)); got != DefaultPath {
		t.Fatal(got)
	}
	if got := ClientPath(env(map[string]string{EnvPath: "/x/t.sock"})); got != "/x/t.sock" {
		t.Fatal(got)
	}
	if got := ServerPath(env(nil), true, "/s"); got != DefaultPath {
		t.Fatal(got)
	}
	if got := ServerPath(env(nil), false, "/s"); got != "/s/run/adjutant-tools.sock" {
		t.Fatal(got)
	}
}

func TestPrepareDirRefusals(t *testing.T) {
	d := shortDir(t)
	ww := filepath.Join(d, "ww")
	_ = os.Mkdir(ww, 0o777)
	_ = os.Chmod(ww, 0o777)
	if err := PrepareDir(filepath.Join(ww, "adjutant-tools"), os.Geteuid(), os.Getegid()); err == nil {
		t.Fatal("world-writable parent accepted")
	}
	target := filepath.Join(d, "target")
	_ = os.Mkdir(target, 0o700)
	link := filepath.Join(d, "adjutant-tools")
	_ = os.Symlink(target, link)
	if err := PrepareDir(link, os.Geteuid(), os.Getegid()); err == nil {
		t.Fatal("symlinked dir accepted")
	}
	ok := filepath.Join(d, "ok")
	if err := PrepareDir(ok, os.Geteuid(), os.Getegid()); err != nil {
		t.Fatal(err)
	}
	info, _ := os.Lstat(ok)
	if info.Mode()&os.ModeSetgid == 0 || info.Mode().Perm() != 0o750 {
		t.Fatalf("mode %v", info.Mode())
	}
}

func TestRequireSplitDir(t *testing.T) {
	d := shortDir(t)
	uid, gid := os.Geteuid(), os.Getegid()
	base := Options{AllowedUIDs: []int{uid}, OwnerUID: uid, OwnerGID: gid, RequireSplitDir: true}

	// Unchecked owner GID is refused in split-UID mode.
	good := filepath.Join(d, "good")
	if err := PrepareDir(good, uid, gid); err != nil {
		t.Fatal(err)
	}
	o := base
	o.Path, o.OwnerGID = filepath.Join(good, "tools.sock"), -1
	if _, err := Serve(o); err == nil {
		t.Fatal("split-UID socket served without a GID check")
	}

	// A plain 0700 directory (no setgid, wrong mode) is refused.
	plain := filepath.Join(d, "plain")
	_ = os.Mkdir(plain, 0o700)
	o = base
	o.Path = filepath.Join(plain, "tools.sock")
	if _, err := Serve(o); err == nil {
		t.Fatal("directory without mode 02750 accepted")
	}
	if _, err := os.Lstat(o.Path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("socket created in refused dir: %v", err)
	}

	// A directory with the wrong group is refused.
	o = base
	o.Path, o.OwnerGID = filepath.Join(good, "tools.sock"), gid+1
	if _, err := Serve(o); err == nil {
		t.Fatal("directory with unexpected group accepted")
	}

	// The prepared 02750 directory is accepted and the socket owner checked.
	o = base
	o.Path = filepath.Join(good, "tools.sock")
	s, err := Serve(o)
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
}
