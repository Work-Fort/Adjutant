// SPDX-License-Identifier: Apache-2.0

package hold_test

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

// The modules are separate, so each has its own copy of this package; only the
// module path of the imports differs.
func TestSameAsInACPModule(t *testing.T) {
	acp := filepath.Join("..", "..", "..", "acp", "internal", "hold")
	if _, err := os.Stat(acp); err != nil {
		t.Skip("the acp module is not here")
	}
	files, err := filepath.Glob(filepath.Join(acp, "*.go"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no files in the acp module (%v)", err)
	}
	for _, file := range files {
		name := filepath.Base(file)
		want, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		want = bytes.ReplaceAll(want, []byte("Adjutant/acp/internal"), []byte("Adjutant/native/internal"))
		if got, err := os.ReadFile(name); err != nil || !bytes.Equal(got, want) {
			t.Errorf("%s differs from the acp module (%v)", name, err)
		}
	}
}
