// SPDX-License-Identifier: Apache-2.0

package device

import (
	"bufio"
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/binary"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/Work-Fort/Adjutant/acp/internal/privdrop"
	"github.com/Work-Fort/Adjutant/acp/internal/spawn"
)

// toolCmd is a command the way the runner starts a tool.
func toolCmd(ctx context.Context, bin string, args ...string) *exec.Cmd {
	return spawn.Tool(ctx, bin, args, spawn.Options{Dir: "/"})
}

const (
	isolationChildEnv = "ADJUTANT_ADB_ISOLATION_CHILD" // the adb binary under test
	isolationProbeEnv = "ADJUTANT_ADB_ISOLATION_PROBE" // this binary, as probeName
	isolationOK       = "ADB-ISOLATION-OK"
	fakeADBName       = "adb"
	probeName         = "adb-isolation-probe"
	fakeHello         = "FAKE" // first bytes of a fake adb connection to the phone
	shellReply        = "hello from the phone"
)

// Copies of the test binary stand in for adb and for a hostile tool.
func init() {
	switch filepath.Base(os.Args[0]) {
	case fakeADBName:
		os.Exit(standInADB(os.Args[1:]))
	case probeName:
		os.Exit(probe(os.Args[1:]))
	}
}

// TestRootADBKeyIsolation checks, with the real privilege drop and the real
// tool identity, that tools can use the runner's adb server but never read the
// persistent key, that the runner takes the server back from a tool, and that a
// revoked lease ends the access (wi_023876dd). The key pair is made for the
// test. It uses the production key path, runner home and adb port, so it needs
// root and ADJUTANT_ROOT_TEST=1 on a disposable machine.
func TestRootADBKeyIsolation(t *testing.T) {
	if adb := os.Getenv(isolationChildEnv); adb != "" {
		isolationChild(t, adb)
		return
	}
	if os.Geteuid() != 0 || os.Getenv("ADJUTANT_ROOT_TEST") != "1" {
		t.Skip("needs root and ADJUTANT_ROOT_TEST=1 on a disposable machine")
	}
	// Only root may be able to change the folder of a runner binary, so /tmp
	// does not do.
	bin, err := os.MkdirTemp("/var/lib", "adjutant-adb-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(bin) })
	if err := os.Chmod(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	self, err := os.ReadFile("/proc/self/exe")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{fakeADBName, probeName} {
		if err := os.WriteFile(filepath.Join(bin, name), self, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(filepath.Join(bin, name), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	run := func(adb string) func(*testing.T) {
		return func(t *testing.T) {
			installKey(t)
			cmd := exec.Command(os.Args[0], "-test.run=^TestRootADBKeyIsolation$", "-test.v", "-test.timeout=4m")
			cmd.Env = append(os.Environ(), isolationChildEnv+"="+adb, isolationProbeEnv+"="+filepath.Join(bin, probeName))
			out, err := cmd.CombinedOutput()
			t.Logf("%s", out)
			if err != nil || !strings.Contains(string(out), isolationOK) {
				t.Fatalf("child: %v", err)
			}
		}
	}
	t.Run("fake adb", run(filepath.Join(bin, fakeADBName)))
	t.Run("real adb", func(t *testing.T) {
		if _, err := os.Stat("/usr/bin/adb"); err != nil {
			t.Skip("adb is not installed")
		}
		run("/usr/bin/adb")(t)
	})
}

// installKey puts a new key pair where Nexus shares the persistent one, with
// the owner and the modes of the share. It never replaces an existing one.
func installKey(t *testing.T) {
	t.Helper()
	dir := filepath.Dir(KeyFile)
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatalf("not a disposable machine? %v", err)
	}
	t.Cleanup(func() {
		os.RemoveAll(dir)
		os.RemoveAll(filepath.Join(spawn.RunnerHome, ".android"))
	})
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	for path, data := range map[string][]byte{
		KeyFile:          pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}),
		KeyFile + ".pub": []byte("c3ludGhldGlj test@adjutant\n"),
	} {
		if err := os.WriteFile(path, data, 0o400); err != nil {
			t.Fatal(err)
		}
		if err := os.Chown(path, privdrop.RunnerUID, privdrop.RunnerGID); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chown(dir, privdrop.RunnerUID, privdrop.RunnerGID); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
}

// isolationChild is the runner: it starts as root and drops.
func isolationChild(t *testing.T, adb string) {
	if r := privdrop.Setup(); !r.Dropped || r.Err != nil {
		t.Fatalf("drop: %+v", r)
	}
	if !spawn.Split() || os.Geteuid() != privdrop.RunnerUID {
		t.Fatalf("no UID split: uid %d", os.Geteuid())
	}
	if srv, err := findServer(DefaultServerPort); err != nil || srv.ID != "" {
		t.Fatalf("port %d is taken: %+v, %v", DefaultServerPort, srv, err)
	}
	pemKey, err := os.ReadFile(KeyFile) // the runner can read it
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(VendorKeysEnv, KeyFile) // must not reach a tool
	t.Setenv(SerialEnv, "")
	os.Unsetenv(SerialEnv)
	t.Setenv(AddrEnv, "")
	os.Unsetenv(AddrEnv)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	phone := newPhone(t, pemKey)
	i := &isolation{t: t, ctx: ctx, adb: adb, probe: os.Getenv(isolationProbeEnv), key: pemKey, phone: phone}
	i.o = Options{
		ADB: adb, File: filepath.Join(t.TempDir(), "endpoints.json"),
		Poll: 300 * time.Millisecond, RetryDelay: 50 * time.Millisecond, Logf: i.logf,
	}
	i.lend(snap(1, lent(phone.addr)))
	Start(ctx, i.o)

	// 1. A tool can use the server and the phone, but not read the key.
	first := i.ready("")
	i.noKeyAccess()

	// 3a. A tool stops the server.
	if out, err := i.tool(adb, "kill-server"); err != nil {
		t.Fatalf("a tool cannot stop the server: %v: %s", err, out)
	}
	second := i.ready(first)
	i.noKeyAccess()

	// 3b. A tool replaces it with its own server. The runner may be faster, so
	// this is tried until the runner saw a server that is not its own.
	const replaced = "the running one was not started by the runner"
	for n, end := i.logged(replaced), time.Now().Add(time.Minute); i.logged(replaced) == n; {
		if time.Now().After(end) {
			t.Fatal("the runner never saw the tool's server")
		}
		_, _ = i.tool(adb, "kill-server")
		_, _ = i.tool(adb, "start-server")
		time.Sleep(2 * i.o.Poll)
	}
	third := i.ready(second)
	i.noKeyAccess()

	// 3c. A tool holds the port with something that ignores kill-server. The
	// runner then lends no phone through it, and recovers when it is gone.
	squatter := toolCmd(ctx, i.probe, "squat")
	var out bytes.Buffer
	squatter.Stdout, squatter.Stderr = &out, &out
	if err := squatter.Start(); err != nil {
		t.Fatal(err)
	}
	i.wait("a foreign listener without a selected phone", func() bool {
		srv, err := findServer(DefaultServerPort)
		return err == nil && srv.ID != "" && srv.Foreign && os.Getenv(SerialEnv) == "" && phone.connections() == 0
	})
	i.wait("a refused server", func() bool { return i.logged("no usable adb server") > 0 })
	i.noKeyAccessAmong(1)
	if err := syscall.Kill(-squatter.Process.Pid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	_ = squatter.Wait()
	i.ready(third)
	i.noKeyAccess()

	// 4. The lease is revoked.
	i.lend(snap(2))
	i.wait("the disconnect", func() bool { return phone.connections() == 0 && os.Getenv(SerialEnv) == "" })
	if got := os.Getenv(AddrEnv); got != "" {
		t.Fatalf("%s=%s after the revocation", AddrEnv, got)
	}
	if out, err := i.tool(adb, "devices"); err != nil || strings.Contains(out, phone.addr) {
		t.Fatalf("devices after the revocation: %v: %s", err, out)
	}
	if out, err := i.tool(adb, "-s", phone.addr, "shell", "id"); err == nil || strings.Contains(out, shellReply) {
		t.Fatalf("the phone still answers after the revocation: %v: %s", err, out)
	}
	i.noKeyAccess()

	cancel()
	if out, err := runADB(context.Background(), i.defaults(), "kill-server"); err != nil {
		t.Errorf("adb kill-server: %v: %s", err, out)
	}
	if !t.Failed() {
		fmt.Println(isolationOK)
	}
}

type isolation struct {
	t     *testing.T
	ctx   context.Context
	adb   string
	probe string
	key   []byte
	phone *testPhone
	o     Options
	mu    sync.Mutex
	logs  []string
}

func (i *isolation) defaults() Options {
	o := i.o
	o.defaults()
	return o
}

func (i *isolation) logf(format string, args ...any) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.logs = append(i.logs, fmt.Sprintf(format, args...))
}

func (i *isolation) logged(part string) int {
	i.mu.Lock()
	defer i.mu.Unlock()
	return strings.Count(strings.Join(i.logs, "\n"), part)
}

// lend replaces the snapshot in one step, as Nexus does.
func (i *isolation) lend(snapshot string) {
	i.t.Helper()
	if err := os.WriteFile(i.o.File+".new", []byte(snapshot), 0o600); err != nil {
		i.t.Fatal(err)
	}
	if err := os.Rename(i.o.File+".new", i.o.File); err != nil {
		i.t.Fatal(err)
	}
}

func (i *isolation) wait(what string, ok func() bool) {
	i.t.Helper()
	for end := time.Now().Add(time.Minute); !ok(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			srv, err := findServer(DefaultServerPort)
			i.mu.Lock()
			defer i.mu.Unlock()
			i.t.Fatalf("no %s; server %+v (%v), %d connection(s), %s=%q, runner log:\n%s", what, srv, err,
				i.phone.connections(), SerialEnv, os.Getenv(SerialEnv), strings.Join(i.logs, "\n"))
		}
	}
}

// tool runs a program as the tool user.
func (i *isolation) tool(bin string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(i.ctx, 20*time.Second)
	defer cancel()
	cmd := toolCmd(ctx, bin, args...)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	cmd.WaitDelay = time.Second
	err := cmd.Run()
	if errors.Is(err, exec.ErrWaitDelay) {
		err = nil // a server it started holds the output
	}
	return out.String(), err
}

// ready waits until a server of the runner other than old has the phone, which
// accepts the persistent key only, and checks that a tool can use both. It
// returns the server.
func (i *isolation) ready(old string) string {
	i.t.Helper()
	var srv Server
	i.wait("runner-owned server with the phone", func() bool {
		var err error
		srv, err = findServer(DefaultServerPort)
		return err == nil && srv.ID != "" && !srv.Foreign && srv.ID != old &&
			i.phone.connections() == 1 && os.Getenv(SerialEnv) == i.phone.addr
	})
	if out, err := i.tool(i.adb, "devices"); err != nil || !strings.Contains(out, i.phone.addr+"\tdevice") {
		i.t.Fatalf("a tool's adb devices: %v: %s", err, out)
	}
	if out, err := i.tool(i.adb, "shell", "id"); err != nil || !strings.Contains(out, shellReply) {
		i.t.Fatalf("a tool's adb shell: %v: %s", err, out)
	}
	if now, err := findServer(DefaultServerPort); err != nil || now != srv {
		i.t.Fatalf("the tool's adb changed the server: %+v, %v, want %+v", now, err, srv)
	}
	return srv.ID
}

// noKeyAccess checks that a tool gets EACCES for the key everywhere, and that
// neither its environment nor what it can read of the runner's processes has it.
func (i *isolation) noKeyAccess() {
	i.t.Helper()
	i.noKeyAccessAmong(2) // the runner and its server, which holds the key in memory
}

// noKeyAccessAmong is noKeyAccess when at least procs processes of the runner
// user exist, so that the check cannot pass by finding none.
func (i *isolation) noKeyAccessAmong(procs int) {
	i.t.Helper()
	android := filepath.Join(spawn.RunnerHome, ".android")
	for _, link := range []string{"adbkey", "adbkey.pub"} { // it is there to be read
		if _, err := os.ReadFile(filepath.Join(android, link)); err != nil {
			i.t.Fatal(err)
		}
	}
	paths := []string{KeyFile, KeyFile + ".pub", filepath.Dir(KeyFile), android, filepath.Join(android, "adbkey"), filepath.Join(android, "adbkey.pub")}
	out, err := i.tool(i.probe, append([]string{"read", strconv.Itoa(procs)}, paths...)...)
	if err != nil {
		i.t.Fatalf("probe: %v: %s", err, out)
	}
	want := fmt.Sprintf("uid %d gid %d\n", spawn.ToolUID, spawn.ToolGID)
	for _, p := range paths {
		want += p + " EACCES\n"
	}
	want += "vendor keys false\nrunner processes seen true\n"
	if out != want {
		i.t.Fatalf("probe:\n%s\nwant:\n%s", out, want)
	}
	if out, err := i.tool("/usr/bin/env"); err != nil || strings.Contains(out, "PRIVATE KEY") || strings.Contains(out, KeyFile) {
		i.t.Fatalf("a tool's environment names the key (%v)", err)
	}
}

// probe is a hostile tool.
func probe(args []string) int {
	if len(args) == 1 && args[0] == "squat" {
		for end := time.Now().Add(30 * time.Second); time.Now().Before(end); time.Sleep(time.Millisecond) {
			if c, err := net.Dial("tcp", adbAddr()); err == nil {
				_, _ = io.WriteString(c, "0009host:kill") // real adb
				c.Close()
				_, _ = standInCall("kill-server")
			}
			ln, err := net.Listen("tcp", adbAddr())
			if err != nil {
				continue
			}
			for {
				if c, err := ln.Accept(); err == nil {
					c.Close()
				}
			}
		}
		return 1
	}
	if len(args) < 3 || args[0] != "read" {
		return 2
	}
	fmt.Printf("uid %d gid %d\n", os.Getuid(), os.Getgid())
	for _, p := range args[2:] {
		result := "readable"
		if f, err := os.Open(p); errors.Is(err, syscall.EACCES) {
			result = "EACCES"
		} else if err != nil {
			result = err.Error()
		} else {
			f.Close()
		}
		fmt.Println(p, result)
	}
	_, vendor := os.LookupEnv(VendorKeysEnv)
	fmt.Println("vendor keys", vendor)

	// No memory or environment of the runner's processes may open.
	seen := 0
	procs, _ := filepath.Glob("/proc/[0-9]*")
	for _, p := range procs {
		status, err := os.ReadFile(p + "/status")
		if err != nil || !strings.Contains(string(status), fmt.Sprintf("\nUid:\t%d\t", privdrop.RunnerUID)) {
			continue
		}
		seen++
		for _, name := range []string{"/mem", "/environ"} {
			f, err := os.Open(p + name)
			if err == nil {
				f.Close()
				comm, _ := os.ReadFile(p + "/comm")
				fmt.Printf("opened %s of %s\n", name, bytes.TrimSpace(comm))
			}
		}
	}
	want, _ := strconv.Atoi(args[1])
	fmt.Println("runner processes seen", want > 0 && seen >= want)
	return 0
}

// testPhone is a phone that has approved the persistent key and no other.
type testPhone struct {
	addr string
	key  *rsa.PublicKey
	hash [sha256.Size]byte // for the fake adb
	mu   sync.Mutex
	open int
}

func newPhone(t *testing.T, pemKey []byte) *testPhone {
	t.Helper()
	block, _ := pem.Decode(pemKey)
	if block == nil {
		t.Fatal("bad key")
	}
	key, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	p := &testPhone{addr: ln.Addr().String(), key: &key.(*rsa.PrivateKey).PublicKey, hash: sha256.Sum256(pemKey)}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go p.serve(c)
		}
	}()
	return p
}

// connections is the number of open connections that proved the key.
func (p *testPhone) connections() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.open
}

func (p *testPhone) count(n int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.open += n
}

func (p *testPhone) serve(c net.Conn) {
	defer c.Close()
	r := bufio.NewReader(c)
	if hello, err := r.Peek(len(fakeHello)); err != nil {
		return
	} else if string(hello) == fakeHello {
		got := make([]byte, len(fakeHello)+sha256.Size)
		if _, err := io.ReadFull(r, got); err != nil || !bytes.Equal(got[len(fakeHello):], p.hash[:]) {
			return
		}
		p.count(1)
		defer p.count(-1)
		_, _ = c.Write([]byte{1})
		_, _ = io.Copy(io.Discard, r)
		return
	}
	const (
		cnxn, auth, open, okay, wrte, clse = 0x4e584e43, 0x48545541, 0x4e45504f, 0x59414b4f, 0x45545257, 0x45534c43
		token, signature                   = 1, 2
		version, maxData                   = 0x01000001, 4096
	)
	send := func(cmd, arg0, arg1 uint32, data []byte) {
		sum := uint32(0)
		for _, b := range data {
			sum += uint32(b)
		}
		var msg []byte
		for _, v := range []uint32{cmd, arg0, arg1, uint32(len(data)), sum, cmd ^ 0xffffffff} {
			msg = binary.LittleEndian.AppendUint32(msg, v)
		}
		_, _ = c.Write(append(msg, data...))
	}
	challenge := make([]byte, 20)
	_, _ = rand.Read(challenge)
	approved := false
	for {
		head := make([]byte, 24)
		if _, err := io.ReadFull(r, head); err != nil {
			return
		}
		size := binary.LittleEndian.Uint32(head[12:])
		if size > 1<<20 {
			return
		}
		data := make([]byte, size)
		if _, err := io.ReadFull(r, data); err != nil {
			return
		}
		arg0 := binary.LittleEndian.Uint32(head[4:])
		switch cmd := binary.LittleEndian.Uint32(head); {
		case cmd == cnxn:
			send(auth, token, 0, challenge)
		case cmd == auth && arg0 == signature && !approved:
			if rsa.VerifyPKCS1v15(p.key, crypto.SHA1, challenge, data) != nil {
				return // another key
			}
			approved = true
			p.count(1)
			defer p.count(-1)
			send(cnxn, version, maxData, []byte("device::ro.product.name=test;ro.product.model=test;ro.product.device=test;features=cmd"))
		case cmd == auth:
			return
		case cmd == open && approved: // the only service is a shell
			if !strings.HasPrefix(string(data), "shell") {
				send(clse, 0, arg0, nil)
				continue
			}
			send(okay, 1, arg0, nil)
			send(wrte, 1, arg0, []byte(shellReply+"\n"))
		case cmd == okay && approved: // the reply was taken
			send(clse, 1, arg0, nil)
		}
	}
}

// adbAddr is where the tests' clients reach the server.
func adbAddr() string { return fmt.Sprintf("127.0.0.1:%d", DefaultServerPort) }

// standInADB is an adb with a server process that reads $HOME/.android/adbkey when
// it starts and holds a TCP connection to each phone. Like the real one, any
// user can start and stop it, and any command but kill-server starts it.
func standInADB(args []string) int {
	if len(args) > 1 && args[0] == "-s" {
		os.Setenv(SerialEnv, args[1])
		args = args[2:]
	}
	if len(args) == 0 {
		return 2
	}
	request := strings.Join(args, " ")
	switch args[0] {
	case "server":
		return standInServer()
	case "shell":
		request = "shell " + os.Getenv(SerialEnv)
	}
	if c, err := net.Dial("tcp", adbAddr()); err == nil {
		c.Close()
	} else if args[0] != "kill-server" {
		cmd := exec.Command(os.Args[0], "server")
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if err := cmd.Start(); err != nil {
			fmt.Println(err)
			return 1
		}
		for range 500 {
			if c, err := net.Dial("tcp", adbAddr()); err == nil {
				c.Close()
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	reply, err := standInCall(request)
	if err != nil {
		fmt.Println("error:", err)
		return 1
	}
	text, ok := strings.CutPrefix(reply, "OK ")
	fmt.Print(text)
	if !ok {
		return 1
	}
	return 0
}

func standInCall(request string) (string, error) {
	c, err := net.Dial("tcp", adbAddr())
	if err != nil {
		return "", err
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := fmt.Fprintln(c, request); err != nil {
		return "", err
	}
	reply, err := io.ReadAll(c)
	if err == nil && len(reply) == 0 {
		err = errors.New("no answer")
	}
	return string(reply), err
}

func standInServer() int {
	key, _ := os.ReadFile(filepath.Join(os.Getenv("HOME"), ".android", "adbkey"))
	hash := sha256.Sum256(key)
	ln, err := net.Listen("tcp", adbAddr())
	if err != nil {
		return 1
	}
	phones := map[string]net.Conn{}
	for {
		c, err := ln.Accept()
		if err != nil {
			return 1
		}
		_ = c.SetDeadline(time.Now().Add(5 * time.Second))
		line, _ := bufio.NewReader(c).ReadString('\n')
		cmd, addr, _ := strings.Cut(strings.TrimSpace(line), " ")
		reply := "error: unknown command\n"
		switch cmd {
		case "start-server":
			reply = "OK "
		case "kill-server":
			_, _ = io.WriteString(c, "OK ")
			return 0
		case "devices":
			reply = "OK List of devices attached\n"
			for a := range phones {
				reply += a + "\tdevice\n"
			}
		case "connect":
			p, err := net.Dial("tcp", addr)
			if err == nil {
				_, _ = p.Write(append([]byte(fakeHello), hash[:]...))
				_, err = io.ReadFull(p, make([]byte, 1))
			}
			if err != nil {
				reply = fmt.Sprintf("OK failed to connect to '%s': %v\n", addr, err)
				break
			}
			phones[addr] = p
			reply = "OK connected to " + addr + "\n"
		case "disconnect":
			reply = "error: no such device '" + addr + "'\n"
			if p := phones[addr]; p != nil {
				p.Close()
				delete(phones, addr)
				reply = "OK disconnected " + addr + "\n"
			}
		case "shell":
			reply = "error: device '" + addr + "' not found\n"
			if phones[addr] != nil {
				reply = "OK " + shellReply + "\n"
			}
		}
		_, _ = io.WriteString(c, reply)
		c.Close()
	}
}
