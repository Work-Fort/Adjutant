// SPDX-License-Identifier: Apache-2.0

package sharedhost

import (
	"context"
	"testing"
	"testing/synctest"

	"github.com/Work-Fort/Adjutant/native/internal/hold"
)

func (f *fixture) gatedHost(gate func(SessionKey) *hold.Gate) *Host {
	h := f.host()
	h.opts.Gate = gate
	return h
}

func setPause(g *hold.Gate, mode hold.PauseMode, revision, lastStop uint64) {
	g.SetHivePause(context.Background(), hold.HivePause{Paused: mode != "", Mode: mode, Revision: revision, LastEmergencyRevision: lastStop})
	synctest.Wait()
}

func TestSharedHostObeysHiveGlobalPauseAndEmergencyStop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFixture(t)
		gate := hold.New(hold.Options{Logf: t.Logf})
		h := f.gatedHost(func(SessionKey) *hold.Gate { return gate })
		both := []SessionKey{fortA, fortB}
		finish := make(chan struct{})
		for _, key := range both {
			f.models[key].onTurn = func(ctx context.Context, n int) error {
				if n%2 == 0 { // the turns without a stop end at once
					return nil
				}
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-finish:
					return nil
				}
			}
			f.deliver(h, key, "one")
		}
		synctest.Wait()

		// After the turn: the running turns finish, new events wait, and no
		// session falls asleep, which would take a turn for the note.
		setPause(gate, hold.PauseAfterTurn, 1, 0)
		for _, key := range both {
			f.deliver(h, key, "two")
		}
		close(finish)
		sleep()
		for _, key := range both {
			f.wantInputs(key, "body one")
			f.wantPending(key, "two")
			if n := f.models[key].summaryCount(); n != 0 {
				t.Fatalf("%d handoff summaries while paused", n)
			}
		}
		wantStats(t, h, 2, 0)
		finish = make(chan struct{})
		setPause(gate, "", 2, 0)
		for _, key := range both {
			f.wantInputs(key, "body one", "body two")
			f.wantPending(key)
		}

		// Emergency stop: the running turns end at once and are not run again
		// after the resume. What arrived in the pause never started: it runs.
		for _, key := range both {
			f.deliver(h, key, "three")
		}
		synctest.Wait()
		setPause(gate, hold.PauseImmediate, 3, 3)
		for _, key := range both {
			f.wantInputs(key, "body one", "body two", "body three")
			f.wantPending(key)
			f.deliver(h, key, "late")
		}
		sleep()
		wantStats(t, h, 2, 0)
		for _, key := range both {
			f.wantInputs(key, "body one", "body two", "body three")
			f.wantPending(key, "late")
		}
		setPause(gate, "", 4, 3)
		for _, key := range both {
			f.wantInputs(key, "body one", "body two", "body three", "body late")
			f.wantPending(key)
		}

		// A stop whose resume came first still cancels the turn from before it,
		// and the session goes on with new events only.
		for _, key := range both {
			f.deliver(h, key, "four")
		}
		synctest.Wait()
		setPause(gate, "", 6, 5)
		for _, key := range both {
			f.wantInputs(key, "body one", "body two", "body three", "body late", "body four")
			f.wantPending(key)
			f.deliver(h, key, "five")
		}
		synctest.Wait()
		for _, key := range both {
			f.wantInputs(key, "body one", "body two", "body three", "body late", "body four", "body five")
			f.wantPending(key)
		}
		closeHost(t, h)
	})
}

// A sleeping agent does not wake in a pause, and a pause of one Fort leaves the
// agents of the others alone.
func TestSharedHostPausePerFort(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFixture(t)
		gate := hold.New(hold.Options{Logf: t.Logf})
		h := f.gatedHost(func(key SessionKey) *hold.Gate {
			if key == fortA {
				return gate
			}
			return nil
		})
		setPause(gate, hold.PauseImmediate, 1, 1)
		f.deliver(h, fortA, "a")
		f.deliver(h, fortB, "b")
		synctest.Wait()
		f.wantInputs(fortB, "body b")
		f.wantInputs(fortA)
		f.wantWakes(fortA, 0)
		setPause(gate, "", 2, 1)
		f.wantInputs(fortA, "body a")
		f.wantWakes(fortA, 1)

		// Closing the host ends a session that waits.
		setPause(gate, hold.PauseAfterTurn, 3, 1)
		f.deliver(h, fortA, "c")
		synctest.Wait()
		closeHost(t, h)
		f.wantPending(fortA, "c")
	})
}
