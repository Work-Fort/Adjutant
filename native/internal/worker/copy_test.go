// SPDX-License-Identifier: Apache-2.0

package worker

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

// The modules are separate, so each has its own copy of this package.
func TestSameAsInACPModule(t *testing.T) {
	acp := filepath.Join("..", "..", "..", "acp", "internal", "worker")
	if _, err := os.Stat(acp); err != nil {
		t.Skip("the acp module is not here")
	}
	for _, name := range []string{"worker.go", "worker_test.go", "handin.go", "handin_test.go", "template.go", "template_test.go", "attachments.go", "attachments_test.go"} {
		want, err := os.ReadFile(filepath.Join(acp, name))
		if err != nil {
			t.Fatal(err)
		}
		if got, err := os.ReadFile(name); err != nil || !bytes.Equal(got, want) {
			t.Errorf("%s differs from the acp module (%v)", name, err)
		}
	}
}
