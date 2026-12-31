// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Work-Fort/Adjutant/native/internal/device"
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
	h := startDaemon(t, nil)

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
	end := filepath.Join(t.TempDir(), "end")
	h.startJob("until [ -e '" + end + "' ]; do sleep 0.05; done")
	during = f.releases.Load()
	h.release()
	h.waitFor("the end of the turn", func() bool { return h.turnsDone() == 2 })
	f.requireNoRelease(t, "while a background job ran", 300*time.Millisecond)
	if f.releases.Load() != during {
		t.Fatal("the phones were released at the end of a turn with a background job")
	}
	if err := os.WriteFile(end, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	h.waitFor("the release after the job", func() bool { return f.releases.Load() > during })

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
		name               string
		handIn, code, runs int
	}{
		{"handed in after a reminder", 2, 0, 2},
		{"never handed in", 0, 1, 6},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := useFakeDevices(t)
			w, code, _, logs := runItemWorker(t, nil, func(n int, setStep func(string), rw http.ResponseWriter, r *http.Request) {
				if f.closes.Load() != 0 {
					t.Error("the device controller was closed before the worker's exit")
				}
				handInOn(tc.handIn)(n, setStep, rw, r)
			})
			if code != tc.code || len(w.prompts) != tc.runs {
				t.Fatalf("exit code %d after %d turns; log:\n%s", code, len(w.prompts), logs)
			}
			if n := f.releases.Load(); n != 0 {
				t.Errorf("the worker released its phones %d time(s) before its exit", n)
			}
			f.requireClosed(t)
		})
	}
}
