// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Work-Fort/Adjutant/acp/internal/runtimeswitch"
)

const nativeBootProfile = `{"account":"a","runtime":"adjutant-native","harness":"openai-loop","provider":"google","model":"m","credential_ref":"claude","profile_revision":6}`

func (d *profileDaemon) requireHandOver(switchFile, want string) {
	d.t.Helper()
	select {
	case code := <-d.exit:
		d.exit = nil
		if code != runtimeswitch.ExitCode {
			d.t.Fatalf("exit code %d, want %d", code, runtimeswitch.ExitCode)
		}
	case <-time.After(15 * time.Second):
		d.t.Fatal("no hand-over")
	}
	if got, err := os.ReadFile(switchFile); err != nil || string(got) != want+"\n" {
		d.t.Fatalf("switch file %q (%v), want %q", got, err, want)
	}
}

func TestPersistentBootHandsOver(t *testing.T) {
	file := filepath.Join(t.TempDir(), "next")
	d := newProfileDaemon(t, nativeBootProfile, map[string]string{runtimeswitch.FileEnv: file})
	d.launch()
	d.requireHandOver(file, runtimeswitch.Native)
}

// A per-runtime image has no supervisor: the runner waits for a usable profile.
func TestPersistentBootWaitsWithoutSupervisor(t *testing.T) {
	d := newProfileDaemon(t, nativeBootProfile, map[string]string{runtimeswitch.FileEnv: ""})
	d.start()
	d.waitError(`does not contain runtime "adjutant-native"`)
	seen := d.hive.count()
	d.waitFor("several attempts", func() bool { return d.hive.count() > seen+4 })
	select {
	case code := <-d.exit:
		d.exit = nil
		t.Fatalf("exited with code %d", code)
	default:
	}
	d.sigterm(5 * time.Second)
}

func TestBootWaitHandsOver(t *testing.T) {
	for _, tc := range []struct{ name, profile, want string }{
		{"missing mount", claudeProfile("m", "claude-work", 5), "is not mounted"},
		{"agent does not start", claudeProfile("bad-model", "claude", 5), "Model not found"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "next")
			d := newProfileDaemon(t, tc.profile, map[string]string{runtimeswitch.FileEnv: file})
			d.start()
			d.waitError(tc.want)
			if _, err := os.Stat(file); !os.IsNotExist(err) {
				t.Fatalf("switch file before the switch: %v", err)
			}
			d.hive.set(nativeBootProfile)
			d.requireHandOver(file, runtimeswitch.Native)
			if strings.Contains(d.logs.String(), "applied Hive profile") {
				t.Error("a profile was applied")
			}
		})
	}
}

// With a pinned runtime the refresh reports a mismatch, which also hands over.
func TestBootWaitHandsOverPinnedRuntime(t *testing.T) {
	file := filepath.Join(t.TempDir(), "next")
	d := newProfileDaemon(t, claudeProfile("m", "claude-work", 5), map[string]string{
		runtimeswitch.FileEnv: file, "ADJUTANT_EXPECTED_RUNTIME": "acp",
	})
	d.start()
	d.waitError("is not mounted")
	d.hive.mu.Lock() // both at once
	d.hive.runtime, d.hive.profile = "adjutant-native", nativeBootProfile
	d.hive.mu.Unlock()
	d.requireHandOver(file, runtimeswitch.Native)
}
