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
	if applies != 0 || len(switched) != 1 || switched[0] != "other" {
		t.Fatalf("applies=%d switched=%v", applies, switched)
	}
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
	var code = -1
	exitProcess = func(c int) { code = c }
	defer func() { exitProcess = os.Exit }()

	t.Setenv(runtimeswitch.FileEnv, "")
	if handOff(other) || code != -1 {
		t.Fatal("handed over without a supervisor")
	}

	path := filepath.Join(t.TempDir(), "next")
	t.Setenv(runtimeswitch.FileEnv, path)
	if handOff(config.RuntimeName) || code != -1 {
		t.Fatal("handed over to its own runtime")
	}
	cleaned := false
	if !handOff(other, func() { cleaned = true }) || code != runtimeswitch.ExitCode || !cleaned {
		t.Fatalf("no hand-over: code=%d cleaned=%v", code, cleaned)
	}
	if b, _ := os.ReadFile(path); string(b) != other+"\n" {
		t.Fatalf("switch file = %q", b)
	}
}
