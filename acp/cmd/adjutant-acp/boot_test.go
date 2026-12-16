// SPDX-License-Identifier: Apache-2.0

package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Work-Fort/Adjutant/acp/internal/drain"
)

// bootStep is a step of the boot that a test can hold up.
type bootStep struct {
	name   string
	reason drain.Reason // reported meanwhile
	// sigterm is the exit code of a SIGTERM without a drain.
	sigterm int
	// block returns env that holds the step up until finish is called.
	block func(t *testing.T) (env map[string]string, finish func())
}

var bootSteps = []bootStep{
	{"Hive bootstrap", drain.ReasonStarting, 1, blockHive},
	{"workspace sync", drain.ReasonStarting, 1, blockGit},
	{"sign-in wait", drain.ReasonSignIn, 0, blockSignIn},
}

// blockHive holds up the answer of Hive, which has no profile for the agent.
func blockHive(t *testing.T) (map[string]string, func()) {
	answer := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/agents/me/provisioning" {
			http.NotFound(w, r)
			return
		}
		select {
		case <-answer:
		case <-r.Context().Done():
		}
		_, _ = w.Write([]byte(`{"agent":{"id":"tester","runtime":"acp"}}`))
	}))
	t.Cleanup(srv.Close)
	return map[string]string{
		"HIVE_URL": srv.URL, "HIVE_TOKEN": "", "ADJUTANT_EXPECTED_RUNTIME": "", "ADJUTANT_HIVE_RETRY_INTERVAL": "10ms",
	}, func() { close(answer) }
}

// blockGit holds up git clone.
func blockGit(t *testing.T) (map[string]string, func()) {
	dir := t.TempDir()
	done := filepath.Join(dir, "done")
	script := "#!/usr/bin/env bash\nwhile [ ! -e '" + done + "' ]; do sleep 0.02; done\nmkdir -p \"${@: -1}\"\n"
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return map[string]string{
		"PATH": dir + ":" + os.Getenv("PATH"), "ADJUTANT_GIT_REPO": "https://example.invalid/r.git",
		"ADJUTANT_WORKSPACE": filepath.Join(dir, "workspace"),
	}, func() { touch(t, done) }
}

// blockSignIn holds back the login file of an agent without a Hive profile.
func blockSignIn(t *testing.T) (map[string]string, func()) {
	file := filepath.Join(t.TempDir(), "login")
	return map[string]string{"ADJUTANT_AUTH_SENTINEL": file, "ADJUTANT_AUTH_POLL_INTERVAL": "10ms"}, func() { touch(t, file) }
}

func touch(t *testing.T, path string) {
	t.Helper()
	if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// launchBlocked starts a runner that is held up in step s and checks its status.
func launchBlocked(t *testing.T, s bootStep) (h *daemonHarness, finish func()) {
	t.Helper()
	env, finish := s.block(t)
	h = newDaemon(t, env)
	h.launch()
	h.waitFor("reason "+string(s.reason), func() bool {
		code, out, _ := drainCLI("--status", "--json")
		return code == 0 && strings.Contains(out, `"`+string(s.reason)+`"`)
	})
	h.requireBooting(s, "running")
	return h, finish
}

func (h *daemonHarness) requireBooting(s bootStep, state string) {
	h.t.Helper()
	got := h.health()
	if got.State != state || got.Ready || got.Error != "" || *got.Healthy || got.Reason != s.reason || got.Since.IsZero() ||
		(got.Detail == "") != (s.reason == drain.ReasonStarting) {
		h.t.Fatalf("status %+v, want %s, not ready, no error, reason %s", got, state, s.reason)
	}
}

func TestDrainDuringBoot(t *testing.T) {
	for _, s := range bootSteps {
		t.Run(s.name, func(t *testing.T) {
			h, finish := launchBlocked(t, s)
			h.requireDrainStarted()
			h.waitStatus("drained")
			h.requireBooting(s, "drained")
			h.requireDrain("running", "--cancel")
			h.requireDrainStarted()
			h.waitStatus("drained")

			// The boot goes on only after the cancel.
			finish()
			time.Sleep(300 * time.Millisecond)
			if got := h.health(); got.State != "drained" || got.Ready || readFile(t, h.handleLog) != "" {
				t.Fatalf("status %+v, handle calls %q during the drain", got, readFile(t, h.handleLog))
			}
			h.requireDrain("running", "--cancel")
			h.waitHealth("")
			h.work()
			h.requireDrainStarted()
			h.waitStatus("drained")
			h.sigterm(5 * time.Second)
		})
	}
}

func TestSIGTERMDuringBoot(t *testing.T) {
	for _, s := range bootSteps {
		for _, drained := range []bool{false, true} {
			name, want := s.name, s.sigterm
			if drained {
				name, want = name+" while drained", 0
			}
			t.Run(name, func(t *testing.T) {
				h, _ := launchBlocked(t, s)
				if drained {
					h.requireDrainStarted()
					h.waitStatus("drained")
				}
				if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
					t.Fatal(err)
				}
				select {
				case code := <-h.exit:
					h.exit = nil
					if code != want {
						t.Errorf("exit code %d, want %d", code, want)
					}
				case <-time.After(5 * time.Second):
					t.Fatal("still up after SIGTERM")
				}
			})
		}
	}
}

// A drained runner stays up if the boot fails, and exits after a cancel.
func TestBootFailsWhileDrained(t *testing.T) {
	fail := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-fail:
		case <-r.Context().Done():
		}
		http.Error(w, "down", http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)
	h := newDaemon(t, map[string]string{
		"HIVE_URL": srv.URL, "HIVE_TOKEN": "", "ADJUTANT_HIVE_RETRY_ATTEMPTS": "1", "ADJUTANT_HIVE_RETRY_INTERVAL": "10ms",
	})
	h.launch()
	h.waitStatus("running")
	h.requireDrainStarted()
	h.waitStatus("drained")
	close(fail)
	time.Sleep(300 * time.Millisecond)
	h.requireDrain("drained", "--status")
	h.requireDrain("running", "--cancel")
	code := <-h.exit
	h.exit = nil
	if code != 1 {
		t.Errorf("exit code %d, want 1", code)
	}
}

// The runner, not the CLI, refuses this: the flag is invisible to the CLI.
func TestWorkerRefusesDrainDuringBoot(t *testing.T) {
	setSignInWait(t, time.Minute)
	env, _ := blockSignIn(t)
	env["ADJUTANT_ACP_MODE"] = "generic"
	h := newDaemon(t, env)
	h.launch("--work-item", "wi_e2e")
	h.waitFor("refusal", func() bool {
		code, out, errOut := drainCLI("--status")
		return code == 1 && out == "" && strings.Contains(errOut, "cannot be drained")
	})
	h.sigterm(5 * time.Second)
}
