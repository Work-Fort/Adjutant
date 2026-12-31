// SPDX-License-Identifier: Apache-2.0

package device

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// wireADBName is the test binary as an adb whose server speaks the host
// protocol, so that the proxy can pass requests on to it.
const wireADBName = "adb-wire"

func init() {
	if filepath.Base(os.Args[0]) == wireADBName {
		os.Exit(wireADB(os.Args[1:]))
	}
}

func wireADB(args []string) int {
	addr := strings.Replace(strings.TrimPrefix(os.Getenv("ADB_SERVER_SOCKET"), "tcp:"), "localhost", "127.0.0.1", 1)
	if args[0] == "server" {
		return wireServer(addr)
	}
	log, err := os.OpenFile(filepath.Join(filepath.Dir(os.Args[0]), "calls"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return 1
	}
	fmt.Fprintln(log, strings.Join(args, " "))
	log.Close()
	if args[0] == "start-server" {
		cmd := exec.Command(os.Args[0], "server")
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if err := cmd.Start(); err != nil {
			return 1
		}
		for range 500 {
			if c, err := net.Dial("tcp", addr); err == nil {
				c.Close()
				return 0
			}
			time.Sleep(10 * time.Millisecond)
		}
		return 1
	}
	request := "host:kill"
	if args[0] != "kill-server" {
		request = "host:" + strings.Join(args, ":")
	}
	c, err := net.Dial("tcp", addr)
	if err != nil {
		fmt.Println(err)
		return 1
	}
	defer c.Close()
	_, _ = io.WriteString(c, frame(request))
	status := make([]byte, 4)
	_, _ = io.ReadFull(c, status)
	text, _ := readFrame(c)
	fmt.Println(text)
	if string(status) != "OKAY" {
		return 1
	}
	return 0
}

// wireServer holds a TCP connection to each phone it is told to connect to. A
// transport echoes what the client sends.
func wireServer(addr string) int {
	time.AfterFunc(2*time.Minute, func() { os.Exit(1) }) // never outlive the tests for long
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return 1
	}
	var mu sync.Mutex
	phones := map[string]net.Conn{}
	serve := func(c net.Conn) {
		defer c.Close()
		request, err := readFrame(c)
		if err != nil {
			return
		}
		answer := func(status, text string) { _, _ = io.WriteString(c, status+frame(text)) }
		if addr, ok := strings.CutPrefix(request, "host:connect:"); ok {
			p, err := net.Dial("tcp", addr)
			if err == nil {
				_, err = io.ReadFull(p, make([]byte, 1))
			}
			if err != nil {
				answer("OKAY", fmt.Sprintf("failed to connect to '%s': %v", addr, err))
				return
			}
			mu.Lock()
			phones[addr] = p
			mu.Unlock()
			answer("OKAY", "connected to "+addr)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		if addr, ok := strings.CutPrefix(request, "host:disconnect:"); ok {
			p := phones[addr]
			if p == nil {
				answer("FAIL", "no such device '"+addr+"'")
				return
			}
			p.Close()
			delete(phones, addr)
			answer("OKAY", "disconnected "+addr)
			return
		}
		serial, ok := strings.CutPrefix(request, "host:transport:")
		if !ok {
			serial, ok = strings.CutPrefix(request, "host:tport:serial:")
		}
		if ok {
			if phones[serial] == nil {
				answer("FAIL", "device '"+serial+"' not found")
				return
			}
			_, _ = io.WriteString(c, "OKAY")
			mu.Unlock()
			_, _ = io.Copy(c, c)
			mu.Lock()
			return
		}
		switch request {
		case "host:kill":
			_, _ = io.WriteString(c, "OKAY")
			os.Exit(0)
		case "host:devices", "host:devices-l":
			text := ""
			for a := range phones {
				text += a + "\tdevice transport_id:7\n"
			}
			answer("OKAY", text)
		default:
			answer("OKAY", "server got "+request)
		}
	}
	for {
		c, err := ln.Accept()
		if err != nil {
			return 1
		}
		go serve(c)
	}
}

// lentPhone is the endpoint of a phone that Nexus lends to several VMs: it
// takes one connection at a time and refuses others.
type lentPhone struct {
	addr string
	mu   sync.Mutex
	open int
	busy bool // refuse everyone
}

func newLentPhone(t *testing.T) *lentPhone {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	p := &lentPhone{addr: ln.Addr().String()}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				p.mu.Lock()
				refuse := p.busy || p.open > 0
				if !refuse {
					p.open++
				}
				p.mu.Unlock()
				if refuse {
					return
				}
				_, _ = c.Write([]byte{1})
				_, _ = io.Copy(io.Discard, c)
				p.mu.Lock()
				p.open--
				p.mu.Unlock()
			}()
		}
	}()
	return p
}

func (p *lentPhone) connections() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.open
}

func (p *lentPhone) setBusy(busy bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.busy = busy
}

// vm is a lab with a Controller that connects phones on demand.
type vm struct {
	*lab
	*Controller
}

// newVM starts a Controller for the snapshot; "" is no snapshot file.
func newVM(t *testing.T, vars map[string]string, snapshot string) *vm {
	t.Helper()
	l := newLab(t, vars)
	l.o.Server = nil // the real lookup finds the stand-in's server
	l.o.OnDemand = true
	l.o.ServerPort = -1
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(filepath.Dir(l.calls), wireADBName)
	if err := os.Symlink(self, link); err != nil {
		t.Fatal(err)
	}
	// With -race, each exit of the stand-in would otherwise take a second.
	script := fmt.Sprintf("#!/bin/sh\nGORACE=atexit_sleep_ms=0 exec %q \"$@\"\n", link)
	if err := os.WriteFile(l.o.ADB, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if snapshot != "" {
		l.write(snapshot)
	}
	v := &vm{l, StartController(context.Background(), l.o)}
	t.Cleanup(v.Close)
	if v.ProxyAddr() == "" {
		t.Fatalf("the proxy does not listen; logs %q", l.logs)
	}
	return v
}

// count is the number of adb commands so far that start with prefix.
func (v *vm) count(prefix string) int {
	n := 0
	for _, c := range readCalls(v.t, v.calls) {
		if strings.HasPrefix(c, prefix) {
			n++
		}
	}
	return n
}

// send opens a connection to the proxy, sends one request and returns the
// status.
func (v *vm) send(request string) (net.Conn, *bufio.Reader, string) {
	v.t.Helper()
	c, err := net.Dial("tcp", v.ProxyAddr())
	if err != nil {
		v.t.Fatal(err)
	}
	v.t.Cleanup(func() { c.Close() })
	_ = c.SetDeadline(time.Now().Add(20 * time.Second))
	if _, err := io.WriteString(c, frame(request)); err != nil {
		v.t.Fatal(err)
	}
	r := bufio.NewReader(c)
	status := make([]byte, 4)
	if _, err := io.ReadFull(r, status); err != nil {
		v.t.Fatalf("%s: %v", request, err)
	}
	return c, r, string(status)
}

// ask sends a request with a short answer and returns status and text.
func (v *vm) ask(request string) string {
	v.t.Helper()
	c, r, status := v.send(request)
	defer c.Close()
	text, err := readFrame(r)
	if err != nil {
		v.t.Fatalf("%s: %s, %v", request, status, err)
	}
	return status + " " + text
}

func (v *vm) wantAnswer(request, want string) {
	v.t.Helper()
	if got := v.ask(request); got != want {
		v.t.Fatalf("%s: %q, want %q", request, got, want)
	}
}

// open opens a stream to a phone and checks that data passes both ways.
func (v *vm) open(request string) (net.Conn, *bufio.Reader) {
	v.t.Helper()
	c, r, status := v.send(request)
	if status != "OKAY" {
		text, _ := readFrame(r)
		v.t.Fatalf("%s: %s %s", request, status, text)
	}
	echo(v.t, c, r)
	return c, r
}

func echo(t *testing.T, c net.Conn, r io.Reader) {
	t.Helper()
	if _, err := io.WriteString(c, "ping"); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, 4)
	if _, err := io.ReadFull(r, got); err != nil || string(got) != "ping" {
		t.Fatalf("echo %q, %v", got, err)
	}
}

func wantEOF(t *testing.T, c net.Conn, r io.Reader) {
	t.Helper()
	if _, err := r.Read(make([]byte, 1)); err == nil {
		t.Fatal("the stream is still open")
	} else if e, ok := err.(net.Error); ok && e.Timeout() {
		t.Fatal("the stream did not end")
	}
	c.Close()
}

func TestOnDemandADBListingDoesNotConnect(t *testing.T) {
	p := newLentPhone(t)
	v := newVM(t, nil, snap(1, lent(p.addr), serial(serialA)))
	v.wantAnswer("host:version", "OKAY 0029")
	v.wantAnswer("host:devices", "OKAY "+p.addr+"\tdevice\n")
	v.wantAnswer("host:devices-l", fmt.Sprintf("OKAY %-22s device\n", p.addr))
	if got := v.ask("host:kill"); !strings.HasPrefix(got, "FAIL ") {
		t.Fatalf("host:kill: %q", got)
	}
	// Tools find the phone, and the serial port, without a connection.
	v.wantEnv(SerialEnv, "")
	v.wantEnv(AddrEnv, p.addr)
	v.wantEnv(SerialAddrEnv, serialA)

	_, r, status := v.send("host:track-devices")
	next := func(want string) {
		t.Helper()
		if got, err := readFrame(r); err != nil || got != want {
			t.Fatalf("track-devices: %q, %v; want %q", got, err, want)
		}
	}
	if status != "OKAY" {
		t.Fatalf("track-devices: %s", status)
	}
	next(p.addr + "\tdevice\n")
	v.write(snap(2))
	next("")
	v.write(snap(3, lent(p.addr)))
	next(p.addr + "\tdevice\n")

	if calls := readCalls(t, v.calls); len(calls) != 0 || p.connections() != 0 {
		t.Fatalf("listing ran adb: %q; %d connections", calls, p.connections())
	}
}

func TestOnDemandADBIdleLeadDoesNotBlockActiveWorker(t *testing.T) {
	p := newLentPhone(t)
	transport := "host:transport:" + p.addr
	lead := newVM(t, nil, snap(1, lent(p.addr)))
	lead.wantAnswer("host:devices", "OKAY "+p.addr+"\tdevice\n")

	worker := newVM(t, nil, snap(1, lent(p.addr)))
	c, r := worker.open(transport)
	if p.connections() != 1 || worker.count("connect") != 1 {
		t.Fatalf("%d connections, calls %q", p.connections(), readCalls(t, worker.calls))
	}
	// The phone is exclusive: the Lead cannot take it from the worker.
	if got := lead.ask(transport); !strings.HasPrefix(got, "FAIL cannot connect to "+p.addr) {
		t.Fatalf("second user: %q", got)
	}
	echo(t, c, r)
	worker.Close()
	wantEOF(t, c, r)
	lead.eventually("the worker releases the phone", func() bool { return p.connections() == 0 })

	next := newVM(t, nil, snap(1, lent(p.addr)))
	c, r = next.open(transport)
	next.write(snap(2))
	wantEOF(t, c, r)
	next.eventually("adb disconnects", func() bool { return next.count("disconnect "+p.addr) == 1 && p.connections() == 0 })
	next.wantAnswer("host:devices", "OKAY ")
	next.wantAnswer(transport, "FAIL device '"+p.addr+"' not found")
	if n := lead.count("disconnect"); n != 1 { // after its failed connect
		t.Fatalf("the Lead ran %d disconnects", n)
	}
}

func TestOnDemandADBBackgroundTaskSurvivesTurnBoundaryAndReleases(t *testing.T) {
	p := newLentPhone(t)
	v := newVM(t, nil, snap(1, lent(p.addr)))
	c, r := v.open("host:transport:" + p.addr)
	v.ReleaseIdle()
	echo(t, c, r)
	time.Sleep(5 * v.o.Poll) // some steps of the watcher change nothing
	echo(t, c, r)
	if n := v.count("disconnect"); n != 0 || p.connections() != 1 {
		t.Fatalf("%d disconnects during the background task", n)
	}
	c.Close()
	v.eventually("adb disconnects", func() bool { return v.count("disconnect "+p.addr) == 1 && p.connections() == 0 })

	// The phone is still listed, and the next use connects it again. Without a
	// stream it stays connected until ReleaseIdle, which then acts at once.
	v.wantAnswer("host:devices", "OKAY "+p.addr+"\tdevice\n")
	c, _ = v.open("host:tport:any")
	c.Close()
	c, _ = v.open("host:transport-usb")
	c.Close()
	v.eventually("the streams end", func() bool {
		v.front.mu.Lock()
		defer v.front.mu.Unlock()
		return v.front.phones[p.addr].streams == 0
	})
	if v.count("connect") != 2 || v.count("disconnect") != 1 {
		t.Fatalf("calls %q", readCalls(t, v.calls))
	}
	v.ReleaseIdle()
	if n := v.count("disconnect"); n != 2 {
		t.Fatalf("%d disconnects after ReleaseIdle, want 2", n)
	}
	if n := v.count("start-server"); n != 1 {
		t.Fatalf("the server started %d times", n)
	}
}

// Of two background tasks on one phone, the last one releases it.
func TestOnDemandADBLastStreamReleases(t *testing.T) {
	p, q := newLentPhone(t), newLentPhone(t)
	v := newVM(t, nil, snap(1, lent(p.addr), lent(q.addr)))
	a, _ := v.open("host:transport:" + p.addr)
	b, r := v.open("host:transport:" + p.addr)
	c, _ := v.open("host:transport:" + q.addr)
	c.Close()
	v.ReleaseIdle()
	v.eventually("the idle phone is released", func() bool { return q.connections() == 0 })
	a.Close()
	time.Sleep(100 * time.Millisecond)
	echo(t, b, r)
	if p.connections() != 1 {
		t.Fatal("released while a stream was open")
	}
	b.Close()
	v.eventually("the phone is released", func() bool { return p.connections() == 0 })
}

func TestOnDemandADBSelection(t *testing.T) {
	p, q := newLentPhone(t), newLentPhone(t)
	v := newVM(t, nil, snap(1))
	v.wantAnswer("host:transport-any", "FAIL no devices/emulators found")
	v.wantAnswer("host:features", "FAIL no devices/emulators found")
	v.wantAnswer("host-serial:"+p.addr+":get-state", "FAIL device '"+p.addr+"' not found")

	v.write(snap(2, lent(p.addr)))
	v.eventually("the phone is lent", func() bool { return v.front.isLent(p.addr) })
	for request, want := range map[string]string{
		"host:features":                             "host-serial:" + p.addr + ":features",
		"host-usb:get-state":                        "host-serial:" + p.addr + ":get-state",
		"host-local:wait-for-local-device":          "host-serial:" + p.addr + ":wait-for-any-device",
		"host-serial:" + p.addr + ":forward:a;b":    "host-serial:" + p.addr + ":forward:a;b",
		"host-transport-id:7:wait-for-any-recovery": "host-transport-id:7:wait-for-any-recovery",
		"host:list-forward":                         "host:list-forward",
	} {
		if strings.HasPrefix(request, "host-transport-id:") {
			c, _ := v.open("host:transport:" + p.addr) // an ID needs a connection
			c.Close()
		}
		v.wantAnswer(request, "OKAY server got "+want)
	}

	v.write(snap(3, lent(p.addr), lent(q.addr)))
	v.eventually("both are lent", func() bool { return len(v.front.lent()) == 2 })
	v.wantAnswer("host:transport-any", "FAIL more than one device/emulator")
	_ = v.o.Setenv(SerialEnv, q.addr)
	if addr, err := v.front.only(); addr != q.addr || err != nil {
		t.Fatalf("selected %q, %v", addr, err)
	}
}

// "adb connect" and "adb disconnect" keep working, for lent phones and others.
func TestOnDemandADBConnectCommands(t *testing.T) {
	p, other := newLentPhone(t), newLentPhone(t)
	v := newVM(t, nil, snap(1, lent(p.addr)))
	v.wantAnswer("host:disconnect:"+p.addr, "FAIL no such device '"+p.addr+"'")
	v.wantAnswer("host:connect:"+p.addr, "OKAY connected to "+p.addr)
	c, r := v.open("host:transport:" + p.addr)
	v.wantAnswer("host:disconnect:"+p.addr, "OKAY disconnected "+p.addr)
	wantEOF(t, c, r)
	v.wantAnswer("host:connect:"+other.addr, "OKAY connected to "+other.addr)
	if got := v.ask("host:devices"); !strings.Contains(got, p.addr+"\t") || !strings.Contains(got, other.addr+"\t") {
		t.Fatalf("devices: %q", got)
	}
	v.ReleaseIdle()
	if other.connections() != 1 || p.connections() != 0 {
		t.Fatalf("connections: other %d, lent %d", other.connections(), p.connections())
	}
	v.wantAnswer("host:disconnect:"+other.addr, "OKAY disconnected "+other.addr)
}

// "adb wait-for-device" waits for a phone to be lent and free.
func TestOnDemandADBWaitForDevice(t *testing.T) {
	p := newLentPhone(t)
	p.setBusy(true)
	v := newVM(t, nil, snap(1))
	answer := make(chan string, 1)
	c, err := net.Dial("tcp", v.ProxyAddr())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_, _ = io.WriteString(c, frame("host:wait-for-any-device"))
	go func() {
		data, _ := io.ReadAll(c)
		answer <- string(data)
	}()
	v.write(snap(2, lent(p.addr)))
	v.eventually("a try", func() bool { return v.count("connect") > 0 })
	select {
	case got := <-answer:
		t.Fatalf("answered %q for a busy phone", got)
	default:
	}
	p.setBusy(false)
	select {
	case got := <-answer:
		if want := "OKAY" + frame("server got host-serial:"+p.addr+":wait-for-any-device"); got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("no answer")
	}
}

// When the internal server dies, the next use starts it again.
func TestOnDemandADBServerLoss(t *testing.T) {
	p := newLentPhone(t)
	v := newVM(t, nil, snap(1, lent(p.addr)))
	c, r := v.open("host:transport:" + p.addr)
	if _, err := v.front.query("host:kill"); err == nil {
		t.Fatal("the server answered")
	}
	wantEOF(t, c, r)
	v.eventually("the connection ends", func() bool { return p.connections() == 0 })
	c, _ = v.open("host:transport:" + p.addr)
	c.Close()
	if n := v.count("start-server"); n != 2 {
		t.Fatalf("the server started %d times", n)
	}
}

func TestOnDemandADBWithoutKey(t *testing.T) {
	p := newLentPhone(t)
	v := newVM(t, nil, snap(1, lent(p.addr)))
	v.removeKey()
	v.wantAnswer("host:transport:"+p.addr, "FAIL the persistent ADB key is not available")
	if calls := readCalls(t, v.calls); len(calls) != 0 {
		t.Fatalf("adb ran without the key: %q", calls)
	}
	v.addKey()
	v.open("host:transport:" + p.addr)
}

// A new lease on the same endpoint is another use of the phone.
func TestOnDemandADBNewLease(t *testing.T) {
	p := newLentPhone(t)
	v := newVM(t, map[string]string{AddrEnv: p.addr}, "") // no snapshot yet
	v.wantEnv(SerialEnv, "")
	v.wantEnv(AddrEnv, p.addr)
	c, r := v.open("host:transport:" + p.addr)
	v.write(snap(1, lent(p.addr)))
	v.eventually("the snapshot is read", func() bool {
		v.front.mu.Lock()
		defer v.front.mu.Unlock()
		return v.front.phones[p.addr].lease != ""
	})
	echo(t, c, r) // the snapshot confirms the phone
	v.write(snap(2, strings.Replace(lent(p.addr), "lease-", "other-", 1)))
	wantEOF(t, c, r)
	v.eventually("the old connection ends", func() bool { return v.count("disconnect") == 1 })
	v.open("host:transport:" + p.addr)
}

// A program keeps the variables of its start, so none may name the port of a
// phone that comes back on another one.
func TestOnDemandADBFollowsPortChangeWithoutAndroidSerial(t *testing.T) {
	// use opens a shell the way adb does without ANDROID_SERIAL.
	use := func(t *testing.T, v *vm, p *lentPhone) {
		t.Helper()
		c, _ := v.open("host:transport-any")
		if p.connections() != 1 || v.count("connect "+p.addr) != 1 {
			t.Fatalf("%d connections to %s, calls %q", p.connections(), p.addr, readCalls(t, v.calls))
		}
		c.Close()
	}
	for _, tc := range []struct {
		name      string
		inherited bool // the container has both variables for port A
		snapshot  bool // there is a snapshot at boot
		serial    string
	}{
		{name: "snapshot", snapshot: true},
		{name: "inherited", inherited: true},
		{name: "inherited with snapshot", inherited: true, snapshot: true},
		{name: "external serial", snapshot: true, serial: "mine"},
		{name: "external serial, inherited address", inherited: true, serial: "mine"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, b := newLentPhone(t), newLentPhone(t)
			vars := map[string]string{}
			if tc.inherited {
				vars[AddrEnv], vars[SerialEnv] = a.addr, a.addr
			}
			if tc.serial != "" {
				vars[SerialEnv] = tc.serial
			}
			first := ""
			if tc.snapshot {
				first = snap(1, lent(a.addr))
			}
			v := newVM(t, vars, first)
			v.wantEnv(SerialEnv, tc.serial)
			v.wantEnv(AddrEnv, a.addr)
			use(t, v, a)

			v.write(snap(2, lent(b.addr)))
			v.eventually("the phone moves", func() bool { return v.front.isLent(b.addr) && !v.front.isLent(a.addr) })
			v.wantEnv(SerialEnv, tc.serial)
			v.wantEnv(AddrEnv, b.addr)
			use(t, v, b)

			v.write(snap(3))
			v.eventually("the phone is taken back", func() bool { return len(v.front.lent()) == 0 })
			v.wantEnv(SerialEnv, tc.serial)
			v.wantEnv(AddrEnv, "")
		})
	}
}

func TestOnDemandADBCloseLeaksNothing(t *testing.T) {
	before := runtime.NumGoroutine()
	p := newLentPhone(t)
	v := newVM(t, nil, snap(1, lent(p.addr)))
	addr := v.ProxyAddr()
	c, r := v.open("host:transport:" + p.addr)
	tc, tr, _ := v.send("host:track-devices")
	if _, err := readFrame(tr); err != nil {
		t.Fatal(err)
	}
	idle, err := net.Dial("tcp", addr) // sends no request
	if err != nil {
		t.Fatal(err)
	}
	defer idle.Close()
	v.Close()
	v.Close()
	v.ReleaseIdle()
	wantEOF(t, c, r)
	for {
		if _, err := readFrame(tr); err != nil {
			break
		}
	}
	tc.Close()
	if c, err := net.Dial("tcp", addr); err == nil {
		c.Close()
		t.Fatal("the proxy still listens")
	}
	if calls := readCalls(t, v.calls); !slices.Equal(calls[len(calls)-2:], []string{"disconnect " + p.addr, "kill-server"}) {
		t.Fatalf("calls %q", calls)
	}
	v.eventually("goroutines end", func() bool { return runtime.NumGoroutine() <= before+1 }) // the phone's listener
}

// The real adb, as client and as internal server, works through the proxy.
func TestOnDemandRealADB(t *testing.T) {
	bin, err := exec.LookPath("adb")
	if err != nil {
		t.Skip("adb is not installed")
	}
	l := newLab(t, nil)
	l.o.ADB, l.o.Server, l.o.OnDemand, l.o.ServerPort = bin, nil, true, -1
	gen := l.o
	gen.defaults()
	gen.ADBHome = t.TempDir()
	for _, f := range []string{l.o.KeyFile, l.o.KeyFile + ".pub"} {
		remove(t, f)
	}
	if out, err := runADB(context.Background(), gen, "keygen", l.o.KeyFile); err != nil {
		t.Fatalf("adb keygen: %v: %s", err, out)
	}
	pemKey, err := os.ReadFile(l.o.KeyFile)
	if err != nil {
		t.Fatal(err)
	}
	p := newPhone(t, pemKey)
	l.write(snap(1, lent(p.addr)))
	c := StartController(context.Background(), l.o)
	t.Cleanup(c.Close)
	_, port, _ := net.SplitHostPort(c.ProxyAddr())
	tool := gen
	tool.OnDemand = false
	if _, err := fmt.Sscan(port, &tool.ServerPort); err != nil {
		t.Fatal(err)
	}
	adb := func(want string, args ...string) {
		t.Helper()
		out, err := runADB(context.Background(), tool, args...)
		if err != nil || !strings.Contains(out, want) {
			t.Fatalf("adb %q: %q, %v; want %q; logs %q", args, out, err, want, l.logs)
		}
	}
	adb("", "start-server")
	adb(p.addr+" device", "devices")
	adb(p.addr+" device", "devices", "-l")
	if p.connections() != 0 {
		t.Fatal("listing connected the phone")
	}
	adb(shellReply, "shell", "true")
	adb(shellReply, "-s", p.addr, "shell", "true")
	adb(shellReply, "-d", "shell", "true")
	adb("", "wait-for-device")
	adb("device", "get-state")
	adb("model:test", "devices", "-l")
	if n := p.connections(); n != 1 {
		t.Fatalf("%d connections", n)
	}
	c.ReleaseIdle()
	l.eventually("the phone is released", func() bool { return p.connections() == 0 })
	adb(p.addr+" device", "devices")
	adb(shellReply, "shell", "true")
	if out, err := runADB(context.Background(), tool, "kill-server"); err == nil {
		t.Fatalf("a tool stopped the proxy: %q", out)
	}
	adb(shellReply, "shell", "true")
}
