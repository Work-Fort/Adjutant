// SPDX-License-Identifier: Apache-2.0

package workrecord

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

// The modules are separate, so each has its own copy of this package.
func TestSameAsInACPModule(t *testing.T) {
	acp := filepath.Join("..", "..", "..", "acp", "internal", "workrecord")
	if _, err := os.Stat(acp); err != nil {
		t.Skip("the acp module is not here")
	}
	for _, name := range []string{"workrecord.go", "workrecord_test.go", "filter.go", "filter_test.go", "push.go", "shell.go", "template_test.go"} {
		want, err := os.ReadFile(filepath.Join(acp, name))
		if err != nil {
			t.Fatal(err)
		}
		if got, err := os.ReadFile(name); err != nil || !bytes.Equal(got, want) {
			t.Errorf("%s differs from the acp module (%v)", name, err)
		}
	}
}
