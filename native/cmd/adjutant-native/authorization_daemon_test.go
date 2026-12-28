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
	h.forceRefresh() // compaction is deferred, the turn goes on
	reqs := h.requestsFrom(from)
	if len(reqs) == 0 {
		t.Fatal("the turn did not go on")
	}
	for _, conv := range reqs {
		if isSummary(conv) {
			t.Errorf("a summary was requested with unverified authorization:\n%s", conv)
		}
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
