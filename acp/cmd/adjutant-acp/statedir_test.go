// SPDX-License-Identifier: Apache-2.0

package main

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Work-Fort/Adjutant/acp/internal/drain"
)

// mountedAt makes every path below dir another filesystem than /.
func mountedAt(t *testing.T, dir string) {
	saved := deviceOf
	t.Cleanup(func() { deviceOf = saved })
	deviceOf = func(path string, _ fs.FileInfo) (uint64, error) {
		if dir != "" && within(path, dir) {
			return 2, nil
		}
		return 1, nil
	}
}

func TestRunnerStateDirUsesStateDriveWhenVarLibNotMounted(t *testing.T) {
	uid, gid := os.Getuid(), os.Getgid()
	base := shortDir(t)
	state, home := filepath.Join(base, "state"), filepath.Join(base, "home")
	private := filepath.Join(home, "state")
	drive := filepath.Join(state, ".adjutant-state")
	for _, d := range []string{state, home} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write := func(path, body string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	read := func(path string) string { data, _ := os.ReadFile(path); return string(data) }

	// A drive in the runner's home wins, also if its folder does not exist yet.
	for _, mount := range []string{home, private} {
		mountedAt(t, mount)
		if mount == private {
			write(filepath.Join(private, "x"), "")
		}
		if d := prepareRunnerStateDir(state, private, uid, gid); d.path != private || d.root != nil {
			t.Errorf("%s mounted: %+v", mount, d)
		}
	}
	if _, err := os.Lstat(drive); !os.IsNotExist(err) {
		t.Fatalf("a folder was made on the state drive: %v", err)
	}
	mountedAt(t, "")
	// The operator put all state there, or the state drive is missing.
	for _, s := range []string{private, home, filepath.Join(base, "none"), "relative"} {
		if d := prepareRunnerStateDir(s, private, uid, gid); d.path != private {
			t.Errorf("%s: %+v", s, d)
		}
	}

	// The usual layout: one state drive.
	write(filepath.Join(state, "sharkfin-watch.state"), "10\n")
	write(filepath.Join(state, "pending-messages.json"), `["old"]`)
	oldState := func(name string, _ int64) ([]byte, error) { return os.ReadFile(filepath.Join(state, name)) }
	boot := func() runnerStateDir {
		t.Helper()
		d := prepareRunnerStateDir(state, private, uid, gid).afterDrop(private)
		if d.path != drive || d.root == nil {
			t.Fatalf("state in %s", d.path)
		}
		t.Cleanup(func() { _ = d.root.Close() })
		d.migrate(oldState)
		return d
	}
	boot()
	if info, err := os.Lstat(drive); err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("%v %v", info, err)
	}
	if got := read(filepath.Join(drive, "sharkfin-watch.state")); got != "10\n" {
		t.Fatalf("not migrated: %q", got)
	}
	// Later boots keep what is there, and nothing comes back from the old files.
	write(filepath.Join(drive, "sharkfin-watch.state"), "20\n")
	write(filepath.Join(drive, sessionStateFile), "{}")
	if err := os.Remove(filepath.Join(drive, "pending-messages.json")); err != nil {
		t.Fatal(err)
	}
	d := boot()
	if got := read(filepath.Join(drive, "sharkfin-watch.state")) + read(filepath.Join(drive, sessionStateFile)); got != "20\n{}" {
		t.Errorf("a restart changed the state: %q", got)
	}
	if _, err := os.Lstat(filepath.Join(drive, "pending-messages.json")); !os.IsNotExist(err) {
		t.Errorf("handled messages came back: %v", err)
	}

	// `adjutant drain` finds the socket with the environment of the container.
	t.Run("drain", func(t *testing.T) {
		sock := drain.SocketIn(d.path)
		saved := drain.IsolatedSocketPath
		drain.IsolatedSocketPath = drain.SocketIn(private)
		defer func() { drain.IsolatedSocketPath = saved }()
		none := filepath.Join(base, "none")
		srv, err := drain.Serve(sock, drain.NewController(drain.Options{AuthShareDir: none, SecretsDir: none}), "", nil)
		if err != nil {
			t.Fatal(err)
		}
		defer srv.Close()
		t.Setenv("ADJUTANT_DRAIN_SOCKET", "")
		t.Setenv("FLOW_WORK_ITEM_ID", "")
		t.Setenv("ADJUTANT_STATE_DIR", state)
		if code, out, errOut := drainCLI("--status"); code != 0 || out != "running" {
			t.Errorf("drain: %d %q %q", code, out, errOut)
		}
	})

	// The tool user owns the state drive and can put another folder there.
	other := prepareRunnerStateDir(state, private, uid, gid)
	if err := errors.Join(os.Rename(drive, drive+".moved"), os.Mkdir(drive, 0o700)); err != nil {
		t.Fatal(err)
	}
	if got := other.afterDrop(private); got.path != private || got.root != nil {
		t.Errorf("a replaced folder is used: %+v", got)
	}
}

// A drive mounted at the runner's own state folder is migrated once, too:
// messages handled since must not come back from the old state on a restart.
func TestRunnerStateDirMountedMigratesOnce(t *testing.T) {
	for name, tc := range map[string]struct {
		populated bool // by a version that did not write the marker
		watch     string
	}{
		"new drive":            {false, "10\n"},
		"drive without marker": {true, "20\n"},
	} {
		t.Run(name, func(t *testing.T) {
			base := t.TempDir()
			state, private := filepath.Join(base, "state"), filepath.Join(base, "home", "state")
			write := func(dir, name, body string) {
				t.Helper()
				if err := errors.Join(os.MkdirAll(dir, 0o700), os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600)); err != nil {
					t.Fatal(err)
				}
			}
			write(state, "sharkfin-watch.state", "10\n")
			write(state, "pending-messages.json", `["old"]`)
			if err := os.MkdirAll(private, 0o700); err != nil {
				t.Fatal(err)
			}
			if tc.populated {
				write(private, "sharkfin-watch.state", tc.watch)
			}
			mountedAt(t, private)
			reads := 0
			boot := func() {
				t.Helper()
				d := prepareRunnerStateDir(state, private, os.Getuid(), os.Getgid()).afterDrop(private)
				if d.path != private || d.root != nil {
					t.Fatalf("not the mounted drive: %+v", d)
				}
				reads = 0
				d.migrate(func(name string, _ int64) ([]byte, error) {
					reads++
					return os.ReadFile(filepath.Join(state, name))
				})
				if _, err := os.Lstat(filepath.Join(private, migratedMarker)); err != nil {
					t.Fatalf("no marker: %v", err)
				}
			}
			pending := filepath.Join(private, "pending-messages.json")
			boot()
			if !tc.populated {
				if err := os.Remove(pending); err != nil { // migrated, then handled
					t.Fatal(err)
				}
				boot()
			}
			if reads != 0 {
				t.Errorf("the old state was read %d times", reads)
			}
			if _, err := os.Lstat(pending); !os.IsNotExist(err) {
				t.Errorf("handled messages came back: %v", err)
			}
			if data, _ := os.ReadFile(filepath.Join(private, "sharkfin-watch.state")); string(data) != tc.watch {
				t.Errorf("watch state: %q", data)
			}
		})
	}
}

func TestShortDrainSocket(t *testing.T) {
	if got := shortDrainSocket("/state/.adjutant-state"); got != "" {
		t.Errorf("usual state: %s", got)
	}
	if got := shortDrainSocket("/" + strings.Repeat("d", 90)); got != drain.IsolatedSocketPath {
		t.Errorf("long state: %q", got)
	}
}

// adjutant-native keeps its state in the runner's home: a switch of the runtime
// in the combined image takes it along both ways, without the ACP session.
func TestRuntimeSwitchMovesState(t *testing.T) {
	drive, home := t.TempDir(), t.TempDir()
	write := func(dir, name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	list := func(dir string) string {
		var out []string
		entries, _ := os.ReadDir(dir)
		for _, e := range entries {
			data, _ := os.ReadFile(filepath.Join(dir, e.Name()))
			out = append(out, e.Name()+"="+string(data))
		}
		return strings.Join(out, " ")
	}
	write(drive, migratedMarker, "")
	write(drive, sessionStateFile, "s")
	write(drive, "cron.json", "1")
	write(drive, "pending-messages.json", "p")
	giveSwitchedState(drive, home)
	if got := list(home); got != "cron.json=1 pending-messages.json=p" {
		t.Errorf("given: %s", got)
	}
	if got := list(drive); got != ".migrated= session-state.json=s" {
		t.Errorf("left: %s", got)
	}
	write(home, "cron.json", "2")
	if err := os.Remove(filepath.Join(home, "pending-messages.json")); err != nil { // handled there
		t.Fatal(err)
	}
	takeSwitchedState(drive, home)
	if got := list(drive) + "|" + list(home); got != ".migrated= cron.json=2 session-state.json=s|" {
		t.Errorf("taken: %s", got)
	}
	giveSwitchedState(home, home) // a drive is mounted there: nothing to move
}
