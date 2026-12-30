// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Work-Fort/Adjutant/native/internal/runtimeswitch"
)

const (
	acpBootProfile      = `{"runtime":"adjutant-acp","harness":"agy","provider":"google","model":"m","profile_revision":6}`
	unusableBootProfile = `{"account":"a","runtime":"adjutant-native","harness":"openai-loop","provider":"openai-compatible","model":"m2","credential_ref":"nope","profile_revision":5}`
)

// newSwitchDaemon returns an unstarted persistent runner on profile, which set
// replaces in Hive. switchFile is empty without a supervisor.
func newSwitchDaemon(t *testing.T, profile, switchFile string, env map[string]string) (h *daemonHarness, set func(agentRuntime, profile string)) {
	t.Helper()
	var mu sync.Mutex
	agentRuntime := "openai"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/agents/me/provisioning" {
			http.NotFound(w, r)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		fmt.Fprintf(w, `{"agent":{"id":"widget-lead","name":"x","runtime":%q},"profile":%s}`, agentRuntime, profile)
	}))
	t.Cleanup(srv.Close)
	all := map[string]string{
		"HIVE_URL": srv.URL, "HIVE_TOKEN": "", "ADJUTANT_EXPECTED_RUNTIME": "", "ADJUTANT_HIVE_RETRY_INTERVAL": "10ms",
		"ADJUTANT_SECRETS_DIR": t.TempDir(), "ADJUTANT_PROFILE_RETRY_INTERVAL": "50ms", "ADJUTANT_NOTICE_CHANNEL": "none",
		runtimeswitch.FileEnv: switchFile,
	}
	for k, v := range env {
		all[k] = v
	}
	return newDaemon(t, all), func(rt, p string) {
		mu.Lock()
		defer mu.Unlock()
		agentRuntime, profile = rt, p
	}
}

func (h *daemonHarness) requireHandOver(switchFile, want string) {
	h.t.Helper()
	select {
	case code := <-h.exit:
		h.exit = nil
		if code != runtimeswitch.ExitCode {
			h.t.Fatalf("exit code %d, want %d", code, runtimeswitch.ExitCode)
		}
	case <-time.After(15 * time.Second):
		h.t.Fatal("no hand-over")
	}
	if got := readFile(h.t, switchFile); got != want+"\n" {
		h.t.Fatalf("switch file %q, want %q", got, want)
	}
}

func TestPersistentBootHandsOver(t *testing.T) {
	file := filepath.Join(t.TempDir(), "next")
	h, _ := newSwitchDaemon(t, acpBootProfile, file, nil)
	h.launch()
	h.requireHandOver(file, runtimeswitch.ACP)
}

// A per-runtime image has no supervisor: the runner waits for a usable profile.
func TestPersistentBootWaitsWithoutSupervisor(t *testing.T) {
	h, _ := newSwitchDaemon(t, acpBootProfile, "", nil)
	h.start()
	h.waitFor("the profile error", func() bool { return strings.Contains(h.status().Error, `runtime "adjutant-acp"`) })
	time.Sleep(300 * time.Millisecond) // several attempts
	select {
	case code := <-h.exit:
		h.exit = nil
		t.Fatalf("exited with code %d", code)
	default:
	}
	if s := h.status(); s.Ready || s.State != "running" {
		t.Fatalf("status %+v", s)
	}
	h.sigterm(5 * time.Second)
}

func TestBootWaitHandsOver(t *testing.T) {
	for _, tc := range []struct{ name, expected, agentRuntime, profile string }{
		{"profile", "", "openai", acpBootProfile},
		{"pinned runtime", "openai", "adjutant-acp", acpBootProfile},
		{"agent record", "", "adjutant-acp", "null"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "next")
			h, set := newSwitchDaemon(t, unusableBootProfile, file, map[string]string{"ADJUTANT_EXPECTED_RUNTIME": tc.expected})
			h.start()
			h.waitFor("the profile error", func() bool { return strings.Contains(h.status().Error, `credential_ref "nope"`) })
			if _, err := os.Stat(file); !os.IsNotExist(err) {
				t.Fatalf("switch file before the switch: %v", err)
			}
			set(tc.agentRuntime, tc.profile)
			h.requireHandOver(file, runtimeswitch.ACP)
		})
	}
}
