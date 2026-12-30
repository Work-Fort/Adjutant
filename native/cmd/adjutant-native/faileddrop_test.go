// SPDX-License-Identifier: Apache-2.0

package main

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Work-Fort/Adjutant/native/internal/privdrop"
)

// After a failed drop the runner exits without starting anything, also when there
// is a work item it could report to.
func TestFailedDropStartsNothing(t *testing.T) {
	t.Cleanup(func() { isolation = privdrop.Result{} })
	isolation = privdrop.Result{Err: errors.New("test")}
	started := filepath.Join(t.TempDir(), "started")
	flow := filepath.Join(t.TempDir(), "flow")
	if err := os.WriteFile(flow, []byte("#!/bin/sh\ntouch '"+started+"'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ADJUTANT_FLOW_BIN", flow)
	t.Setenv("PATH", filepath.Dir(flow)+":"+os.Getenv("PATH"))
	for _, item := range []string{"", "wi_1"} {
		t.Setenv("FLOW_WORK_ITEM_ID", item)
		if code := run(nil, strings.NewReader(""), io.Discard); code != 1 {
			t.Errorf("exit %d after a failed drop", code)
		}
	}
	if _, err := os.Stat(started); err == nil {
		t.Error("a program was started after a failed drop")
	}
}
