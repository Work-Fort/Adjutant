// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"
	"net/http"
	"testing"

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
	got := withoutHiveContext(p)
	if got.Agent.Name != "agent" || !got.MemoryDisabled || len(provisionedDocIDs(got)) != 0 || len(got.BasePrompts) != 0 {
		t.Fatalf("%+v", got)
	}
}
