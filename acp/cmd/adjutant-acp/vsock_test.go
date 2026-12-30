// SPDX-License-Identifier: Apache-2.0

package main

import (
	"strings"
	"testing"
)

func TestVsockBaseURLSet(t *testing.T) {
	for _, name := range vsockBaseURLEnv {
		for _, v := range []string{"vsock://2:1025/v1", "VSOCK://2:1025", " Vsock://3:9", "vsock:"} {
			env := map[string]string{name: v}
			if got := vsockBaseURLSet(func(k string) string { return env[k] }); got != name {
				t.Errorf("%s=%q: got %q, want refused", name, v, got)
			}
		}
	}
	env := map[string]string{
		"ADJUTANT_OPENAI_BASE_URL":    "https://api.invalid/v1",
		"ADJUTANT_ANTHROPIC_BASE_URL": "http://vsock.invalid",
		"VSOCK_OTHER":                 "vsock://2:1025",
	}
	if got := vsockBaseURLSet(func(k string) string { return env[k] }); got != "" {
		t.Errorf("non-vsock env refused via %q", got)
	}
}

// TestMainRefusesVsock runs the binary: every mode (the default worker,
// models, --check, --auth-keeper, a Flow worker) exits 2 before it starts.
func TestMainRefusesVsock(t *testing.T) {
	for _, args := range [][]string{nil, {"models"}, {"--check"}, {"--auth-keeper"}, {"--work-item", "wi_test"}} {
		code, _, stderr := runAs(t, "adjutant-acp", []string{"ADJUTANT_OPENAI_BASE_URL=vsock://2:1025/v1"}, args...)
		if code != 2 || !strings.Contains(stderr, "ADJUTANT_OPENAI_BASE_URL uses vsock://") {
			t.Errorf("%v: exit %d, stderr %q", args, code, stderr)
		}
	}
}
