// SPDX-License-Identifier: Apache-2.0

package main

import (
	"errors"
	"net/http"

	"github.com/Work-Fort/Adjutant/native/internal/hive"
)

// loadedContext is the Hive material a session has put into its conversation
// so far: the IDs of the role and memory documents it was provisioned with and
// whether Hive memory was on. A later provisioning that drops any of it means
// the conversation may hold material the agent may no longer see.
type loadedContext struct {
	docs   map[string]bool
	memory bool // memory was enabled at least once
}

// newLoadedContext records what prov provides.
func newLoadedContext(prov hive.ProvisioningResponse) *loadedContext {
	l := &loadedContext{docs: map[string]bool{}}
	l.add(prov)
	return l
}

// add records prov as loaded too.
func (l *loadedContext) add(prov hive.ProvisioningResponse) {
	for _, id := range provisionedDocIDs(prov) {
		l.docs[id] = true
	}
	if !prov.MemoryDisabled {
		l.memory = true
	}
}

// revokedBy reports whether refreshed takes back anything loaded: a document
// ID it no longer provides, or memory turned off after it was on.
func (l *loadedContext) revokedBy(refreshed hive.ProvisioningResponse) bool {
	if l.memory && refreshed.MemoryDisabled {
		return true
	}
	now := map[string]bool{}
	for _, id := range provisionedDocIDs(refreshed) {
		now[id] = true
	}
	for id := range l.docs {
		if !now[id] {
			return true
		}
	}
	return false
}

// provisionedDocIDs returns the IDs of the role and memory documents of prov.
func provisionedDocIDs(prov hive.ProvisioningResponse) []string {
	var ids []string
	add := func(docs []hive.Document) {
		for _, d := range docs {
			if d.ID != "" {
				ids = append(ids, d.ID)
			}
		}
	}
	for _, g := range prov.Roles {
		for _, c := range g.Chain {
			add(c.Documents)
		}
	}
	add(prov.Memory)
	add(prov.TeamMemory)
	add(prov.OrgMemory)
	add(prov.ProjectMemory)
	return ids
}

// authorizationRejected reports whether err is Hive refusing the agent's
// credential (HTTP 401 or 403): nothing loaded before can be shown any more.
func authorizationRejected(err error) bool {
	var he *hive.HTTPError
	return errors.As(err, &he) && (he.StatusCode == http.StatusUnauthorized || he.StatusCode == http.StatusForbidden)
}

// withoutHiveContext is prov with only the agent's identity: no roles, memory,
// base prompts or tool bindings. It is the prompt after Hive rejected the
// agent, when none of that can be verified.
func withoutHiveContext(prov hive.ProvisioningResponse) hive.ProvisioningResponse {
	return hive.ProvisioningResponse{Agent: prov.Agent, MemoryDisabled: true}
}
