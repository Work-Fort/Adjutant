// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"os"
	"path/filepath"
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
