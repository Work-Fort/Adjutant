// SPDX-License-Identifier: Apache-2.0

package main

import (
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func (p *profileHive) serve(status int, memory string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.status, p.memory = status, memory
}

// restartDaemon runs a first turn on provisioning with memory MEM-OLD, then
// makes Hive answer with status and fails the next prompt, so that the
// runner has to restart the session while Hive refuses or is down.
func restartDaemon(t *testing.T, status int) *profileDaemon {
	t.Helper()
	d := newProfileDaemon(t, claudeProfile("opus-y", "claude", 4), map[string]string{"ADJUTANT_ACP_MODE": "claude"})
	d.hive.serve(0, "MEM-OLD")
	d.start()
	d.waitReady(4)
	d.turn("first")
	if p := d.prompts(); !strings.Contains(p[0], "MEM-OLD") {
		t.Fatalf("the first prompt lacks the boot memory: %q", p[0])
	}
	d.waitFor("the end of the first turn", func() bool { return d.turnsDone() >= 1 })
	d.hive.serve(status, "MEM-NEW")
	d.write("fail-prompt-once", "")
	d.deliverFrom("second.msg", "x", 2, "a", "agent", "second") // fails: the session is closed and must start again
	d.waitFor("the refused restart", func() bool {
		return strings.Contains(d.logs.String(), "not restarting the agent session")
	})
	return d
}

// requireNoStaleSession checks that the refused restart spawned no agent and
// sent no prompt after the prompts the runner had sent before (prompts).
func requireNoStaleSession(t *testing.T, d *profileDaemon, prompts int) {
	t.Helper()
	if d.starts() != 1 {
		t.Errorf("agent started %d times, want 1: a session started on the stale provisioning", d.starts())
	}
	if n := len(d.prompts()); n != prompts {
		t.Errorf("%d prompts, want %d (none after the refused restart)", n, prompts)
	}
}

func TestRestartAuthRejected(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			d := restartDaemon(t, status)
			if want := "hive rejected the agent's authorization"; !strings.Contains(d.logs.String(), want) {
				t.Errorf("log lacks %q", want)
			}
			// 403 is a revocation here, not the boot's missing scope.
			if strings.Contains(d.logs.String(), "falling back to /v1/agents/me") {
				t.Error("the restart fell back to /v1/agents/me")
			}
			// Another message does not start a session either.
			d.deliverFrom("third.msg", "x", 3, "a", "agent", "third")
			d.waitFor("the second refused restart", func() bool {
				return strings.Count(d.logs.String(), "not restarting the agent session") >= 2
			})
			// The profile poll before the second turn already saw the
			// rejection and closed the session: the second prompt was
			// never sent.
			requireNoStaleSession(t, d, 1)
		})
	}
}

func TestRestartHiveDown(t *testing.T) {
	for _, status := range []int{http.StatusServiceUnavailable, -1} {
		name := "down"
		if status > 0 {
			name = strconv.Itoa(status)
		}
		t.Run(name, func(t *testing.T) {
			d := restartDaemon(t, status)
			if want := "hive provisioning refresh failed on session restart"; !strings.Contains(d.logs.String(), want) {
				t.Errorf("log lacks %q", want)
			}
			requireNoStaleSession(t, d, 2)

			// Hive is back with new provisioning: the next session starts on it.
			d.hive.serve(0, "MEM-NEW")
			d.deliverFrom("third.msg", "x", 3, "a", "agent", "third")
			d.waitPrompts(3)
			d.waitReady(4)
			if d.starts() != 2 {
				t.Errorf("agent started %d times, want 2", d.starts())
			}
			p := d.prompts()
			last := p[len(p)-1]
			if !strings.Contains(last, "MEM-NEW") || strings.Contains(last, "MEM-OLD") {
				t.Errorf("the restarted session did not get the fresh provisioning: %q", last)
			}
		})
	}
}

// bootRetryDaemon fails the first session start of the boot (the agent
// refuses the model), then makes Hive answer with status. It returns once a
// retry was refused on that answer and the agent would start again.
func bootRetryDaemon(t *testing.T, status int) *profileDaemon {
	t.Helper()
	d := newProfileDaemon(t, claudeProfile("opus-y", "claude", 4), map[string]string{"ADJUTANT_ACP_MODE": "claude"})
	d.hive.serve(0, "MEM-OLD")
	d.write("refuse", "")
	d.start()
	d.waitError("Model not found")
	d.hive.serve(status, "MEM-NEW")
	// Retries are serial: once one refresh failed on status, every later
	// one does too, so no start is under way when the agent is fixed.
	before := strings.Count(d.logs.String(), "not starting the agent session")
	d.waitFor("a refused retry", func() bool {
		return strings.Count(d.logs.String(), "not starting the agent session") > before
	})
	if err := os.Remove(filepath.Join(d.root, "refuse")); err != nil {
		t.Fatal(err)
	}
	return d
}

// requireNoBootRetry checks that, while Hive refuses the refresh, the boot
// retries start no agent on the provisioning read before.
func requireNoBootRetry(t *testing.T, d *profileDaemon) {
	t.Helper()
	starts := d.starts()
	before := strings.Count(d.logs.String(), "not starting the agent session")
	d.waitFor("two more refused retries", func() bool {
		return strings.Count(d.logs.String(), "not starting the agent session") >= before+2
	})
	if d.starts() != starts || d.status().Ready {
		t.Fatalf("agent started %d times (want %d), ready %t: a boot retry started on the stale provisioning", d.starts(), starts, d.status().Ready)
	}
}

func TestBootRetryAuthRejected(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			d := bootRetryDaemon(t, status)
			requireNoBootRetry(t, d)
			if want := "hive rejected the agent's authorization"; !strings.Contains(d.logs.String(), want) {
				t.Errorf("log lacks %q", want)
			}
			if strings.Contains(d.logs.String(), "falling back to /v1/agents/me") {
				t.Error("the boot retry fell back to /v1/agents/me")
			}
		})
	}
}

func TestBootRetryHiveDown(t *testing.T) {
	for _, status := range []int{http.StatusServiceUnavailable, -1} {
		name := "down"
		if status > 0 {
			name = strconv.Itoa(status)
		}
		t.Run(name, func(t *testing.T) {
			d := bootRetryDaemon(t, status)
			requireNoBootRetry(t, d)
			if want := "hive provisioning refresh failed on session restart"; !strings.Contains(d.logs.String(), want) {
				t.Errorf("log lacks %q", want)
			}
			// Hive is back with new provisioning: the session starts on it.
			d.hive.serve(0, "MEM-NEW")
			d.waitReady(4)
			d.turn("first")
			p := d.prompts()
			if last := p[len(p)-1]; !strings.Contains(last, "MEM-NEW") || strings.Contains(last, "MEM-OLD") {
				t.Errorf("the session did not start on the fresh provisioning: %q", last)
			}
		})
	}
}

func (p *profileHive) handoffWrites() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return strings.Join(p.writes, " ")
}

// A 401 or 403 to the profile poll between turns revokes the handoff and
// closes the live session: the next message starts no session while Hive
// refuses, and once access is back the new session runs on fresh
// provisioning. No handoff note is written or deleted for the rest of the
// boot.
func TestReloadAuthRejectedClosesSession(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			d := newProfileDaemon(t, claudeProfile("opus-y", "claude", 4), map[string]string{"ADJUTANT_ACP_MODE": "claude"})
			d.hive.serve(0, "MEM-OLD")
			d.start()
			d.waitReady(4)
			d.turn("first")
			if p := d.prompts(); !strings.Contains(p[0], "MEM-OLD") {
				t.Fatalf("the first prompt lacks the boot memory: %q", p[0])
			}
			d.waitFor("the end of the first turn", func() bool { return d.turnsDone() >= 1 })

			d.hive.serve(status, "MEM-NEW")
			d.deliverFrom("second.msg", "x", 2, "a", "agent", "second")
			d.waitFor("the refused restart", func() bool {
				return strings.Contains(d.logs.String(), "not restarting the agent session")
			})
			if d.starts() != 1 || len(d.prompts()) != 1 {
				t.Fatalf("starts %d, prompts %d, want 1 and 1: a turn ran on the rejected session", d.starts(), len(d.prompts()))
			}
			if !strings.Contains(d.logs.String(), "no handoff note is saved for the rest of this boot") {
				t.Error("the rejected profile poll did not revoke the handoff")
			}

			d.hive.serve(0, "MEM-NEW")
			d.deliverFrom("third.msg", "x", 3, "a", "agent", "third")
			d.waitPrompts(2)
			if d.starts() != 2 {
				t.Errorf("agent started %d times, want 2", d.starts())
			}
			p := d.prompts()
			if last := p[len(p)-1]; !strings.Contains(last, "MEM-NEW") || strings.Contains(last, "MEM-OLD") {
				t.Errorf("the new session did not get the fresh provisioning: %q", last)
			}
			d.waitFor("the end of the last turn", func() bool { return d.turnsDone() >= 2 })
			d.requireDrainStarted()
			d.waitFor("the drain", func() bool { return strings.Contains(d.logs.String(), "drain") })
			d.sigterm(5 * time.Second)
			if w := d.hive.handoffWrites(); w != "" {
				t.Errorf("handoff writes after the revocation: %q", w)
			}
		})
	}
}

// A used (Done) handoff note left from the last boot is not deleted when Hive
// rejected the authorization before the note keeper opened, also once access
// is restored: no PUT or DELETE reaches Hive.
func TestBootRetryAuthRejectedKeepsUsedNote(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			d := newProfileDaemon(t, claudeProfile("opus-y", "claude", 4), map[string]string{"ADJUTANT_ACP_MODE": "claude"})
			d.hive.mu.Lock()
			d.hive.handoff = "USED-NOTE"
			d.hive.mu.Unlock()
			d.write("state/handoff-resume.json", `{"note_version":"nv-1","updated_at":"2026-12-15T06:00:01Z","attempts":1,"done":true}`)
			d.hive.serve(0, "MEM-OLD")
			d.write("refuse", "")
			d.start()
			d.waitError("Model not found")
			d.hive.serve(status, "MEM-NEW")
			before := strings.Count(d.logs.String(), "not starting the agent session")
			d.waitFor("a refused retry", func() bool {
				return strings.Count(d.logs.String(), "not starting the agent session") > before
			})
			if err := os.Remove(filepath.Join(d.root, "refuse")); err != nil {
				t.Fatal(err)
			}
			d.hive.serve(0, "MEM-NEW")
			d.waitReady(4)
			d.turn("first")
			d.waitFor("the end of the first turn", func() bool { return d.turnsDone() >= 1 })
			d.sigterm(5 * time.Second)
			if w := d.hive.handoffWrites(); w != "" {
				t.Errorf("handoff writes after the revocation: %q", w)
			}
		})
	}
}
