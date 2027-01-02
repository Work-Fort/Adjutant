// SPDX-License-Identifier: Apache-2.0

package shell

import (
	"context"
	"strings"
	"testing"
)

// The bash tool inherits the phone variables the runner sets at startup
// (internal/device), but not the ADB key.
func TestCommandPassesDeviceEnv(t *testing.T) {
	t.Setenv("NEXUS_DEVICE_ADB", "10.0.0.1:5555")
	t.Setenv("ANDROID_SERIAL", "10.0.0.1:5555")
	t.Setenv("ADB_VENDOR_KEYS", "/run/workfort-adb/adbkey")
	out, err := Command(context.Background(), t.TempDir(), []string{"EXTRA=1"},
		`echo "$NEXUS_DEVICE_ADB|$ANDROID_SERIAL|$ADB_VENDOR_KEYS|$EXTRA"`).Output()
	if err != nil {
		t.Fatal(err)
	}
	if got, want := strings.TrimSpace(string(out)), "10.0.0.1:5555|10.0.0.1:5555||1"; got != want {
		t.Fatalf("bash env %q, want %q", got, want)
	}
}

func TestCommandHidesXAIKey(t *testing.T) {
	for _, k := range []string{"XAI_API_KEY", "XAI_API_KEY_FILE", "ADJUTANT_XAI_API_KEY", "ADJUTANT_XAI_API_KEY_FILE"} {
		t.Setenv(k, "xai-should-not-leak")
	}
	out, err := Command(context.Background(), t.TempDir(), []string{"EXTRA=1"}, "env").Output()
	if err != nil {
		t.Fatal(err)
	}
	if s := string(out); !strings.Contains(s, "EXTRA=1") || strings.Contains(s, "XAI_") || strings.Contains(s, "xai-should-not-leak") {
		t.Error("the bash tool sees an xAI key variable, or not its own")
	}
}
