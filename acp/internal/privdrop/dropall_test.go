// SPDX-License-Identifier: Apache-2.0

package privdrop

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"kernel.org/pub/linux/libs/security/libcap/cap"
)

// Run as root in CI, like TestDropAllThreads.
func TestDropAllForGood(t *testing.T) {
	if os.Getenv("ADJUTANT_PRIVDROP_CHILD") == "all" {
		if err := DropAll(1000, 1000); err != nil {
			println("drop:", err.Error())
			os.Exit(1)
		}
		if c, err := cap.FromText("cap_setuid=ep"); err != nil || c.SetProc() == nil {
			println("raised cap_setuid")
			os.Exit(1)
		}
		println("DROP-OK")
		os.Exit(0)
	}
	if os.Geteuid() != 0 {
		t.Skip("needs root (run in a container)")
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestDropAllForGood$", "-test.v")
	cmd.Env = append(os.Environ(), "ADJUTANT_PRIVDROP_CHILD=all")
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "DROP-OK") {
		t.Fatalf("child: %v\n%s", err, out)
	}
}

func TestCheckDroppedAll(t *testing.T) {
	good := strings.ReplaceAll(strings.ReplaceAll(goodStatus, "999", "1000"), "00000000000000e0", "0000000000000000")
	dir := t.TempDir()
	writeTask(t, dir, "10", good)
	if err := checkDroppedAll(dir, 1000, 1000); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{
		strings.Replace(good, "CapBnd:	0000000000000000", "CapBnd:	0000000000000001", 1),
		strings.Replace(good, "NoNewPrivs:	1", "NoNewPrivs:	0", 1),
		strings.Replace(good, "Uid:	1000", "Uid:	0", 1),
	} {
		writeTask(t, dir, "11", bad)
		if checkDroppedAll(dir, 1000, 1000) == nil {
			t.Errorf("accepted:\n%s", bad)
		}
	}
	if checkDroppedAll(filepath.Join(dir, "none"), 1000, 1000) == nil {
		t.Error("accepted without threads")
	}
}
