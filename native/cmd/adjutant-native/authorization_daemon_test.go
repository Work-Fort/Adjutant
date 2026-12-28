// SPDX-License-Identifier: Apache-2.0

package main

import (
	"net/http"
	"strings"
	"testing"
)

const (
	policyV1      = "TEAM-POLICY-REV-1"
	policyV2      = "TEAM-POLICY-REV-2"
	revokedMarker = "REVOKED-CANARY-91"
)

func teamDoc(id, content string) map[string]string {
	return map[string]string{"ID": id, "Kind": "memory", "Title": "Doc " + id, "Content": content}
}

// authDaemon starts a runner whose team memory holds policy (doc "policy")
// and the canary (doc "secret"), and runs one turn.
func authDaemon(t *testing.T, env map[string]string) (*daemonHarness, *handoffHive) {
	t.Helper()
	h, hive, _ := handoffDaemon(t, env)
	hive.set(func() {
		hive.teamMemory = []map[string]string{teamDoc("policy", policyV1), teamDoc("secret", revokedMarker)}
	})
	h.start()
	h.work()
	if !strings.Contains(h.sent(0), revokedMarker) || !strings.Contains(h.sent(0), policyV1) {
		t.Fatalf("boot prompt lacks the team memory:\n%s", h.sent(0))
	}
	return h, hive
}

// requestsFrom returns the full conversations sent from request i on.
func (h *daemonHarness) requestsFrom(i int) []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string{}, h.convs[i:]...)
}

func isSummary(conv string) bool { return strings.Contains(conv, "record_summary") }

func TestCompactionSummarizesWithUpdatedPolicy(t *testing.T) {
	h, hive := authDaemon(t, refreshEnv)
	hive.set(func() {
		hive.teamMemory = []map[string]string{teamDoc("policy", policyV2), teamDoc("secret", revokedMarker)}
	})
	from := len(h.prompts())
	h.forceRefresh()
	summaries := 0
	for _, conv := range h.requestsFrom(from) {
		if strings.Contains(conv, policyV1) {
			t.Errorf("request carries the old policy:\n%s", conv)
		}
		if isSummary(conv) {
			summaries++
			if !strings.Contains(conv, policyV2) {
				t.Errorf("summary request lacks the new policy:\n%s", conv)
			}
		}
	}
	if summaries == 0 {
		t.Fatal("no compaction summary was requested")
	}
	h.sigterm(5e9)
}

func removeDoc(f *handoffHive)     { f.teamMemory = []map[string]string{teamDoc("policy", policyV2)} }
func disableMemory(f *handoffHive) { f.teamMemory, f.memoryOff = nil, true }
func rejectAgent(f *handoffHive)   { f.provStatus = http.StatusUnauthorized }
func hiveDown(f *handoffHive)      { f.provStatus = http.StatusServiceUnavailable }
func forbidAgent(f *handoffHive)   { f.provStatus = http.StatusForbidden }

// compactAfter revokes, runs a turn that compacts first and checks that no
// summary was requested and nothing revoked was sent.
func compactAfter(t *testing.T, revoke func(*handoffHive)) {
	h, hive := authDaemon(t, refreshEnv)
	hive.set(func() { revoke(hive) })
	from := len(h.prompts())
	h.forceRefresh()
	reqs := h.requestsFrom(from)
	if len(reqs) == 0 {
		t.Fatal("no burst request after the revocation")
	}
	for _, conv := range reqs {
		if isSummary(conv) {
			t.Errorf("a summary was requested after a revocation:\n%s", conv)
		}
		if strings.Contains(conv, revokedMarker) || strings.Contains(conv, policyV1) {
			t.Errorf("request carries revoked context:\n%s", conv)
		}
	}
	h.sigterm(5e9)
}

func TestCompactionAfterDocRevokedSendsNothingRevoked(t *testing.T) { compactAfter(t, removeDoc) }
func TestCompactionAfterMemoryDisabledSendsNothingRevoked(t *testing.T) {
	compactAfter(t, disableMemory)
}
func TestCompactionAfterAgentRejectedSendsNothingRevoked(t *testing.T) { compactAfter(t, rejectAgent) }

func TestRefreshFailureSendsNoSummary(t *testing.T) {
	h, hive := authDaemon(t, refreshEnv)
	hive.set(func() { hiveDown(hive) })
	from := len(h.prompts())
	h.forceRefresh() // proactive compaction fails closed: the turn stops
	if reqs := h.requestsFrom(from); len(reqs) != 0 {
		t.Fatalf("%d requests sent with unverified authorization: %q", len(reqs), reqs)
	}
	h.sigterm(5e9)
}

// handoffAfter revokes before a drain and checks that no handoff turn or
// summary was requested and no note was written.
func handoffAfter(t *testing.T, revoke func(*handoffHive)) {
	h, hive := authDaemon(t, nil)
	h.agentSaves(noteContent)
	h.fallsBackTo("FALLBACK-" + revokedMarker)
	hive.set(func() { revoke(hive) })
	from := len(h.prompts())
	h.drained()
	if reqs := h.requestsFrom(from); len(reqs) != 0 {
		t.Fatalf("%d handoff requests sent after a revocation: %q", len(reqs), reqs)
	}
	if note := hive.note(); note != "" {
		t.Fatalf("a handoff note was written: %q", note)
	}
	h.sigterm(5e9)
}

func TestHandoffSkippedAfterDocRevoked(t *testing.T)     { handoffAfter(t, removeDoc) }
func TestHandoffSkippedAfterMemoryDisabled(t *testing.T) { handoffAfter(t, disableMemory) }
func TestHandoffSkippedAfterAgentRejected(t *testing.T)  { handoffAfter(t, rejectAgent) }
func TestHandoffSkippedWhenRefreshFails(t *testing.T)    { handoffAfter(t, hiveDown) }

// The control: without a revocation the handoff turn runs.
func TestHandoffRunsWithoutRevocation(t *testing.T) {
	h, hive := authDaemon(t, nil)
	h.agentSaves(noteContent)
	h.drained()
	if hive.note() != noteContent {
		t.Fatalf("note %q", hive.note())
	}
	h.sigterm(5e9)
}

// resumeCompactionAfter leaves a handoff note (the canary noteContent)
// pending after a failed resume turn, revokes, and runs the retried resume
// turn, which compacts first. Neither that turn nor the next burst may carry
// the note or revoked context in any message, and the note is not resumed
// again after a restart.
func resumeCompactionAfter(t *testing.T, revoke func(*handoffHive)) {
	h, hive, _ := handoffDaemon(t, refreshEnv)
	hive.set(func() {
		hive.teamMemory = []map[string]string{teamDoc("policy", policyV1), teamDoc("secret", revokedMarker)}
	})
	hive.put(noteContent)
	h.failTurns(true)
	h.start()
	h.waitFor("failed resume turn", func() bool { return h.turnsDone() == 1 })
	h.requireSent(0, resumeMarker, noteContent, revokedMarker)
	h.failTurns(false)

	hive.set(func() { revoke(hive) })
	from := len(h.prompts())
	h.forceRefresh() // the retried resume turn: compaction first
	h.work()         // the next burst
	reqs := h.requestsFrom(from)
	if len(reqs) < 2 {
		t.Fatalf("%d requests after the revocation", len(reqs))
	}
	// The next burst may compact the authorized conversation again; no
	// request in any role may carry what was revoked.
	if isSummary(reqs[0]) {
		t.Errorf("a summary was requested after a revocation:\n%s", reqs[0])
	}
	for _, conv := range reqs {
		for _, canary := range []string{noteContent, "## Handoff Note", revokedMarker, policyV1} {
			if strings.Contains(conv, canary) {
				t.Errorf("request carries %q after the revocation:\n%s", canary, conv)
			}
		}
	}
	h.waitFor("note removal", func() bool { return hive.note() == "" })
	h.sigterm(5e9)

	// A later boot does not resume it either.
	hive.set(func() { hive.provStatus = 0 })
	from = len(h.prompts())
	h.start()
	h.work()
	for _, conv := range h.requestsFrom(from) {
		if strings.Contains(conv, noteContent) || strings.Contains(conv, resumeMarker) {
			t.Errorf("the revoked note was resumed after a restart:\n%s", conv)
		}
	}
	h.sigterm(5e9)
}

func TestPendingNoteDroppedWhenDocRevokedDuringResume(t *testing.T) {
	resumeCompactionAfter(t, removeDoc)
}
func TestPendingNoteDroppedWhenAgentForbiddenDuringResume(t *testing.T) {
	resumeCompactionAfter(t, forbidAgent)
}

// The handoff turn's own refresh passes, but the proactive compaction inside
// it finds the revocation: the turn is aborted there, with no further turn,
// summary or fallback request, and no note is written.
func TestHandoffAbortedWhenNestedCompactionFindsRevocation(t *testing.T) {
	h, hive, logs := handoffDaemon(t, refreshEnv)
	hive.set(func() {
		hive.teamMemory = []map[string]string{teamDoc("policy", policyV1), teamDoc("secret", revokedMarker)}
	})
	h.start()
	h.work()
	h.agentSaves(noteContent)
	h.fallsBackTo("FALLBACK-" + revokedMarker)
	// During the drain provisioning is fetched for the handoff prompt, then
	// by the handoff turn's refresh, then by its proactive compaction: only
	// the last sees the revocation.
	calls := 0
	hive.set(func() {
		hive.onProvision = func() {
			if calls++; calls == 3 {
				removeDoc(hive)
			}
		}
	})
	from := len(h.prompts())
	h.drained()
	if reqs := h.requestsFrom(from); len(reqs) != 0 {
		t.Fatalf("%d requests after the nested revocation: %q", len(reqs), reqs)
	}
	if note := hive.note(); note != "" {
		t.Fatalf("a handoff note was written: %q", note)
	}
	if !strings.Contains(logs.String(), "handoff turn aborted") {
		t.Fatalf("the handoff turn was not aborted by the nested compaction:\n%s", logs.String())
	}
	h.sigterm(5e9)
}

// A turn's text bundles a fresh message with the runner's notices (here a
// background job's result carrying a canary). When the compaction before it
// finds a revocation, the next request carries the raw fresh message only:
// neither the notice nor anything revoked.
func TestRevocationKeepsOnlyTheFreshMessageOfATurn(t *testing.T) {
	const noticeCanary, fresh = "NOTICE-CANARY-5e1", "FRESH-INPUT-77"
	h, hive := authDaemon(t, refreshEnv)
	h.hold()
	h.deliver("held.msg", "held-work")
	h.waitFor("held request", func() bool { return h.heldRequests() > 0 })
	id := h.startJob("echo " + noticeCanary)
	h.waitFor("saved notice", func() bool { return strings.Contains(h.savedJobs(), id) })
	h.deliver("fresh.msg", fresh)
	hive.set(func() { removeDoc(hive) })
	n := h.turnsDone()
	h.release()
	h.waitFor("next turn", func() bool { return h.turnsDone() >= n+2 })
	carrying := 0
	for _, conv := range h.requestsFrom(0) {
		if !strings.Contains(conv, fresh) {
			continue
		}
		carrying++
		if isSummary(conv) {
			t.Errorf("a summary was requested after the revocation:\n%s", conv)
		}
		for _, canary := range []string{noticeCanary, jobMarker, revokedMarker, policyV1} {
			if strings.Contains(conv, canary) {
				t.Errorf("request carries %q after the revocation:\n%s", canary, conv)
			}
		}
	}
	if carrying == 0 {
		t.Fatal("the fresh message was not sent")
	}
	h.sigterm(5e9)
}
