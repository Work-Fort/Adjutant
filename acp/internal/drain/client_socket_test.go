// SPDX-License-Identifier: Apache-2.0

package drain

import (
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// withIsolatedSocket points IsolatedSocketPath at a temp dir for one test.
func withIsolatedSocket(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "isolated", "run", "adjutant-drain.sock")
	old := IsolatedSocketPath
	IsolatedSocketPath = path
	t.Cleanup(func() { IsolatedSocketPath = old })
	return path
}

func serveAt(t *testing.T, path string) {
	t.Helper()
	noRefs := filepath.Join(t.TempDir(), "none")
	srv, err := Serve(path, NewController(Options{AuthShareDir: noRefs, SecretsDir: noRefs}), "", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Close)
}

func staleSocketAt(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	ln.SetUnlinkOnClose(false)
	ln.Close()
}

func TestClientSocketPaths(t *testing.T) {
	isolated := withIsolatedSocket(t)
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

	if got := ClientSocketPaths(env(map[string]string{"ADJUTANT_DRAIN_SOCKET": "/x.sock"})); !slices.Equal(got, []string{"/x.sock"}) {
		t.Fatalf("explicit socket: %v", got)
	}
	if got := ClientSocketPaths(env(nil)); !slices.Equal(got, []string{isolated, "/state/.adjutant-state/run/adjutant-drain.sock", "/state/run/adjutant-drain.sock"}) {
		t.Fatalf("default: %v", got)
	}
	state := filepath.Dir(filepath.Dir(isolated))
	if got := ClientSocketPaths(env(map[string]string{"ADJUTANT_STATE_DIR": state})); !slices.Equal(got, []string{isolated}) {
		t.Fatalf("state dir already isolated: %v", got)
	}
}

func TestCLIExplicitSocketSkipsIsolated(t *testing.T) {
	isolated := withIsolatedSocket(t)
	serveAt(t, isolated) // a live isolated runner must not be used
	explicit := filepath.Join(t.TempDir(), "explicit.sock")
	c := cli{env: map[string]string{"ADJUTANT_DRAIN_SOCKET": explicit}}
	if code, _, errOut := c.run("--status"); code != 1 || !strings.Contains(errOut, explicit) {
		t.Fatalf("explicit socket without a runner: code=%d err=%q", code, errOut)
	}
	serveAt(t, explicit)
	if code, out, _ := c.run("--status"); code != 0 || out != "running\n" {
		t.Fatalf("explicit socket: code=%d out=%q", code, out)
	}
}

func TestCLIUsesLiveIsolatedSocket(t *testing.T) {
	isolated := withIsolatedSocket(t)
	state := t.TempDir()
	c := cli{env: map[string]string{"ADJUTANT_STATE_DIR": state}}
	serveAt(t, isolated)
	if code, out, errOut := c.run("--status"); code != 0 || out != "running\n" {
		t.Fatalf("isolated runner: code=%d out=%q err=%q", code, out, errOut)
	}
	if code, out, _ := c.run(); code != 0 || out != "draining\n" {
		t.Fatalf("drain via isolated socket: code=%d out=%q", code, out)
	}
	if _, err := os.Stat(filepath.Join(state, "run")); !os.IsNotExist(err) {
		t.Fatalf("the client must not create files under the state dir: %v", err)
	}
}

func TestCLIFallsBackToStateDirSocket(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, isolated string)
	}{
		{"absent", func(*testing.T, string) {}},
		{"stale", staleSocketAt},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolated := withIsolatedSocket(t)
			tc.setup(t, isolated)
			state := t.TempDir()
			c := cli{env: map[string]string{"ADJUTANT_STATE_DIR": state}}
			if code, _, errOut := c.run("--status"); code != 1 || !strings.Contains(errOut, "runner unreachable") {
				t.Fatalf("no runner anywhere: code=%d err=%q", code, errOut)
			}
			serveAt(t, filepath.Join(state, "run", "adjutant-drain.sock"))
			if code, out, errOut := c.run("--status"); code != 0 || out != "running\n" {
				t.Fatalf("fallback: code=%d out=%q err=%q", code, out, errOut)
			}
		})
	}
}
