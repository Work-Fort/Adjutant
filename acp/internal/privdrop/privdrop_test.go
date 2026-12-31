// SPDX-License-Identifier: Apache-2.0

package privdrop

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"kernel.org/pub/linux/libs/security/libcap/cap"
)

const goodStatus = `Name:	adjutant
State:	S (sleeping)
Uid:	999	999	999	999
Gid:	999	999	999	999
Groups:	
CapInh:	0000000000000000
CapPrm:	00000000000000e0
CapEff:	00000000000000e0
CapBnd:	00000000000000e0
CapAmb:	0000000000000000
NoNewPrivs:	1
`

func TestKeptMask(t *testing.T) {
	var m uint64
	for _, v := range Kept {
		m |= 1 << uint(v)
	}
	if m != KeptMask || KeptMask != 0xe0 {
		t.Fatalf("mask %x, KeptMask %x", m, KeptMask)
	}
}

func TestParseStatusGood(t *testing.T) {
	st, err := ParseStatus(strings.NewReader(goodStatus))
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Check(999, 999); err != nil {
		t.Fatal(err)
	}
}

func TestCheckRejects(t *testing.T) {
	cases := map[string][2]string{
		"root uid":       {"Uid:	999	999	999	999", "Uid:	999	0	999	999"},
		"saved gid":      {"Gid:	999	999	999	999", "Gid:	999	999	0	999"},
		"groups":         {"Groups:	", "Groups:	1000"},
		"extra eff":      {"CapEff:	00000000000000e0", "CapEff:	00000000000001e0"},
		"missing prm":    {"CapPrm:	00000000000000e0", "CapPrm:	0000000000000060"},
		"wide bound":     {"CapBnd:	00000000000000e0", "CapBnd:	000001ffffffffff"},
		"ambient":        {"CapAmb:	0000000000000000", "CapAmb:	0000000000000080"},
		"inheritable":    {"CapInh:	0000000000000000", "CapInh:	0000000000000020"},
		"no new privs 0": {"NoNewPrivs:	1", "NoNewPrivs:	0"},
	}
	for name, c := range cases {
		st, err := ParseStatus(strings.NewReader(strings.Replace(goodStatus, c[0], c[1], 1)))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if st.Check(999, 999) == nil {
			t.Errorf("%s: check passed", name)
		}
	}
}

func TestParseStatusFailsClosed(t *testing.T) {
	for _, field := range requiredFields {
		var lines []string
		for _, l := range strings.Split(goodStatus, "\n") {
			if !strings.HasPrefix(l, field+":") {
				lines = append(lines, l)
			}
		}
		if _, err := ParseStatus(strings.NewReader(strings.Join(lines, "\n"))); err == nil {
			t.Errorf("missing %s parsed", field)
		}
	}
	for _, bad := range []string{"Uid:	999	999", "CapEff:	zz", "NoNewPrivs:	x", "Groups:	a"} {
		key := strings.SplitN(bad, ":", 2)[0]
		var lines []string
		for _, l := range strings.Split(goodStatus, "\n") {
			if strings.HasPrefix(l, key+":") {
				l = bad
			}
			lines = append(lines, l)
		}
		if _, err := ParseStatus(strings.NewReader(strings.Join(lines, "\n"))); err == nil {
			t.Errorf("%q parsed", bad)
		}
	}
}

func writeTask(t *testing.T, dir, tid, status string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, tid), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, tid, "status"), []byte(status), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestSelfCheckEveryThread(t *testing.T) {
	dir := t.TempDir()
	writeTask(t, dir, "10", goodStatus)
	writeTask(t, dir, "11", goodStatus)
	if err := SelfCheck(dir, 999, 999); err != nil {
		t.Fatal(err)
	}
	writeTask(t, dir, "12", strings.Replace(goodStatus, "Uid:	999	999	999	999", "Uid:	0	0	0	0", 1))
	if err := SelfCheck(dir, 999, 999); err == nil || !strings.Contains(err.Error(), "thread 12") {
		t.Fatalf("err %v", err)
	}
	if err := SelfCheck(t.TempDir(), 999, 999); err == nil {
		t.Fatal("empty task dir passed")
	}
	if err := SelfCheck(filepath.Join(dir, "nope"), 999, 999); err == nil {
		t.Fatal("missing task dir passed")
	}
}

func TestSelfCheckFailsUnprivileged(t *testing.T) {
	// The test process has not dropped: its own threads must fail.
	if err := SelfCheck("/proc/self/task", RunnerUID, RunnerGID); err == nil {
		t.Fatal("self-check passed without a drop")
	}
}

func TestReadCapabilityFailsClosed(t *testing.T) {
	dir := t.TempDir()
	if _, ok := ReadCapability(filepath.Join(dir, "missing")); ok {
		t.Fatal("missing file accepted")
	}
	f := filepath.Join(dir, "cap")
	if err := os.WriteFile(f, []byte("secret"), 0o400); err != nil {
		t.Fatal(err)
	}
	if os.Getuid() != RunnerUID {
		if _, ok := ReadCapability(f); ok {
			t.Fatal("file with the wrong owner accepted")
		}
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(f, link); err != nil {
		t.Fatal(err)
	}
	if _, ok := ReadCapability(link); ok {
		t.Fatal("symlink accepted")
	}
	if _, ok := ReadCapability(dir); ok {
		t.Fatal("directory accepted")
	}
}

func TestCapabilityStatOK(t *testing.T) {
	good := syscall.Stat_t{Mode: syscall.S_IFREG | 0o400, Uid: 999, Gid: 999}
	if !capabilityStatOK(good) {
		t.Fatal("good stat refused")
	}
	for name, mut := range map[string]func(*syscall.Stat_t){
		"mode 0440": func(s *syscall.Stat_t) { s.Mode = syscall.S_IFREG | 0o440 },
		"mode 0600": func(s *syscall.Stat_t) { s.Mode = syscall.S_IFREG | 0o600 },
		"setuid":    func(s *syscall.Stat_t) { s.Mode = syscall.S_IFREG | 0o4400 },
		"owner":     func(s *syscall.Stat_t) { s.Uid = 1000 },
		"root":      func(s *syscall.Stat_t) { s.Uid = 0 },
		"group":     func(s *syscall.Stat_t) { s.Gid = 1000 },
		"fifo":      func(s *syscall.Stat_t) { s.Mode = syscall.S_IFIFO | 0o400 },
	} {
		s := good
		mut(&s)
		if capabilityStatOK(s) {
			t.Errorf("%s accepted", name)
		}
	}
}

func TestPrepareHomeRefusesSymlink(t *testing.T) {
	dir := t.TempDir()
	home := filepath.Join(dir, "home")
	if err := os.Symlink(t.TempDir(), home); err != nil {
		t.Fatal(err)
	}
	if err := PrepareHome(home, os.Getuid(), os.Getgid()); err == nil {
		t.Fatal("symlinked home accepted")
	}
}

func TestPrepareHome(t *testing.T) {
	home := filepath.Join(t.TempDir(), "adjutant")
	if err := PrepareHome(home, os.Getuid(), os.Getgid()); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{home, filepath.Join(home, "tmp"), filepath.Join(home, "state")} {
		info, err := os.Lstat(d)
		if err != nil || !info.IsDir() || info.Mode().Perm() != 0o700 {
			t.Fatalf("%s: %v %v", d, info, err)
		}
	}
}

func TestPrepareHomeFixesExistingState(t *testing.T) {
	home := filepath.Join(t.TempDir(), "adjutant")
	state := filepath.Join(home, "state")
	if err := os.MkdirAll(state, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "cron.json"), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := PrepareHome(home, os.Getuid(), os.Getgid()); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Lstat(state); err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("state: %v %v", info, err)
	}
	if info, err := os.Lstat(filepath.Join(state, "cron.json")); err != nil || info.Mode().Perm() != 0o644 {
		t.Fatalf("state contents changed: %v %v", info, err)
	}
}

func TestPrepareHomeRefusesSymlinkedState(t *testing.T) {
	home := filepath.Join(t.TempDir(), "adjutant")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(t.TempDir(), filepath.Join(home, "state")); err != nil {
		t.Fatal(err)
	}
	if err := PrepareHome(home, os.Getuid(), os.Getgid()); err == nil {
		t.Fatal("symlinked state accepted")
	}
}

func TestKeepRules(t *testing.T) {
	keep := map[string]string{
		"cron.json":            `{"schedules":[]}`,
		"sharkfin-watch.state": "12345\n",
		"hold.json":            `{"held":false}`,
	}
	for _, data := range []string{"12345", "12345\nlast_reaction_id=9\n", "12345\r\nlast_reaction_id=9\r\n"} {
		if !Keep("sharkfin-watch.state", []byte(data)) {
			t.Errorf("sharkfin-watch.state=%q discarded", data)
		}
	}
	for _, data := range []string{"", "12345\nlast_reaction_id=", "12345\nlast_reaction_id=x", "12345\nother=9", "12345\nlast_reaction_id=9\nextra", "12345\n\nlast_reaction_id=9"} {
		if Keep("sharkfin-watch.state", []byte(data)) {
			t.Errorf("sharkfin-watch.state=%q kept", data)
		}
	}
	for name, data := range keep {
		if !Keep(name, []byte(data)) {
			t.Errorf("%s discarded", name)
		}
	}
	discard := map[string]string{
		"trace-queue.json":      `[]`,
		"handoff-resume.json":   `{}`,
		"drain.json":            `{}`,
		"wrapup.json":           `{}`,
		"accounts.json":         `{}`,
		"access-token":          "tok",
		"api-key":               "k",
		"sign-in.json":          `{}`,
		"unknown":               "x",
		"cron.json":             `not json`,
		"sharkfin-watch.state":  "1; rm -rf /",
		"pending-messages.json": "null",
	}
	for name, data := range discard {
		if Keep(name, []byte(data)) {
			t.Errorf("%s=%q kept", name, data)
		}
	}
	if Keep("cron.json", []byte(`"`+strings.Repeat("a", MaxMigrateBytes)+`"`)) {
		t.Error("oversized file kept")
	}
}

func TestMigrate(t *testing.T) {
	old := map[string]string{
		"cron.json":           `{"schedules":[{"id":"a"}]}`,
		"retry-messages.json": `broken`,
		"handoff-resume.json": `{}`,
		"access-token":        "secret",
	}
	var asked []string
	read := func(name string, max int64) ([]byte, error) {
		asked = append(asked, name)
		if max != MaxMigrateBytes {
			t.Errorf("max %d", max)
		}
		if v, ok := old[name]; ok {
			return []byte(v), nil
		}
		return nil, errors.New("no such file")
	}
	dst := t.TempDir()
	if err := os.WriteFile(filepath.Join(dst, "hold.json"), []byte(`{"new":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	kept, err := Migrate(read, dst)
	if err != nil {
		t.Fatal(err)
	}
	if len(kept) != 1 || kept[0] != "cron.json" {
		t.Fatalf("kept %v", kept)
	}
	for _, n := range asked {
		if n == "handoff-resume.json" || n == "access-token" || n == "hold.json" {
			t.Errorf("read %s", n)
		}
	}
	if b, _ := os.ReadFile(filepath.Join(dst, "hold.json")); string(b) != `{"new":true}` {
		t.Errorf("existing file overwritten: %s", b)
	}
	if _, err := os.Stat(filepath.Join(dst, "retry-messages.json")); err == nil {
		t.Error("invalid file migrated")
	}
}

func TestMigrateOnce(t *testing.T) {
	transient := []string{"pending-messages.json", "pending-steers.json", "retry-messages.json", "hold.json"}
	full := map[string]string{"cron.json": `{"schedules":[]}`, "sharkfin-watch.state": "10\n"}
	for _, name := range transient {
		full[name] = `{"old":true}`
	}
	reads := 0
	reader := func(old map[string]string) func(string, int64) ([]byte, error) {
		return func(name string, _ int64) ([]byte, error) {
			reads++
			if v, ok := old[name]; ok {
				return []byte(v), nil
			}
			return nil, os.ErrNotExist
		}
	}
	once := func(t *testing.T, old map[string]string, dst string, wantKept int, wantRan bool) {
		t.Helper()
		reads = 0
		kept, ran, err := MigrateOnce(reader(old), dst)
		if err != nil || len(kept) != wantKept || ran != wantRan {
			t.Fatalf("kept %v, ran %v, err %v", kept, ran, err)
		}
		if !wantRan && reads != 0 {
			t.Fatalf("the old state was read %d times", reads)
		}
		if info, err := os.Lstat(filepath.Join(dst, MigratedMarker)); err != nil || info.Mode() != 0o600 {
			t.Fatalf("marker: %v %v", info, err)
		}
	}
	absent := func(t *testing.T, dst string, names ...string) {
		t.Helper()
		for _, name := range names {
			if _, err := os.Lstat(filepath.Join(dst, name)); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("%s came back: %v", name, err)
			}
		}
	}

	t.Run("fresh", func(t *testing.T) {
		dst := t.TempDir()
		if err := os.Mkdir(filepath.Join(dst, "lost+found"), 0o700); err != nil { // no state
			t.Fatal(err)
		}
		once(t, full, dst, len(full), true)
		for name, want := range full {
			if b, err := os.ReadFile(filepath.Join(dst, name)); err != nil || string(b) != want {
				t.Errorf("%s: %q %v", name, b, err)
			}
		}
		for _, name := range transient {
			if err := os.Remove(filepath.Join(dst, name)); err != nil {
				t.Fatal(err)
			}
		}
		once(t, full, dst, 0, false)
		absent(t, dst, transient...)
	})
	t.Run("migrated by a version without the marker", func(t *testing.T) {
		dst := t.TempDir()
		if err := os.WriteFile(filepath.Join(dst, "sharkfin-watch.state"), []byte("20\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		once(t, full, dst, 0, false)
		absent(t, dst, transient...)
		if b, _ := os.ReadFile(filepath.Join(dst, "sharkfin-watch.state")); string(b) != "20\n" {
			t.Errorf("watch state changed: %q", b)
		}
	})
	t.Run("nothing to migrate", func(t *testing.T) {
		dst := t.TempDir()
		once(t, nil, dst, 0, true)
		once(t, full, dst, 0, false)
		absent(t, dst, transient...)
	})
	t.Run("error", func(t *testing.T) {
		dst := filepath.Join(t.TempDir(), "none")
		if _, _, err := MigrateOnce(reader(full), dst); err == nil {
			t.Fatal("no error")
		}
		absent(t, dst, MigratedMarker)
	})
}

func TestReapPassCap(t *testing.T) {
	kills := 0
	left := Reap(func() error { kills++; return nil }, func() int { return 3 }, MaxReapPasses, 0)
	if kills != MaxReapPasses || left != 3 {
		t.Fatalf("kills %d left %d", kills, left)
	}
	kills = 0
	n := 2
	left = Reap(func() error { kills++; n--; return nil }, func() int { return n }, MaxReapPasses, 0)
	if kills != 2 || left != 0 {
		t.Fatalf("kills %d left %d", kills, left)
	}
	kills = 0
	if Reap(func() error { kills++; return nil }, func() int { return 0 }, MaxReapPasses, 0) != 0 || kills != 0 {
		t.Fatal("reaped with nothing left")
	}
}

func TestCountUID(t *testing.T) {
	proc := t.TempDir()
	st := func(uid, state string) string {
		return "Name:	x\nState:	" + state + "\nUid:	" + uid + "	" + uid + "	" + uid + "	" + uid + "\n"
	}
	writeTask(t, proc, "1", st("0", "S (sleeping)"))
	writeTask(t, proc, "20", st("1000", "S (sleeping)"))
	writeTask(t, proc, "21", st("1000", "R (running)"))
	writeTask(t, proc, "22", st("1000", "Z (zombie)"))
	writeTask(t, proc, "23", st("1000", "S (sleeping)")) // the reaper
	writeTask(t, proc, "24", st("999", "S (sleeping)"))
	writeTask(t, proc, "self", st("1000", "S (sleeping)"))
	if n := CountUID(proc, 1000, 23); n != 2 {
		t.Fatalf("count %d", n)
	}
}

// TestDropAllThreads proves that every thread drops. It needs root, so it runs
// in a container (or skips); the drop happens in a child process so the test
// binary itself keeps its privileges.
func TestDropAllThreads(t *testing.T) {
	if os.Getenv("ADJUTANT_PRIVDROP_CHILD") == "1" {
		dropChild()
		return
	}
	if os.Geteuid() != 0 {
		t.Skip("needs root (run in a container)")
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestDropAllThreads$", "-test.v")
	cmd.Env = append(os.Environ(), "ADJUTANT_PRIVDROP_CHILD=1")
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "DROP-OK") {
		t.Fatalf("child: %v\n%s", err, out)
	}
}

func dropChild() {
	// Park extra OS threads so the drop must reach more than the caller's.
	var ready, done sync.WaitGroup
	release := make(chan struct{})
	for i := 0; i < 8; i++ {
		ready.Add(1)
		done.Add(1)
		go func() {
			defer done.Done()
			runtime.LockOSThread()
			defer runtime.UnlockOSThread()
			ready.Done()
			<-release
		}()
	}
	ready.Wait()
	if err := Drop(RunnerUID, RunnerGID); err != nil {
		println("drop:", err.Error())
		os.Exit(1)
	}
	if err := SelfCheck("/proc/self/task", RunnerUID, RunnerGID); err != nil {
		println(err.Error())
		os.Exit(1)
	}
	// No way back to a wider set: raising CAP_SYS_ADMIN must fail.
	if c, err := cap.FromText("cap_sys_admin=ep"); err != nil || c.SetProc() == nil {
		println("raised cap_sys_admin")
		os.Exit(1)
	}
	close(release)
	done.Wait()
	time.Sleep(10 * time.Millisecond)
	println("DROP-OK")
	os.Exit(0)
}
