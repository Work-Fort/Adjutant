// SPDX-License-Identifier: Apache-2.0

package config

import (
	"encoding/json"
	"fmt"
	"io"
	"reflect"
	"slices"
	"strings"
)

// DispatchProfileEnv holds the profile Flow chose for one ephemeral worker
// (multi-account routing). Only workers (FLOW_WORK_ITEM_ID set) use it; it
// then replaces the agent's Hive profile.
const DispatchProfileEnv = "ADJUTANT_DISPATCH_PROFILE_JSON"

// ParseDispatchProfile decodes raw, the value of DispatchProfileEnv, and
// checks it strictly: it returns nil, nil for an empty raw, and an error that
// wraps ErrProfile for invalid JSON, an empty profile, a runtime this binary
// does not serve or an invalid credential_ref. runtimes are the names, besides
// RuntimeAliases, under which this binary serves the profile's runtime; an empty
// runtime is this binary's. The returned profile names RuntimeName.
func ParseDispatchProfile(raw string, runtimes ...string) (*Profile, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	dec := json.NewDecoder(strings.NewReader(raw))
	var p Profile
	if err := dec.Decode(&p); err != nil {
		return nil, fmt.Errorf("%w: %s is not a JSON profile: %v", ErrProfile, DispatchProfileEnv, err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, fmt.Errorf("%w: %s has data after the profile", ErrProfile, DispatchProfileEnv)
	}
	if reflect.ValueOf(p).IsZero() { // also "null" or "{}"
		return nil, fmt.Errorf("%w: %s is an empty profile", ErrProfile, DispatchProfileEnv)
	}
	switch rt := strings.TrimSpace(p.Runtime); {
	case rt == "", IsRuntimeAlias(rt), slices.Contains(runtimes, rt):
		p.Runtime = RuntimeName
	default:
		return nil, fmt.Errorf("%w: %s names runtime %q, which %s does not serve", ErrProfile, DispatchProfileEnv, p.Runtime, RuntimeName)
	}
	if ref := strings.TrimSpace(p.CredentialRef); ref != "" && !credentialRefPattern.MatchString(ref) {
		return nil, fmt.Errorf("%w: %s has credential_ref %q, which must match %s", ErrProfile, DispatchProfileEnv, ref, credentialRefPattern)
	}
	return &p, nil
}

// DispatchRuntime returns the runtime that raw, the value of
// DispatchProfileEnv, names, or "" if it names none or is not valid JSON. The
// combined image hands over to that runtime before ParseDispatchProfile, which
// refuses the profile of another runtime.
func DispatchRuntime(raw string) string {
	var p struct {
		Runtime string `json:"runtime"`
	}
	if json.Unmarshal([]byte(raw), &p) != nil {
		return ""
	}
	return strings.TrimSpace(p.Runtime)
}
