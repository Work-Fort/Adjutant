// SPDX-License-Identifier: Apache-2.0

package flowclient_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The package, its fake Flow, cron's Flow client, clientcert, the hold client and status reporter, protoread, and the mTLS
// test helpers are the same in adjutant-acp, apart from the module path.
func TestSameAsACP(t *testing.T) {
	acp := filepath.Join("..", "..", "..", "acp", "internal")
	if _, err := os.Stat(acp); err != nil {
		t.Skip("adjutant-acp is not next to this module")
	}
	for _, name := range []string{
		"flowclient/trace.go", "flowclient/trace_test.go",
		"flowclient/client.go", "flowclient/schedules.go", "flowclient/attachments.go", "flowclient/attachments_test.go", "flowclient/wakes.go", "flowclient/flowclient_test.go",
		"flowclient/flowtest/flowtest.go", "flowclient/reload_test.go", "cron/flow.go", "cron/flow_test.go",
		"clientcert/clientcert.go", "clientcert/clientcert_test.go", "tlstest/mtls.go",
		"holdclient/holdclient.go", "holdclient/holdclient_test.go",
		"hold/hold.go", "hold/proto.go", "hold/follow.go", "hold/store.go", "hold/store_test.go", "hold/hold_test.go", "watch/handin.go", "watch/handin_test.go",
		"holdclient/status.go", "holdclient/status_test.go",
		"idle/idle.go", "idle/idle_test.go", "idle/sleep.go", "idle/sleep_test.go",
		"protoread/protoread.go", "protoread/protoread_test.go",
	} {
		ours, err := os.ReadFile(filepath.Join("..", filepath.FromSlash(name)))
		if err != nil {
			t.Fatal(err)
		}
		theirs, err := os.ReadFile(filepath.Join(acp, filepath.FromSlash(name)))
		if err != nil {
			t.Fatal(err)
		}
		want := strings.ReplaceAll(string(theirs), "Adjutant/acp/", "Adjutant/native/")
		if string(ours) != want {
			t.Errorf("%s differs from adjutant-acp; keep both copies the same", name)
		}
	}
}
