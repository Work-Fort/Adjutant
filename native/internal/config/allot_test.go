// SPDX-License-Identifier: Apache-2.0

package config

import (
	"encoding/json"
	"testing"
)

// ApplyProfile decodes and trims Hive's allot_account / allot_provider, keeps
// the Hive account apart, and clears them when a later profile has none.
func TestApplyProfileAllotSlugs(t *testing.T) {
	dir := t.TempDir()
	writeSecret(t, dir, "key", "k")
	env := map[string]string{"ADJUTANT_SECRETS_DIR": dir, "HIVE_URL": "http://hive.example.invalid"}
	cfg, err := parse(func(k string) (string, bool) { v, ok := env[k]; return v, ok })
	if err != nil {
		t.Fatal(err)
	}
	var p Profile
	if err := json.Unmarshal([]byte(`{"account":"novita","allot_account":" allot-slug ","allot_provider":" novita-api ","provider":"openai-compatible","base_url":"http://x/v1","credential_ref":"key","profile_revision":3}`), &p); err != nil {
		t.Fatal(err)
	}
	if err := cfg.ApplyProfile(&p); err != nil {
		t.Fatal(err)
	}
	if cfg.Account != "novita" || cfg.AllotAccount != "allot-slug" || cfg.AllotProvider != "novita-api" {
		t.Fatalf("account %q, allot %q/%q", cfg.Account, cfg.AllotAccount, cfg.AllotProvider)
	}
	if err := cfg.ApplyProfile(&Profile{Account: "novita", Provider: "openai-compatible", CredentialRef: "key", ProfileRevision: 4}); err != nil {
		t.Fatal(err)
	}
	if cfg.AllotAccount != "" || cfg.AllotProvider != "" {
		t.Fatalf("allot slugs kept: %q/%q", cfg.AllotAccount, cfg.AllotProvider)
	}
}

func TestParseDispatchProfileAllotSlugs(t *testing.T) {
	p, err := ParseDispatchProfile(`{"account":"acct-b","allot_account":"allot-b","allot_provider":"openai-team","credential_ref":"key-b"}`, "openai")
	if err != nil || p.Account != "acct-b" || p.AllotAccount != "allot-b" || p.AllotProvider != "openai-team" {
		t.Fatalf("%+v, %v", p, err)
	}
}
