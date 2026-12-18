// SPDX-License-Identifier: Apache-2.0

package network

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

// The modules are separate, so each has its own copy of these files.
func TestSameAsInACPModule(t *testing.T) {
	acp := filepath.Join("..", "..", "..", "acp", "internal", "network")
	if _, err := os.Stat(acp); err != nil {
		t.Skip("the acp module is not here")
	}
	for _, name := range []string{"network.go", "redact.go", filepath.Join("networktest", "networktest.go")} {
		want, err := os.ReadFile(filepath.Join(acp, name))
		if err != nil {
			t.Fatal(err)
		}
		if got, err := os.ReadFile(name); err != nil || !bytes.Equal(got, want) {
			t.Errorf("%s differs from the acp module (%v)", name, err)
		}
	}
}
