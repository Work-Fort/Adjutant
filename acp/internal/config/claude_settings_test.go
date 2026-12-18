// SPDX-License-Identifier: Apache-2.0

package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestClaudeSettingsOverlay(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	good := write("good.json", "\n{\"attribution\":{\"commit\":\"file\"}}\n")
	array := write("array.json", `[1,2]`)
	invalid := write("invalid.json", `{"a":`)

	cases := []struct {
		name    string
		env     map[string]string
		want    string // attribution.commit, "" = no overlay
		wantErr bool
	}{
		{name: "unset"},
		{name: "inline", env: map[string]string{ClaudeSettingsJSONEnv: `{"attribution":{"commit":"inline"}}`}, want: "inline"},
		{name: "file", env: map[string]string{ClaudeSettingsJSONFileEnv: good}, want: "file"},
		{name: "inline wins", env: map[string]string{ClaudeSettingsJSONEnv: `{"attribution":{"commit":"inline"}}`, ClaudeSettingsJSONFileEnv: good}, want: "inline"},
		{name: "inline wins over unreadable file", env: map[string]string{ClaudeSettingsJSONEnv: `{"attribution":{"commit":"inline"}}`, ClaudeSettingsJSONFileEnv: filepath.Join(dir, "missing")}, want: "inline"},
		{name: "invalid inline", env: map[string]string{ClaudeSettingsJSONEnv: `{nope`}, wantErr: true},
		{name: "inline array", env: map[string]string{ClaudeSettingsJSONEnv: `["x"]`}, wantErr: true},
		{name: "inline string", env: map[string]string{ClaudeSettingsJSONEnv: `"x"`}, wantErr: true},
		{name: "inline null", env: map[string]string{ClaudeSettingsJSONEnv: `null`}, wantErr: true},
		{name: "unreadable file", env: map[string]string{ClaudeSettingsJSONFileEnv: filepath.Join(dir, "missing")}, wantErr: true},
		{name: "file array", env: map[string]string{ClaudeSettingsJSONFileEnv: array}, wantErr: true},
		{name: "file invalid", env: map[string]string{ClaudeSettingsJSONFileEnv: invalid}, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := LoadFromEnv(func(k string) string { return tc.env[k] })
			if err != nil {
				t.Fatalf("an unusable overlay must not fail the config: %v", err)
			}
			if (cfg.ClaudeSettingsOverlayErr != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr %v", cfg.ClaudeSettingsOverlayErr, tc.wantErr)
			}
			if tc.want == "" {
				if cfg.ClaudeSettingsOverlay != nil {
					t.Fatalf("overlay = %#v, want none", cfg.ClaudeSettingsOverlay)
				}
				return
			}
			attr, _ := cfg.ClaudeSettingsOverlay["attribution"].(map[string]any)
			if attr["commit"] != tc.want {
				t.Fatalf("overlay = %#v", cfg.ClaudeSettingsOverlay)
			}
		})
	}
}
