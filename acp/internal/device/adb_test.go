// SPDX-License-Identifier: Apache-2.0

package device

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// offer is what an adb server shows to a phone that has approved no key.
type offer struct {
	signatures int    // one for each private key it holds
	publicKey  string // the key the phone asks the user to approve
}

// freshPhone is a phone (adb over TCP) that rejects every signature, so that
// adb sends the public key for the user to approve.
func freshPhone(t *testing.T) (addr string, offers <-chan offer) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	ch := make(chan offer, 16)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go servePhone(c, ch)
		}
	}()
	return ln.Addr().String(), ch
}

func servePhone(c net.Conn, ch chan<- offer) {
	defer c.Close()
	const (
		cnxn, auth               = 0x4e584e43, 0x48545541
		token, signature, public = 1, 2, 3
	)
	challenge := func() {
		data := bytes.Repeat([]byte{7}, 20)
		msg := binary.LittleEndian.AppendUint32(nil, auth)
		for _, v := range []uint32{token, 0, 20, 7 * 20, auth ^ 0xffffffff} {
			msg = binary.LittleEndian.AppendUint32(msg, v)
		}
		_, _ = c.Write(append(msg, data...))
	}
	var o offer
	for {
		head := make([]byte, 24)
		if _, err := io.ReadFull(c, head); err != nil {
			return
		}
		size := binary.LittleEndian.Uint32(head[12:])
		if size > 1<<20 {
			return
		}
		data := make([]byte, size)
		if _, err := io.ReadFull(c, data); err != nil {
			return
		}
		switch cmd, kind := binary.LittleEndian.Uint32(head), binary.LittleEndian.Uint32(head[4:]); {
		case cmd == cnxn:
			challenge()
		case cmd == auth && kind == signature:
			o.signatures++
			challenge()
		case cmd == auth && kind == public:
			o.publicKey = strings.TrimRight(string(data), "\x00\n")
			ch <- o // and stay unauthorized until adb hangs up
		}
	}
}

// The real adb offers a phone only the persistent key, before and after its
// server is lost, and makes no key of its own.
func TestRealADBKeepsFingerprint(t *testing.T) {
	bin, err := exec.LookPath("adb")
	if err != nil {
		t.Skip("adb is not installed")
	}
	free, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := free.Addr().(*net.TCPAddr).Port
	free.Close()

	dir := t.TempDir()
	extra := filepath.Join(dir, "extra")
	t.Setenv(VendorKeysEnv, extra) // must not be offered
	vars := env{}
	o := Options{
		ADB: bin, ADBHome: filepath.Join(dir, "home"), KeyFile: filepath.Join(dir, "adbkey"),
		File: filepath.Join(dir, "endpoints.json"), ServerPort: port, RetryDelay: 50 * time.Millisecond,
		Getenv: vars.get, Setenv: vars.set,
		Unsetenv: func(k string) error { delete(vars, k); return nil },
		Logf:     t.Logf,
	}
	ctx := context.Background()
	gen := o
	gen.defaults()
	gen.ADBHome = t.TempDir()
	for _, f := range []string{o.KeyFile, extra} {
		if out, err := runADB(ctx, gen, "keygen", f); err != nil {
			t.Fatalf("adb keygen: %v: %s", err, out)
		}
	}
	pub, err := os.ReadFile(o.KeyFile + ".pub")
	if err != nil {
		t.Fatal(err)
	}
	wantKey := strings.Fields(string(pub))[0]
	t.Cleanup(func() {
		if out, err := runADB(ctx, gen, "kill-server"); err != nil {
			t.Errorf("adb kill-server: %v: %s", err, out)
		}
	})

	addr, offers := freshPhone(t)
	if err := os.WriteFile(o.File, []byte(snap(1, lent(addr))), 0o644); err != nil {
		t.Fatal(err)
	}
	w := newWatcher(o)
	check := func() Server {
		t.Helper()
		for end := time.Now().Add(30 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
			w.step(ctx)
			select {
			case got := <-offers:
				if got.signatures != 1 {
					t.Fatalf("adb holds %d keys, want only the persistent one", got.signatures)
				}
				if f := strings.Fields(got.publicKey); len(f) == 0 || f[0] != wantKey {
					t.Fatalf("adb offered %q, want %q", got.publicKey, wantKey)
				}
				checkLinks(t, w.o)
				srv, err := w.o.Server()
				if err != nil || srv.ID == "" || srv.Foreign || srv.ID != w.serverID {
					t.Fatalf("server %+v, %v; the runner started %q", srv, err, w.serverID)
				}
				return srv
			default:
			}
		}
		t.Fatal("adb offered no key")
		return Server{}
	}
	first := check()

	// The unapproved phone does not make the runner restart the server.
	for range 5 {
		w.step(ctx)
	}
	if srv, err := w.o.Server(); err != nil || srv != first {
		t.Fatalf("server %+v, %v, want still %+v", srv, err, first)
	}

	if out, err := runADB(ctx, w.o, "kill-server"); err != nil {
		t.Fatalf("adb kill-server: %v: %s", err, out)
	}
	for len(offers) > 0 {
		<-offers
	}
	if second := check(); second == first {
		t.Fatal("the server was not restarted")
	}

	// A tool's client starts a server with the tool's key.
	if out, err := runADB(ctx, w.o, "kill-server"); err != nil {
		t.Fatalf("adb kill-server: %v: %s", err, out)
	}
	if out, err := runADB(ctx, gen, "start-server"); err != nil {
		t.Fatalf("adb start-server: %v: %s", err, out)
	}
	for len(offers) > 0 {
		<-offers
	}
	check()
}
