// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"slices"
	"strings"
	"testing"
)

// clearWorkerEnv unsets the service and identity settings of the worker that
// may run these tests, so the tests see only what they set themselves. The
// switches of the tests (ADJUTANT_ROOT_TEST, ADJUTANT_TEST_*) stay. A test
// process that a test started keeps everything: its parent cleared the
// environment and then set what the child needs.
func clearWorkerEnv() {
	env := os.Environ()
	if slices.ContainsFunc(env, func(kv string) bool {
		name, _, _ := strings.Cut(kv, "=")
		return strings.HasPrefix(name, "ADJUTANT_") && strings.HasSuffix(name, "_CHILD") || name == credExposureHelperEnv
	}) {
		return
	}
	for _, kv := range env {
		if name, _, _ := strings.Cut(kv, "="); isWorkerEnv(name) {
			_ = os.Unsetenv(name)
		}
	}
}

func isWorkerEnv(name string) bool {
	if name == "ADJUTANT_ROOT_TEST" || strings.HasPrefix(name, "ADJUTANT_TEST_") {
		return false
	}
	return slices.ContainsFunc([]string{"ADJUTANT_", "FLOW_", "HIVE_", "SHARKFIN_"}, func(prefix string) bool {
		return strings.HasPrefix(name, prefix)
	})
}

func TestClearWorkerEnv(t *testing.T) {
	worker := []string{"ADJUTANT_TOOLS_SOCKET", "FLOW_URL", "HIVE_URL", "SHARKFIN_DAEMON"}
	kept := []string{"ADJUTANT_TEST_KEPT", "ADJUTANT_ROOT_TEST", "OTHER_FLOW_URL"}
	for _, name := range slices.Concat(worker, kept) {
		t.Setenv(name, "x")
	}
	// TestMain's own settings, restored after the test.
	for _, kv := range os.Environ() {
		if name, value, _ := strings.Cut(kv, "="); isWorkerEnv(name) {
			t.Setenv(name, value)
		}
	}
	t.Setenv("ADJUTANT_ANY_CHILD", "1")
	clearWorkerEnv()
	for _, name := range worker {
		if os.Getenv(name) != "x" {
			t.Errorf("%s: cleared in a child test process", name)
		}
	}
	_ = os.Unsetenv("ADJUTANT_ANY_CHILD")
	clearWorkerEnv()
	for _, name := range worker {
		if _, ok := os.LookupEnv(name); ok {
			t.Errorf("%s: still set", name)
		}
	}
	for _, name := range kept {
		if os.Getenv(name) != "x" {
			t.Errorf("%s: cleared", name)
		}
	}
}
