// SPDX-License-Identifier: Apache-2.0

package watch

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestWaitOnceInvokesWatchAndRespectsStateFile(t *testing.T) {
	dir := t.TempDir()
	stub := filepath.Join(dir, "sharkfin")
	script := "#!/bin/sh\nprintf '[#test#1] stub (agent): %s\\n' \"$*\"\n"
	if err := os.WriteFile(stub, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	stateDir := filepath.Join(dir, "state")
	out, err := WaitOnce(context.Background(), stub, 3*time.Second, stateDir)
	if err != nil {
		t.Fatalf("WaitOnce: %v", err)
	}
	if !strings.Contains(out, "--format json") {
		t.Fatalf("missing JSON flag: %q", out)
	}
	if !strings.Contains(out, "watch --once --burst 3s --state-file "+filepath.Join(stateDir, "sharkfin-watch.state")) {
		t.Fatalf("unexpected sharkfin args: %q", out)
	}
}
