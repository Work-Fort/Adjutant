// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/Work-Fort/Adjutant/native/internal/hive"
)

func provWith(memoryDisabled bool, ids ...string) hive.ProvisioningResponse {
	p := hive.ProvisioningResponse{MemoryDisabled: memoryDisabled}
	for _, id := range ids {
		p.TeamMemory = append(p.TeamMemory, hive.Document{ID: id, Content: "doc " + id})
	}
	p.Roles = []hive.ProvisioningRoleGroup{{Chain: []hive.ProvisioningChainEntry{{Documents: []hive.Document{{ID: "role-doc"}}}}}}
	return p
}

func TestLoadedContextRevocation(t *testing.T) {
	for _, tc := range []struct {
		name      string
		refreshed hive.ProvisioningResponse
		revoked   bool
	}{
		{"unchanged", provWith(false, "a", "b"), false},
		{"updated or added", provWith(false, "a", "b", "c"), false},
		{"document dropped", provWith(false, "a"), true},
		{"memory disabled", provWith(true, "a", "b"), true},
		{"role document dropped", hive.ProvisioningResponse{TeamMemory: provWith(false, "a", "b").TeamMemory}, true},
		{"provisioning scope lost (identity only)", hive.ProvisioningResponse{Agent: hive.AgentIdentity{Name: "x"}}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := newLoadedContext(provWith(false, "a", "b"))
			if got := l.revokedBy(tc.refreshed); got != tc.revoked {
				t.Fatalf("revoked %v, want %v", got, tc.revoked)
			}
		})
	}
}

func TestLoadedContextTracksBasePromptsAndAssignment(t *testing.T) {
	base := func() hive.ProvisioningResponse {
		p := provWith(false, "a")
		p.BasePrompts = []hive.ProvisioningBasePrompt{{ID: "bp1", Content: "rule"}, {Name: "unnamed-id", Content: "rule"}}
		p.CurrentAssignment = &hive.CurrentAssignment{Role: "dev", Project: "p", WorkflowID: "wf1", LeaseExpiresAt: time.Unix(100, 0)}
		return p
	}
	for _, tc := range []struct {
		name    string
		change  func(*hive.ProvisioningResponse)
		revoked bool
	}{
		{"unchanged", func(*hive.ProvisioningResponse) {}, false},
		{"base prompt updated", func(p *hive.ProvisioningResponse) { p.BasePrompts[0].Content = "new rule" }, false},
		{"base prompt added", func(p *hive.ProvisioningResponse) {
			p.BasePrompts = append(p.BasePrompts, hive.ProvisioningBasePrompt{ID: "bp2"})
		}, false},
		{"lease renewed", func(p *hive.ProvisioningResponse) { p.CurrentAssignment.LeaseExpiresAt = time.Unix(200, 0) }, false},
		{"base prompt dropped", func(p *hive.ProvisioningResponse) { p.BasePrompts = p.BasePrompts[1:] }, true},
		{"base prompt without ID dropped", func(p *hive.ProvisioningResponse) { p.BasePrompts = p.BasePrompts[:1] }, true},
		{"assignment ended", func(p *hive.ProvisioningResponse) { p.CurrentAssignment = nil }, true},
		{"assignment moved to another workflow", func(p *hive.ProvisioningResponse) { p.CurrentAssignment.WorkflowID = "wf2" }, true},
		{"assignment role changed", func(p *hive.ProvisioningResponse) { p.CurrentAssignment.Role = "lead" }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := newLoadedContext(base())
			refreshed := base()
			tc.change(&refreshed)
			if got := l.revokedBy(refreshed); got != tc.revoked {
				t.Fatalf("revoked %v, want %v", got, tc.revoked)
			}
		})
	}
}

func TestLoadedContextRemembersEverySeenDocument(t *testing.T) {
	l := newLoadedContext(provWith(false, "a"))
	l.add(provWith(false, "a", "b"))
	if !l.revokedBy(provWith(false, "a")) {
		t.Fatal("dropping a document added by a refresh is not a revocation")
	}
}

func TestAuthorizationRejected(t *testing.T) {
	for code, want := range map[int]bool{
		http.StatusUnauthorized:       true,
		http.StatusForbidden:          true,
		http.StatusServiceUnavailable: false,
	} {
		err := fmt.Errorf("fetch: %w", &hive.HTTPError{StatusCode: code})
		if got := authorizationRejected(err); got != want {
			t.Fatalf("%d: %v", code, got)
		}
	}
	if authorizationRejected(fmt.Errorf("dial: refused")) {
		t.Fatal("transport error counted as rejection")
	}
}

func TestWithoutHiveContextDropsAllMaterial(t *testing.T) {
	p := provWith(false, "a")
	p.Agent.Name = "agent"
	p.BasePrompts = []hive.ProvisioningBasePrompt{{ID: "bp", Content: "x"}}
	p.CurrentAssignment = &hive.CurrentAssignment{Role: "dev", WorkflowID: "wf"}
	got := withoutHiveContext(p)
	if got.Agent.Name != "agent" || !got.MemoryDisabled || len(provisionedContext(got)) != 0 || len(got.BasePrompts) != 0 {
		t.Fatalf("%+v", got)
	}
}
