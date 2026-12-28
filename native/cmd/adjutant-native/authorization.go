// SPDX-License-Identifier: Apache-2.0

package main

import (
	"errors"
	"net/http"

	"github.com/Work-Fort/Adjutant/native/internal/hive"
)

// loadedContext is the Hive material a session has put into its conversation
// so far: its role and memory documents, base prompts and current assignment
// (as keys, see provisionedContext) and whether Hive memory was on. A later
// provisioning that drops any of it means the conversation may hold material
// the agent may no longer see.
type loadedContext struct {
	keys   map[string]bool
	memory bool // memory was enabled at least once
}

// newLoadedContext records what prov provides.
func newLoadedContext(prov hive.ProvisioningResponse) *loadedContext {
	l := &loadedContext{keys: map[string]bool{}}
	l.add(prov)
	return l
}

// add records prov as loaded too.
func (l *loadedContext) add(prov hive.ProvisioningResponse) {
	for _, k := range provisionedContext(prov) {
		l.keys[k] = true
	}
	if !prov.MemoryDisabled {
		l.memory = true
	}
}

// revokedBy reports whether refreshed takes back anything loaded: a document,
// base prompt or assignment it no longer provides, or memory turned off after
// it was on.
func (l *loadedContext) revokedBy(refreshed hive.ProvisioningResponse) bool {
	if l.memory && refreshed.MemoryDisabled {
		return true
	}
	now := map[string]bool{}
	for _, k := range provisionedContext(refreshed) {
		now[k] = true
	}
	for k := range l.keys {
		if !now[k] {
			return true
		}
	}
	return false
}

// provisionedContext returns a key for every piece of Hive material prov puts
// into the system prompt: each role and memory document ("doc:<id>"), each
// base prompt ("base_prompt:<id>", by name without an ID) and the current
// assignment ("assignment:<project>/<role>/<workflow>"). A renewed lease keeps
// the assignment key; another workflow, role or project replaces it.
func provisionedContext(prov hive.ProvisioningResponse) []string {
	var keys []string
	add := func(docs []hive.Document) {
		for _, d := range docs {
			if d.ID != "" {
				keys = append(keys, "doc:"+d.ID)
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
	for _, bp := range prov.BasePrompts {
		switch {
		case bp.ID != "":
			keys = append(keys, "base_prompt:"+bp.ID)
		case bp.Name != "":
			keys = append(keys, "base_prompt_name:"+bp.Name)
		}
	}
	if a := prov.CurrentAssignment; a != nil {
		keys = append(keys, "assignment:"+a.Project+"/"+a.Role+"/"+a.WorkflowID)
	}
	return keys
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
