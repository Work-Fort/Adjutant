// SPDX-License-Identifier: Apache-2.0

package websearch

import (
	"os"
	"path/filepath"
	"testing"
)

// The modules are separate, so each has its own copy of this package. Both
// copies must be the same.
func TestSameAsInACPModule(t *testing.T) {
	acp := filepath.Join("..", "..", "..", "acp", "internal", "websearch")
	if _, err := os.Stat(acp); err != nil {
		t.Skip("the acp module is not here")
	}
	for _, name := range []string{"websearch.go", "brave.go", "binding.go", "wire.go", "websearch_test.go", "binding_test.go"} {
		want, err := os.ReadFile(filepath.Join(acp, name))
		if err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != string(want) {
			t.Errorf("%s differs from the acp module", name)
		}
	}
}
