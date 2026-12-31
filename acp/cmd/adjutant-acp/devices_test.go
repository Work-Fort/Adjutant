// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Work-Fort/Adjutant/acp/internal/device"
)

// fakeDevices records what run does with the lent phones.
type fakeDevices struct {
	opts             device.Options
	releases, closes atomic.Int32
}

func (f *fakeDevices) ReleaseIdle() { f.releases.Add(1) }
func (f *fakeDevices) Close()       { f.closes.Add(1) }

// noDevices keeps the tests away from the adb server of the host: the real
// controller takes its port.
func noDevices(context.Context, device.Options) deviceController { return &fakeDevices{} }

func useFakeDevices(t *testing.T) *fakeDevices {
	t.Helper()
	f := &fakeDevices{}
	start, recheck := startDevices, deviceRecheck
	t.Cleanup(func() { startDevices, deviceRecheck = start, recheck })
	startDevices = func(_ context.Context, o device.Options) deviceController {
		f.opts = o
		return f
	}
	deviceRecheck = 20 * time.Millisecond
	return f
}

// requireNoRelease fails if the phones are released within d.
func (f *fakeDevices) requireNoRelease(t *testing.T, during string, d time.Duration) {
	t.Helper()
	n := f.releases.Load()
	time.Sleep(d)
	if got := f.releases.Load(); got != n {
		t.Fatalf("the phones were released %d time(s) %s", got-n, during)
	}
}

func (f *fakeDevices) requireClosed(t *testing.T) {
	t.Helper()
	if n := f.closes.Load(); n != 1 {
		t.Fatalf("the device controller was closed %d times, want 1", n)
	}
	if !f.opts.OnDemand {
		t.Fatal("the phones are not connected on demand")
	}
}

// A persistent runner releases the phones when a turn ends, but neither during
// the turn nor while a background task that it left behind still runs.
func TestPersistentAgentReleasesADBWhenIdle(t *testing.T) {
	f := useFakeDevices(t)
	h := newDaemon(t, map[string]string{"ADJUTANT_ACP_MODE": "claude", "ANTHROPIC_API_KEY": "test"})
	h.start()

	h.hold()
	h.deliver("1.msg", "use the phone")
	h.waitPrompts(1)
	f.requireNoRelease(t, "during a turn", 200*time.Millisecond)
	during := f.releases.Load()
	h.release()
	h.waitFor("the release after the turn", func() bool { return f.releases.Load() > during })

	h.hold()
	h.deliver("2.msg", "use it in the background")
	h.waitPrompts(2)
	h.emit(`{"sessionUpdate":"async_task_spawned","asyncTaskId":"b1","taskType":"shell","name":"adb logcat"}`)
	h.waitFor("the task", func() bool { return statusJSON(t)["background_task_count"] == float64(1) })
	during = f.releases.Load()
	h.release()
	h.waitFor("the end of the turn", func() bool { return h.turnsDone() == 2 })
	f.requireNoRelease(t, "while a background task ran", 300*time.Millisecond)
	if f.releases.Load() != during {
		t.Fatal("the phones were released at the end of a turn with a background task")
	}
	// Its end comes without a message or a turn.
	h.emit(`{"sessionUpdate":"async_task_state_update","asyncTaskId":"b1","state":"completed"}`)
	h.waitFor("the release after the task", func() bool { return f.releases.Load() > during })

	h.sigterm(5 * time.Second)
	f.requireClosed(t)
}

// A drained runner waits to be replaced; it must not keep a phone meanwhile.
func TestDrainedAgentReleasesADB(t *testing.T) {
	f := useFakeDevices(t)
	h := startDaemon(t, nil)
	h.hold()
	h.deliver("1.msg", "use the phone")
	h.waitPrompts(1)
	during := f.releases.Load()
	h.requireDrainStarted()
	h.release()
	h.waitStatus("drained")
	if f.releases.Load() == during {
		t.Fatal("the drained runner kept the phones")
	}
	h.sigterm(5 * time.Second)
}

// A worker keeps its phones from one turn to the next and lets go of them when
// it exits, also when it fails.
func TestWorkerReleasesADBOnExit(t *testing.T) {
	for _, tc := range []struct {
		name, mode     string
		code, prompts  int
		hooks, lastLog string
	}{
		{"handed in after a reminder", "second", 0, 2, "ok ok", handedInLog},
		{"never handed in", "never", 1, 6, "ok ok ok ok ok ok", "NOT handed in"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := useFakeDevices(t)
			requireWorker(t, newWorkerHarness(t, tc.mode, nil), tc.code, tc.prompts, tc.hooks, tc.lastLog)
			if n := f.releases.Load(); n != 0 {
				t.Errorf("the worker released its phones %d time(s) before its exit", n)
			}
			f.requireClosed(t)
		})
	}
}
