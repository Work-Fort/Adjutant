// SPDX-License-Identifier: Apache-2.0

package main

import (
	"errors"
	"os"
	"testing"

	"github.com/Work-Fort/Adjutant/native/internal/privdrop"
	"github.com/Work-Fort/Adjutant/native/internal/toolsock"
)

func TestToolHelperDir(t *testing.T) {
	saved, savedReady := isolation, toolDirReady
	t.Cleanup(func() { isolation, toolDirReady = saved, savedReady })
	t.Setenv(toolsock.EnvPath, "")

	cases := []struct {
		name     string
		iso      privdrop.Result
		ready    bool
		want     string
		wantMode os.FileMode
	}{
		{"single UID", privdrop.Result{}, false, "/state", 0o600},
		{"split", privdrop.Result{Dropped: true}, true, toolsock.DefaultDir, 0o640},
		{"split without tool dir", privdrop.Result{Dropped: true}, false, "/state", 0o600},
		{"failed drop", privdrop.Result{Dropped: true, Err: errors.New("x")}, true, "/state", 0o600},
	}
	for _, c := range cases {
		isolation, toolDirReady = c.iso, c.ready
		if got := toolHelperDir("/state"); got != c.want {
			t.Errorf("%s: toolHelperDir = %q, want %q", c.name, got, c.want)
		}
		if got := toolFileMode(); got != c.wantMode {
			t.Errorf("%s: toolFileMode = %o, want %o", c.name, got, c.wantMode)
		}
	}
}

// Regression: serveToolSocket sets ADJUTANT_TOOLS_SOCKET when the socket
// opens, which happens before the workspace sync in persistent daemons. The
// helper directory must not move back to the private state directory then.
func TestToolHelperDirAfterSocketPathSet(t *testing.T) {
	saved, savedReady := isolation, toolDirReady
	t.Cleanup(func() { isolation, toolDirReady = saved, savedReady })
	isolation, toolDirReady = privdrop.Result{Dropped: true}, true
	for _, p := range []string{toolsock.DefaultDir + "/tools.sock", "/elsewhere/tools.sock"} {
		t.Setenv(toolsock.EnvPath, p)
		if got := toolHelperDir("/state"); got != toolsock.DefaultDir {
			t.Errorf("%s set: toolHelperDir = %q, want %q", p, got, toolsock.DefaultDir)
		}
		if got := toolFileMode(); got != 0o640 {
			t.Errorf("%s set: toolFileMode = %o, want 640", p, got)
		}
	}
}
