// SPDX-License-Identifier: Apache-2.0

package loop

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	adjutantv1 "github.com/Work-Fort/Proto/gen/go/workfort/adjutant/v1"

	"github.com/Work-Fort/Adjutant/native/internal/hold"
	"github.com/Work-Fort/Adjutant/native/internal/shell"
)

func TestHoldKillsLongBashToolWithDescendantsAndRefusesNext(t *testing.T) {
	g := hold.New(hold.Options{Deadline: time.Second, Logf: t.Logf})
	shell.SetGate(g)
	t.Cleanup(func() { shell.SetGate(nil) })
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "pids")
	bash := defaultBashExecutor(dir, time.Hour, 0, nil)

	out := make(chan string, 1)
	go func() {
		out <- bash(context.Background(), `echo $$ >>`+pidFile+`; sleep 300 & echo $! >>`+pidFile+`; setsid sh -c 'sleep 300' & echo $! >>`+pidFile+`; wait`)
	}()
	var pids []int
	for deadline := time.Now().Add(5 * time.Second); len(pids) < 3; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("tool did not start")
		}
		b, _ := os.ReadFile(pidFile)
		pids = pids[:0]
		for _, f := range strings.Fields(string(b)) {
			if n, err := strconv.Atoi(f); err == nil {
				pids = append(pids, n)
			}
		}
	}
	g.Latch(context.Background(), &adjutantv1.RunnerInterrupt{HoldId: "hld_1", Generation: 1})
	select {
	case <-out:
	case <-time.After(5 * time.Second):
		t.Fatal("tool not killed")
	}
	for _, pid := range pids {
		if b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat"); err == nil && !strings.Contains(string(b), ") Z ") {
			t.Errorf("pid %d survived", pid)
		}
	}
	// A tool launch about to start is refused after the latch.
	marker := filepath.Join(dir, "ran")
	res := bash(context.Background(), "touch "+marker)
	if !strings.Contains(res, "admission is closed") {
		t.Errorf("result = %q, want the latch refusal", res)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("tool ran after the latch")
	}
}
