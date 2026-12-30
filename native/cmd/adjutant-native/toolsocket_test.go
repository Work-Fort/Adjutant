// SPDX-License-Identifier: Apache-2.0

package main

import (
	"errors"
	"testing"

	"github.com/Work-Fort/Adjutant/native/internal/privdrop"
	"github.com/Work-Fort/Adjutant/native/internal/toolsock"
)

func TestGitHelperDir(t *testing.T) {
	saved, savedReady := isolation, toolDirReady
	t.Cleanup(func() { isolation, toolDirReady = saved, savedReady })
	t.Setenv(toolsock.EnvPath, "")

	cases := []struct {
		name  string
		iso   privdrop.Result
		ready bool
		want  string
	}{
		{"single UID", privdrop.Result{}, false, "/state"},
		{"split", privdrop.Result{Dropped: true}, true, toolsock.DefaultDir},
		{"split without tool dir", privdrop.Result{Dropped: true}, false, "/state"},
		{"failed drop", privdrop.Result{Dropped: true, Err: errors.New("x")}, true, "/state"},
	}
	for _, c := range cases {
		isolation, toolDirReady = c.iso, c.ready
		if got := gitHelperDir("/state"); got != c.want {
			t.Errorf("%s: gitHelperDir = %q, want %q", c.name, got, c.want)
		}
	}
	isolation, toolDirReady = privdrop.Result{Dropped: true}, true
	t.Setenv(toolsock.EnvPath, "/elsewhere/tools.sock")
	if got := gitHelperDir("/state"); got != "/state" {
		t.Errorf("explicit socket path: gitHelperDir = %q, want /state", got)
	}
}
