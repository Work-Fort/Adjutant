// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Work-Fort/Adjutant/acp/internal/config"
	"github.com/Work-Fort/Adjutant/acp/internal/runtimeswitch"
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
// the pin and the Hive profile are for.
func TestDispatchedWorkerHandsOver(t *testing.T) {
	native := strings.Replace(dispatchB, `"adjutant-acp"`, `"adjutant-native"`, 1)
	for name, env := range map[string]map[string]string{
		"plain":          nil,
		"no Hive":        {"HIVE_URL": ""},
		"pinned runtime": {"ADJUTANT_EXPECTED_RUNTIME": "adjutant-native"},
	} {
		t.Run(name, func(t *testing.T) {
			next := switchFile(t)
			h, _ := dispatchWorker(t, "ok", native, env)
			requireWorker(t, h, runtimeswitch.ExitCode, 0, "", "handing over")
			if next() != runtimeswitch.Native {
				t.Fatalf("next %q", next())
			}
		})
	}
}

// The dispatch profile decides, not the Hive profile (dispatchWorker: native).
func TestDispatchedWorkerStaysOnItsRuntime(t *testing.T) {
	next := switchFile(t)
	h, _ := dispatchWorker(t, "ok", dispatchB, nil)
	requireWorker(t, h, 0, 1, "ok", handedInLog)
	if next() != "" {
		t.Fatalf("asked for %s", next())
	}
}

func TestCheckHandsOver(t *testing.T) {
	const (
		dispatch = `{"account":"a","runtime":"adjutant-native","provider":"openai-compatible","model":"m"}`
		profile  = `{"account":"a","runtime":"adjutant-native","provider":"openai-compatible","model":"m","profile_revision":3}`
	)
	for _, tc := range []struct {
		name, profile string // profile: of Hive, "" for no Hive
		env           map[string]string
	}{
		{"dispatch profile", "", map[string]string{config.DispatchProfileEnv: dispatch}},
		{"Hive profile", profile, nil},
		{"Hive profile, pinned", profile, map[string]string{"ADJUTANT_EXPECTED_RUNTIME": "claude"}},
	} {
		for _, supervised := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/supervised=%t", tc.name, supervised), func(t *testing.T) {
				env := map[string]string{}
				if tc.profile != "" {
					newProfileDaemon(t, tc.profile, nil)
					env["HIVE_URL"], env["HIVE_TOKEN_FILE"] = os.Getenv("HIVE_URL"), ""
				}
				for k, v := range tc.env {
					env[k] = v
				}
				h := newCheckHarness(t, env)
				if !supervised {
					h.require(t, 2, "failed")
					return
				}
				next := switchFile(t)
				var stdout bytes.Buffer
				code := runCheck(10*time.Second, &stdout)
				if code != runtimeswitch.ExitCode || stdout.Len() != 0 || next() != runtimeswitch.Native {
					t.Fatalf("exit code %d, stdout %q, next %q", code, stdout.String(), next())
				}
				if got := readLog(t, h.log); got != "" {
					t.Errorf("the agent was started: %s", got)
				}
			})
		}
	}
}

// A dispatch profile replaces a Hive profile for the other runtime.
func TestCheckUsesDispatchProfile(t *testing.T) {
	newProfileDaemon(t, `{"account":"a","runtime":"adjutant-native","provider":"openai-compatible","model":"m","profile_revision":3}`, nil)
	hive := os.Getenv("HIVE_URL")
	share := t.TempDir()
	if err := os.Mkdir(filepath.Join(share, "acct-b"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(share, "acct-b", ".credentials.json"), []byte(`{"claudeAiOauth":{"accessToken":"t"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	next := switchFile(t)
	h := newCheckHarness(t, map[string]string{"HIVE_URL": hive, "HIVE_TOKEN_FILE": "", "ADJUTANT_AUTH_SHARE_DIR": share, config.DispatchProfileEnv: dispatchB})
	if report := h.require(t, 0, "ok"); report["model"] != "opus-b" {
		t.Errorf("report %v", report)
	}
	if next() != "" {
		t.Errorf("asked for %s", next())
	}
}
