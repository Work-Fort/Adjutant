// SPDX-License-Identifier: Apache-2.0

package config

import (
	"errors"
	"strings"
	"testing"
)

func TestParseDispatchProfile(t *testing.T) {
	p, err := ParseDispatchProfile("")
	if p != nil || err != nil {
		t.Fatalf("empty env: %+v, %v", p, err)
	}
	for _, rt := range []string{"", "adjutant-native", "openai"} {
		raw := `{"account":"acct-b","runtime":"` + rt + `","model":"m","credential_ref":"key-b","profile_revision":3}`
		p, err := ParseDispatchProfile(raw, "openai")
		if err != nil || p.Runtime != RuntimeName || p.Account != "acct-b" || p.Model != "m" || p.CredentialRef != "key-b" || p.ProfileRevision != 3 {
			t.Fatalf("runtime %q: %+v, %v", rt, p, err)
		}
	}
	for name, raw := range map[string]string{
		"invalid JSON":       `{"account":`,
		"not an object":      `"acct-b"`,
		"null":               `null`,
		"empty":              `{}`,
		"trailing data":      `{"account":"a"} {}`,
		"wrong runtime":      `{"account":"a","runtime":"adjutant-acp"}`,
		"bad credential_ref": `{"account":"a","credential_ref":"../etc/passwd"}`,
	} {
		p, err := ParseDispatchProfile(raw, "openai")
		if p != nil || !errors.Is(err, ErrProfile) || !strings.Contains(err.Error(), DispatchProfileEnv) {
			t.Errorf("%s: %+v, %v", name, p, err)
		}
	}
}

func TestDispatchRuntime(t *testing.T) {
	for raw, want := range map[string]string{
		"":                "",
		`{"account":`:     "",
		`"adjutant-acp"`:  "",
		`{"account":"a"}`: "",
		`{"account":"a","runtime":" adjutant-acp "}`: "adjutant-acp",
		`{"runtime":"native"}`:                       "native",
	} {
		if got := DispatchRuntime(raw); got != want {
			t.Errorf("DispatchRuntime(%q) = %q, want %q", raw, got, want)
		}
	}
}
