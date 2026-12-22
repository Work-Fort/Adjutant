// SPDX-License-Identifier: Apache-2.0

package jobs

import (
	"context"
	"errors"
	"testing"
	"time"

	adjutantv1 "github.com/Work-Fort/Proto/gen/go/workfort/adjutant/v1"

	"github.com/Work-Fort/Adjutant/native/internal/hold"
	"github.com/Work-Fort/Adjutant/native/internal/shell"
)

func TestHoldKillsBackgroundJobAndRefusesNewOnes(t *testing.T) {
	g := hold.New(hold.Options{Deadline: time.Second, Logf: t.Logf})
	shell.SetGate(g)
	t.Cleanup(func() { shell.SetGate(nil) })
	f := newFixture(t, nil)
	j := f.start("sleep 300 & setsid sleep 300 & wait")
	waitFor(t, "job running", func() bool { return f.state(j.ID) == Running })

	g.Latch(context.Background(), &adjutantv1.RunnerInterrupt{HoldId: "hld_1", Generation: 1})
	waitFor(t, "job ended", func() bool { return f.state(j.ID) != Running })

	if _, err := f.Start("", "true", 0); !errors.Is(err, hold.ErrLatched) {
		t.Fatalf("Start after the latch = %v, want ErrLatched", err)
	}
}
