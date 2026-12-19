// SPDX-License-Identifier: Apache-2.0

package shell

import (
	"context"
	"strings"
	"testing"
)

// The bash tool inherits the phone variables the runner sets at startup
// (internal/device).
func TestCommandPassesDeviceEnv(t *testing.T) {
	t.Setenv("NEXUS_DEVICE_ADB", "10.0.0.1:5555")
	t.Setenv("ANDROID_SERIAL", "10.0.0.1:5555")
	t.Setenv("ADB_VENDOR_KEYS", "/run/workfort-adb/adbkey")
	out, err := Command(context.Background(), t.TempDir(), []string{"EXTRA=1"},
		`echo "$NEXUS_DEVICE_ADB|$ANDROID_SERIAL|$ADB_VENDOR_KEYS|$EXTRA"`).Output()
	if err != nil {
		t.Fatal(err)
	}
	if got, want := strings.TrimSpace(string(out)), "10.0.0.1:5555|10.0.0.1:5555|/run/workfort-adb/adbkey|1"; got != want {
		t.Fatalf("bash env %q, want %q", got, want)
	}
}
