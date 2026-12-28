// SPDX-License-Identifier: Apache-2.0

package device

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Whatever happened to the server, the runner's own one with the persistent
// key takes over and gets every lent phone back.
func TestServerLossRestartsAndReconnects(t *testing.T) {
	for name, tc := range map[string]struct {
		server string // what runs afterwards
		phone  bool   // and it has phone A
		kill   bool
	}{
		"gone":                               {},
		"replaced":                           {server: "other runner", kill: true},
		"replaced and phone connected by it": {server: "other runner", phone: true, kill: true},
		"foreign user":                       {server: "other tool", phone: true, kill: true},
	} {
		t.Run(name, func(t *testing.T) {
			l := newLab(t, nil)
			l.write(snap(1, lent(phoneA), lent(phoneB)))
			w := l.boot()
			steps(w)
			l.want("", phoneA, phoneB)
			n := len(l.adbCalls())

			l.setServer(tc.server)
			if tc.phone {
				l.touch(filepath.Join(l.conns, phoneA))
			}
			steps(w)
			l.want("", phoneA, phoneB)
			want := []string{"start-server", "connect " + phoneA, "connect " + phoneB}
			if tc.kill {
				want = append([]string{"kill-server"}, want...)
			}
			l.wantCalls(n, want...)
		})
	}
}

// A server that ran before the runner may have loaded any key.
func TestUnknownServerIsReplacedAtBoot(t *testing.T) {
	l := newLab(t, nil)
	l.setServer("other runner")
	l.write(snap(1))
	w := l.boot()
	l.wantCalls(0) // not touched while no phone is lent
	l.write(snap(2, lent(phoneA)))
	steps(w)
	l.want(phoneA, phoneA)
	l.wantCalls(0, "kill-server", "start-server", "connect "+phoneA)
}

func TestMissingPhoneRestartsServer(t *testing.T) {
	l := newLab(t, nil)
	l.write(snap(1, lent(phoneA)))
	w := l.boot()
	n := len(l.adbCalls())
	remove(t, filepath.Join(l.conns, phoneA))
	steps(w)
	l.want(phoneA, phoneA)
	l.wantCalls(n, "kill-server", "start-server", "connect "+phoneA)
}

// The stand-in lists every phone as unauthorized, and a phone that refuses
// fails to connect. Neither is a loss of the server.
func TestUnapprovedPhoneKeepsServer(t *testing.T) {
	l := newLab(t, nil)
	l.touch(filepath.Join(l.fail, phoneB))
	l.write(snap(1, lent(phoneA), lent(phoneB)))
	w := l.boot()
	for range 5 {
		steps(w)
	}
	for _, c := range l.adbCalls()[1:] {
		if c == "kill-server" || c == "start-server" {
			t.Fatalf("server restarted: %q", l.adbCalls())
		}
	}
}

// A server that cannot be replaced has an unknown key: no phone is connected
// through it, and the tries are spaced out.
func TestStubbornForeignServerIsNotUsed(t *testing.T) {
	start := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	l := newLab(t, nil)
	l.setClock(start)
	l.o.RetryDelay = 4 * time.Second
	l.o.Poll = time.Hour
	l.o.Server = func() (Server, error) { return Server{ID: "7", Foreign: true}, nil }
	l.write(snap(1, lent(phoneA)))
	w := newWatcher(l.o)
	steps(w)
	l.want("")
	l.wantCalls(0, "kill-server", "start-server")
	if d := w.step(context.Background()); d != 4*time.Second {
		t.Fatalf("next step in %s, want 4s", d)
	}
}

func TestKeyChangeRestartsServer(t *testing.T) {
	l := newLab(t, nil)
	l.write(snap(1, lent(phoneA)))
	w := l.boot()
	n := len(l.adbCalls())

	// The same key again: the server has it already.
	l.removeKey()
	steps(w)
	l.want(phoneA, phoneA)
	l.addKey()
	steps(w)
	l.want(phoneA, phoneA)
	l.wantCalls(n)

	if err := os.WriteFile(l.o.KeyFile, []byte("another"), 0o600); err != nil {
		t.Fatal(err)
	}
	steps(w)
	l.want(phoneA, phoneA)
	l.wantCalls(n, "kill-server", "start-server", "connect "+phoneA)
}

// With both the server and the key gone, nothing may start a server.
func TestServerLossWithoutKey(t *testing.T) {
	for _, revoke := range []bool{false, true} {
		l := newLab(t, nil)
		l.write(snap(1, lent(phoneA)))
		w := l.boot()
		n := len(l.adbCalls())
		l.removeKey()
		l.setServer("")
		if revoke {
			l.write(snap(2))
		}
		steps(w)
		l.want("")
		l.wantCalls(n)
		if len(w.phones) != 0 {
			t.Fatalf("phones %v", w.phones)
		}
	}
}

func TestParseServer(t *testing.T) {
	const (
		head    = "  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode\n"
		tail    = " 00000000:00000000 00:00000000 00000000 "
		v4      = "   0: 0100007F:13AD 00000000:0000 0A" + tail + " 999        0 1170 1 0 100 0 0 10 0\n"
		client  = "   1: 0100007F:13AD 0100007F:C000 01" + tail + "1000        0 1171 1 0 100 0 0 10 0\n"
		port    = "   2: 0100007F:13AE 00000000:0000 0A" + tail + "1000        0 1172 1 0 100 0 0 10 0\n"
		public  = "   3: 0100A8C0:13AD 00000000:0000 0A" + tail + "1000        0 1173 1 0 100 0 0 10 0\n"
		v6      = "   0: 00000000000000000000000001000000:13AD 00000000000000000000000000000000:0000 0A" + tail + "1000        0 1174 1 0 100 0 0 10 0\n"
		anyAddr = "   1: 00000000:13AD 00000000:0000 0A" + tail + "1000        0 1175 1 0 100 0 0 10 0\n"
	)
	for name, tc := range map[string]struct {
		tables string
		want   Server
	}{
		"none":             {head + client + port + public, Server{}},
		"runner":           {head + client + v4 + port, Server{ID: "1170"}},
		"foreign":          {head + v6, Server{ID: "1174", Foreign: true}},
		"IPv4 wins":        {head + v4 + head + v6, Server{ID: "1170"}},
		"any address":      {head + anyAddr, Server{ID: "1175", Foreign: true}},
		"exact before any": {head + anyAddr + v4, Server{ID: "1170"}},
		"garbage":          {"x\n\n", Server{}},
	} {
		if got := parseServer(tc.tables, 5037, 999); got != tc.want {
			t.Errorf("%s: %+v, want %+v", name, got, tc.want)
		}
	}
}
