// SPDX-License-Identifier: Apache-2.0

// Package runtimeswitch hands the agent over to the other Adjutant runtime of
// the combined image (wi_740014f0). The image's supervisor
// (/usr/libexec/adjutant/supervise) sets FileEnv and starts the runner the
// Hive profile names. When a profile names the other runtime, the runner
// writes that runtime to the file and exits with ExitCode; the supervisor then
// starts the other runner, which boots from the same Hive profile. Without
// FileEnv (a per-runtime image) nothing changes: the runner refuses the
// profile as before.
//
// Keep this file the same in acp/ and native/.
package runtimeswitch

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// FileEnv names the file the supervisor reads the next runtime from.
const FileEnv = "ADJUTANT_RUNTIME_SWITCH_FILE"

// ExitCode asks the supervisor to start the runtime written to FileEnv
// (EX_TEMPFAIL: nothing failed, the agent continues in the other runtime).
const ExitCode = 75

// Canonical runtime names of the combined image.
const (
	Native = "adjutant-native"
	ACP    = "adjutant-acp"
)

// Canonical returns the canonical name of a runtime the combined image
// serves, or "" for any other runtime.
func Canonical(runtime string) string {
	switch strings.ToLower(strings.TrimSpace(runtime)) {
	case Native, "native", "adjutant-openai", "openai":
		return Native
	case ACP, "acp":
		return ACP
	}
	return ""
}

// Target returns the runtime the runner self should hand over to for a
// profile that names runtime: "" when no supervisor runs (getenv(FileEnv) is
// empty), when runtime is self or empty, or when the image has no such
// runtime.
func Target(getenv func(string) string, self, runtime string) string {
	if strings.TrimSpace(getenv(FileEnv)) == "" {
		return ""
	}
	next := Canonical(runtime)
	if next == "" || next == Canonical(self) {
		return ""
	}
	return next
}

// Served returns the canonical runtimes the runner self serves, for Hive's
// applied-profile report: both runtimes of the combined image when its
// supervisor runs (getenv(FileEnv) is set), else only self.
func Served(getenv func(string) string, self string) []string {
	own := Canonical(self)
	if own == "" {
		own = strings.TrimSpace(self)
	}
	if strings.TrimSpace(getenv(FileEnv)) == "" {
		return []string{own}
	}
	switch own {
	case ACP:
		return []string{ACP, Native}
	case Native:
		return []string{Native, ACP}
	}
	return []string{own}
}

// Request writes runtime to the supervisor's file. The caller then exits with
// ExitCode.
func Request(getenv func(string) string, runtime string) error {
	path := strings.TrimSpace(getenv(FileEnv))
	if path == "" {
		return fmt.Errorf("%s is not set", FileEnv)
	}
	next := Canonical(runtime)
	if next == "" {
		return fmt.Errorf("runtime %q is not in this image", runtime)
	}
	// An unpredictable sibling (O_EXCL, mode 0600) renamed into place: nobody
	// can plant or swap the file the supervisor reads.
	f, err := os.CreateTemp(filepath.Dir(path), ".runtime-switch-*")
	if err != nil {
		return fmt.Errorf("write %s: %w", FileEnv, err)
	}
	tmp := f.Name()
	_, err = f.WriteString(next + "\n")
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("write %s: %w", FileEnv, err)
	}
	return nil
}
