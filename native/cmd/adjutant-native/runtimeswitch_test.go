// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Work-Fort/Adjutant/native/internal/config"
	"github.com/Work-Fort/Adjutant/native/internal/runtimeswitch"
)

// A profile naming the other runtime is handed over, not applied in place.
func TestProfileReloaderSwitchesRuntime(t *testing.T) {
	var applies int
	var switched []string
	r := &profileReloader{
		Fetch: func(context.Context) (*config.Profile, error) {
			return &config.Profile{ProfileRevision: 2, Runtime: "other"}, nil
		},
		Applied: func() int64 { return 1 },
		Apply:   func(context.Context, *config.Profile) error { applies++; return nil },
		Switch:  func(rt string) bool { switched = append(switched, rt); return true },
		Logf:    t.Logf,
	}
	if r.Check(context.Background()) {
		t.Fatal("Check reported an in-place switch")
	}
	if applies != 0 || len(switched) != 1 || switched[0] != "other" || !r.Switched() {
		t.Fatalf("applies=%d switched=%v Switched=%v", applies, switched, r.Switched())
	}
	// After a hand-over nothing else is checked or applied.
	if r.Check(context.Background()) || len(switched) != 1 || applies != 0 {
		t.Fatalf("checked again after the hand-over: applies=%d switched=%v", applies, switched)
	}
	if (*profileReloader)(nil).Switched() {
		t.Fatal("nil reloader switched")
	}
	r = &profileReloader{Fetch: r.Fetch, Applied: r.Applied, Apply: r.Apply, Logf: t.Logf}
	r.Switch = func(string) bool { return false }
	if !r.Check(context.Background()) || applies != 1 {
		t.Fatalf("same-runtime profile not applied in place (applies=%d)", applies)
	}
}

func TestHandOff(t *testing.T) {
	other := runtimeswitch.Native
	if config.RuntimeName == runtimeswitch.Native {
		other = runtimeswitch.ACP
	}

	t.Setenv(runtimeswitch.FileEnv, "")
	if handOff(other) {
		t.Fatal("handed over without a supervisor")
	}

	path := filepath.Join(t.TempDir(), "next")
	t.Setenv(runtimeswitch.FileEnv, path)
	if handOff(config.RuntimeName) {
		t.Fatal("handed over to its own runtime")
	}
	// handOff returns (run then returns ExitCode and its defers run); it
	// never exits the process itself.
	if !handOff(other) {
		t.Fatal("no hand-over")
	}
	if b, _ := os.ReadFile(path); string(b) != other+"\n" {
		t.Fatalf("switch file = %q", b)
	}
}

// switchFile sets the supervisor's file and returns a func that reads it.
func switchFile(t *testing.T) func() string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "next")
	t.Setenv(runtimeswitch.FileEnv, path)
	return func() string {
		b, _ := os.ReadFile(path)
		return strings.TrimSpace(string(b))
	}
}

// A worker's dispatch profile for the other runtime is handed over, whatever
// the env config, the pin and the Hive profile are for.
func TestDispatchedWorkerHandsOver(t *testing.T) {
	acp := strings.Replace(dispatchB, `"adjutant-native"`, `"adjutant-acp"`, 1)
	for name, extra := range map[string]map[string]string{
		"plain":          nil,
		"no Hive":        {"HIVE_URL": ""},
		"ACP provider":   {"ADJUTANT_PROVIDER": "github-copilot"},
		"pinned runtime": {"ADJUTANT_EXPECTED_RUNTIME": "adjutant-acp"},
	} {
		t.Run(name, func(t *testing.T) {
			next := switchFile(t)
			env, _ := dispatchEnv(t, acp)
			for k, v := range extra {
				env[k] = v
			}
			w, code, _, logs := runItemWorker(t, env, handInOn(1))
			if code != runtimeswitch.ExitCode || next() != runtimeswitch.ACP || len(w.prompts) != 0 {
				t.Fatalf("exit code %d, next %q, %d prompts; log:\n%s", code, next(), len(w.prompts), logs)
			}
		})
	}
}

// The dispatch profile decides, not the Hive profile (dispatchHive: acp).
func TestDispatchedWorkerStaysOnItsRuntime(t *testing.T) {
	next := switchFile(t)
	env, _ := dispatchEnv(t, dispatchB)
	w, code, _, logs := runItemWorker(t, env, handInOn(1))
	if code != 0 || next() != "" || len(w.prompts) != 1 {
		t.Fatalf("exit code %d, next %q, %d prompts; log:\n%s", code, next(), len(w.prompts), logs)
	}
}

func TestCheckHandsOver(t *testing.T) {
	const (
		acpDispatch = `{"account":"a","runtime":"adjutant-acp","harness":"claude-agent-acp","model":"m"}`
		acpProfile  = `{"account":"a","runtime":"adjutant-acp","harness":"claude-agent-acp","model":"m","profile_revision":3}`
	)
	noProvider := map[string]string{"ADJUTANT_ACP_MODE": "claude", "ADJUTANT_PROVIDER": "", "ADJUTANT_HARNESS": "", "ADJUTANT_OPENAI_BASE_URL": ""}
	with := func(env map[string]string, k, v string) map[string]string {
		env = maps.Clone(env)
		env[k] = v
		return env
	}
	for _, tc := range []struct {
		name, profile string // profile: of Hive, "" for no Hive
		env           map[string]string
		hand          bool
	}{
		{"dispatch profile", "", map[string]string{config.DispatchProfileEnv: acpDispatch}, true},
		{"dispatch profile, ACP provider", "", map[string]string{config.DispatchProfileEnv: acpDispatch, "ADJUTANT_PROVIDER": "github-copilot"}, true},
		{"Hive profile", acpProfile, nil, true},
		{"Hive profile, pinned", acpProfile, map[string]string{"ADJUTANT_EXPECTED_RUNTIME": "native"}, true},
		{"ACP mode", "", noProvider, true},
		{"ACP mode, ACP provider", "", with(noProvider, "ADJUTANT_PROVIDER", "github-copilot"), true},
		{"ACP mode, native provider", "", with(noProvider, "ADJUTANT_PROVIDER", "openai-compatible"), false},
		{"ACP mode, unusable native dispatch profile", "", with(noProvider, config.DispatchProfileEnv, `{"runtime":"native","provider":"nope"}`), false},
		{"ACP mode, unusable native Hive profile", `{"account":"a","runtime":"adjutant-native","provider":"nope","model":"m"}`, noProvider, false},
	} {
		for _, supervised := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/supervised=%t", tc.name, supervised), func(t *testing.T) {
				checkAPIs[0].setEnv(t, "http://127.0.0.1:1")
				if tc.profile != "" {
					var pushes []string
					t.Setenv("HIVE_URL", fakeHive(t, tc.profile, &pushes).URL)
					t.Setenv("HIVE_TOKEN_FILE", "")
				}
				for k, v := range tc.env {
					t.Setenv(k, v)
				}
				next := func() string { return "" }
				if supervised {
					next = switchFile(t)
				}
				if !supervised || !tc.hand {
					requireCheck(t, 2, "failed")
					if next() != "" {
						t.Errorf("asked for %s", next())
					}
					return
				}
				var stdout bytes.Buffer
				code := run([]string{"--check"}, strings.NewReader(""), &stdout)
				if code != runtimeswitch.ExitCode || stdout.Len() != 0 || next() != runtimeswitch.ACP {
					t.Fatalf("exit code %d, stdout %q, next %q", code, stdout.String(), next())
				}
			})
		}
	}
}

// A working provider is tested here, also with ADJUTANT_ACP_MODE set, and a
// dispatch profile replaces a Hive profile for the other runtime.
func TestCheckStaysOnItsRuntime(t *testing.T) {
	api := checkAPIs[0]
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, api.ok)
	}))
	defer srv.Close()
	api.setEnv(t, srv.URL)
	next := switchFile(t)
	t.Setenv("ADJUTANT_ACP_MODE", "claude")
	requireCheck(t, 0, "ok")

	t.Setenv("HIVE_URL", dispatchHive(t).URL)
	t.Setenv("HIVE_TOKEN_FILE", "")
	t.Setenv(config.DispatchProfileEnv, `{"account":"b","runtime":"adjutant-native","provider":"openai-compatible","harness":"openai-loop","model":"model-b","base_url":"`+srv.URL+`/v1"}`)
	if report := requireCheck(t, 0, "ok"); report["model"] != "model-b" {
		t.Errorf("report %v", report)
	}
	if next() != "" {
		t.Errorf("asked for %s", next())
	}
}
