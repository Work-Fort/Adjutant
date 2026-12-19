// SPDX-License-Identifier: Apache-2.0

package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// ApplyProfile decodes and trims Hive's allot_account / allot_provider, keeps
// the Hive account apart, and clears them when a later profile has none.
func TestApplyProfileAllotSlugs(t *testing.T) {
	tools := t.TempDir()
	bin := filepath.Join(tools, "bin", "copilot")
	if err := os.MkdirAll(filepath.Dir(bin), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := loadCopilot(t, map[string]string{"ADJUTANT_TOOLS_DIR": tools})
	var p Profile
	if err := json.Unmarshal([]byte(`{"account":"copilot-main","allot_account":" allot-slug ","allot_provider":" github-copilot-pro ","harness":"copilot","profile_revision":3}`), &p); err != nil {
		t.Fatal(err)
	}
	if err := cfg.ApplyProfile(&p); err != nil {
		t.Fatalf("ApplyProfile: %v", err)
	}
	if cfg.Account != "copilot-main" || cfg.AllotAccount != "allot-slug" || cfg.AllotProvider != "github-copilot-pro" {
		t.Fatalf("account %q, allot %q/%q", cfg.Account, cfg.AllotAccount, cfg.AllotProvider)
	}
	if err := cfg.ApplyProfile(&Profile{Account: "copilot-main", Harness: "copilot", ProfileRevision: 4}); err != nil {
		t.Fatalf("ApplyProfile: %v", err)
	}
	if cfg.AllotAccount != "" || cfg.AllotProvider != "" {
		t.Fatalf("allot slugs kept: %q/%q", cfg.AllotAccount, cfg.AllotProvider)
	}
}

func TestParseDispatchProfileAllotSlugs(t *testing.T) {
	p, err := ParseDispatchProfile(`{"account":"acct-b","allot_account":"allot-b","allot_provider":"anthropic-max","credential_ref":"key-b"}`, "acp")
	if err != nil || p.Account != "acct-b" || p.AllotAccount != "allot-b" || p.AllotProvider != "anthropic-max" {
		t.Fatalf("%+v, %v", p, err)
	}
}
