// SPDX-License-Identifier: Apache-2.0

package device

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Work-Fort/Adjutant/native/internal/spawn"
)

func (l *lab) countLogs(part string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := 0
	for _, s := range l.logs {
		if strings.Contains(s, part) {
			n++
		}
	}
	return n
}

// Without a readable key pair nothing may run adb: it would make a temporary
// key. The phones are attached as soon as both files can be read.
func TestAttachWaitsForKey(t *testing.T) {
	breakers := map[string]func(t *testing.T, key string){
		"no key":         func(t *testing.T, key string) { remove(t, key) },
		"no public key":  func(t *testing.T, key string) { remove(t, key+".pub") },
		"key unreadable": func(t *testing.T, key string) { chmod(t, key, 0) },
		"public key unreadable": func(t *testing.T, key string) {
			chmod(t, key+".pub", 0)
		},
		"key empty": func(t *testing.T, key string) {
			if err := os.Truncate(key, 0); err != nil {
				t.Fatal(err)
			}
		},
		"key is a directory": func(t *testing.T, key string) {
			remove(t, key)
			if err := os.Mkdir(key, 0o755); err != nil {
				t.Fatal(err)
			}
		},
	}
	for name, breakKey := range breakers {
		for _, source := range []string{"snapshot", "env"} {
			t.Run(name+"/"+source, func(t *testing.T) {
				if strings.Contains(name, "unreadable") && os.Geteuid() == 0 {
					t.Skip("root reads every file")
				}
				vars, addr := map[string]string{}, ""
				if source == "env" {
					addr = phoneA
					vars[AddrEnv] = addr
				}
				l := newLab(t, vars)
				if source == "snapshot" {
					l.write(snap(1, lent(phoneA)))
				}
				breakKey(t, l.o.KeyFile)
				w := l.boot()
				steps(w)
				if got := readCalls(t, l.calls); got != nil {
					t.Fatalf("adb ran without the key: %q", got)
				}
				l.wantEnv(SerialEnv, "")
				l.wantEnv(AddrEnv, addr) // Nexus set it, not the runner
				if len(w.phones) != 0 {
					t.Fatalf("phones %v", w.phones)
				}
				if _, err := os.Lstat(l.o.ADBHome); !os.IsNotExist(err) {
					t.Fatalf("adb's HOME was made without a key: %v", err)
				}
				if n := l.countLogs("deferring managed attach"); n != 1 {
					t.Fatalf("logged %d times: %q", n, l.logs)
				}
				if source == "snapshot" {
					if d := w.step(context.Background()); d != l.o.Poll {
						t.Fatalf("next step in %s, want the poll interval %s", d, l.o.Poll)
					}
				}

				if err := os.RemoveAll(l.o.KeyFile); err != nil {
					t.Fatal(err)
				}
				if err := os.RemoveAll(l.o.KeyFile + ".pub"); err != nil {
					t.Fatal(err)
				}
				l.addKey()
				steps(w)
				l.want(phoneA, phoneA)
				l.wantCalls(0, "start-server", "connect "+phoneA)
				l.wantEnv(VendorKeysEnv, "")
			})
		}
	}
}

func remove(t *testing.T, path string) {
	t.Helper()
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
}

func chmod(t *testing.T, path string, mode os.FileMode) {
	t.Helper()
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

// The links replace whatever an earlier run or adb itself left there.
func TestLinkKeyReplacesStaleFiles(t *testing.T) {
	dir := t.TempDir()
	o := Options{KeyFile: filepath.Join(dir, "adbkey"), ADBHome: filepath.Join(dir, "home")}
	writeKeys(t, o.KeyFile)
	android := filepath.Join(o.ADBHome, ".android")
	if err := os.MkdirAll(android, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(android, "adbkey"), []byte("temporary"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/nonexistent", filepath.Join(android, "adbkey.pub")); err != nil {
		t.Fatal(err)
	}
	for range 2 { // the second time nothing is left to do
		if _, err := o.linkKey(); err != nil {
			t.Fatal(err)
		}
		checkLinks(t, o)
	}
}

func checkLinks(t *testing.T, o Options) {
	t.Helper()
	android := filepath.Join(o.ADBHome, ".android")
	if fi, err := os.Lstat(android); err != nil || !fi.IsDir() || fi.Mode().Perm() != 0o700 {
		t.Fatalf("%s: %v, %v", android, fi, err)
	}
	for name, want := range map[string]string{"adbkey": o.KeyFile, "adbkey.pub": o.KeyFile + ".pub"} {
		if got, err := os.Readlink(filepath.Join(android, name)); err != nil || got != want {
			t.Fatalf("%s links to %q, want %q: %v", name, got, want, err)
		}
	}
}

func TestADBHome(t *testing.T) {
	old := split
	defer func() { split = old }()

	split = func() bool { return true }
	if got, err := adbHome(); err != nil || got != spawn.RunnerHome {
		t.Fatalf("with the UID split: %q, %v", got, err)
	}

	split = func() bool { return false }
	t.Setenv("TMPDIR", t.TempDir())
	shared := t.TempDir()
	t.Setenv("HOME", shared)
	o := Options{KeyFile: filepath.Join(t.TempDir(), "adbkey")}
	writeKeys(t, o.KeyFile)
	if _, err := o.linkKey(); err != nil {
		t.Fatal(err)
	}
	checkLinks(t, o)
	if fi, err := os.Stat(o.ADBHome); err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("%s: %v, %v", o.ADBHome, fi, err)
	}
	if files, err := os.ReadDir(shared); err != nil || len(files) != 0 {
		t.Fatalf("the shared HOME was used: %v, %v", files, err)
	}
}
