// SPDX-License-Identifier: Apache-2.0

package flowclient_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The package, its fake Flow and cron's Flow client are the same in
// adjutant-acp, apart from the module path.
func TestSameAsACP(t *testing.T) {
	acp := filepath.Join("..", "..", "..", "acp", "internal")
	if _, err := os.Stat(acp); err != nil {
		t.Skip("adjutant-acp is not next to this module")
	}
	for _, name := range []string{
		"flowclient/client.go", "flowclient/schedules.go", "flowclient/wakes.go", "flowclient/flowclient_test.go",
		"flowclient/flowtest/flowtest.go", "cron/flow.go", "cron/flow_test.go",
	} {
		ours, err := os.ReadFile(filepath.Join("..", filepath.FromSlash(name)))
		if err != nil {
			t.Fatal(err)
		}
		theirs, err := os.ReadFile(filepath.Join(acp, filepath.FromSlash(name)))
		if err != nil {
			t.Fatal(err)
		}
		want := strings.ReplaceAll(string(theirs), "Adjutant/acp/", "Adjutant/openai/")
		if string(ours) != want {
			t.Errorf("%s differs from adjutant-acp; keep both copies the same", name)
		}
	}
}
