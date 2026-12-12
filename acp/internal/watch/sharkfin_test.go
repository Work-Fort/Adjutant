// SPDX-License-Identifier: GPL-3.0-or-later

package watch

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestWaitOnceInvokesSharkfin(t *testing.T) {
	dir := t.TempDir()
	stub := filepath.Join(dir, "sharkfin")
	if err := os.WriteFile(stub, []byte("#!/bin/sh\nprintf '%s\\n' \"$*\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	stateDir := filepath.Join(dir, "state")
	out, err := WaitOnce(context.Background(), stub, 3*time.Second, stateDir)
	if err != nil {
		t.Fatalf("WaitOnce: %v", err)
	}
	if !strings.Contains(out, "--state-file "+filepath.Join(stateDir, "sharkfin-watch.state")) {
		t.Fatalf("unexpected args: %q", out)
	}
}
