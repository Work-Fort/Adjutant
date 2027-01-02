// SPDX-License-Identifier: Apache-2.0

package auth

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const grokScope = "https://auth.x.ai::client"

func grokFile(access, refresh string, expires time.Time) string {
	return fmt.Sprintf(`{%q:{"key":%q,"auth_mode":"oidc","user_id":"u","refresh_token":%q,"expires_at":%q,"extra":12345678901234567890}}`,
		grokScope, access, refresh, expires.UTC().Format(time.RFC3339Nano))
}

func TestGrokCredentials(t *testing.T) {
	now := time.Date(2027, 1, 2, 10, 0, 0, 0, time.UTC)
	good := grokFile("at", "rt", now.Add(time.Hour))
	if !ValidGrokSignIn([]byte(good), now) {
		t.Error("a complete sign-in was refused")
	}
	if exp, ok := GrokExpiry([]byte(good)); !ok || !exp.Equal(now.Add(time.Hour)) {
		t.Errorf("expiry %v %v", exp, ok)
	}
	stripped, err := StripGrokCredentials([]byte(good))
	if err != nil || strings.Contains(string(stripped), "refresh_token") || !strings.Contains(string(stripped), `"key": "at"`) || !strings.Contains(string(stripped), "12345678901234567890") {
		t.Errorf("stripped %s, %v", stripped, err)
	}
	for name, in := range map[string]string{
		"expired":         grokFile("at", "rt", now.Add(-time.Hour)),
		"no access token": grokFile("", "rt", now.Add(time.Hour)),
		"no refresh":      grokFile("at", "", now.Add(time.Hour)),
		"signed out":      `{}`,
		"api key":         `{"xai::api_key":{"key":"xai-secret","auth_mode":"api_key"}}`,
		"api key beside":  strings.TrimSuffix(good, "}") + `,"xai::api_key":{"key":"xai-secret","auth_mode":"api_key"}}`,
		"two accounts":    strings.TrimSuffix(good, "}") + `,"other":{"key":"b","auth_mode":"oidc"}}`,
		"not an object":   `{"a":1}`,
		"garbage":         `xai-secret`,
	} {
		if ValidGrokSignIn([]byte(in), now) {
			t.Errorf("%s was accepted", name)
		}
		if _, err := StripGrokCredentials([]byte(in)); err != nil && strings.Contains(err.Error(), "xai-secret") {
			t.Errorf("%s: the error quotes the file", name)
		}
	}
	for _, in := range []string{`{"xai::api_key":{"key":"k","auth_mode":"api_key"}}`, `{}`} {
		if out, err := StripGrokCredentials([]byte(in)); err == nil {
			t.Errorf("published %s", out)
		}
	}
}

func TestGrokKeeperRenewsAndStrips(t *testing.T) {
	dir := t.TempDir()
	private, output := filepath.Join(dir, "private", "auth.json"), filepath.Join(dir, "share", "auth.json")
	now := time.Date(2027, 1, 2, 10, 0, 0, 0, time.UTC)
	write := func(s string) {
		if err := WriteFileAtomic(private, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(grokFile("at-1", "rt-1", now.Add(time.Hour)))
	// The published copy replaces a symlink instead of following it.
	victim := filepath.Join(dir, "victim")
	if err := errors.Join(os.WriteFile(victim, []byte("keep"), 0o600), os.MkdirAll(filepath.Dir(output), 0o700), os.Symlink(victim, output)); err != nil {
		t.Fatal(err)
	}
	calls := 0
	refreshed := grokFile("at-2", "rt-2", now.Add(7*time.Hour))
	var logs strings.Builder
	k, err := NewKeeper(KeeperConfig{
		Format: GrokFormat, PrivatePath: private, OutputPath: output, RefreshLead: GrokRefreshLead,
		RefreshFunc: func(context.Context, string, []string, string) error { calls++; write(refreshed); return nil },
		Now:         func() time.Time { return now },
		Logf:        func(f string, a ...any) { fmt.Fprintf(&logs, f+"\n", a...) },
	})
	if err != nil {
		t.Fatal(err)
	}
	published := func() string {
		info, err := os.Lstat(output)
		if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
			t.Fatalf("published file %v, %v", info, err)
		}
		b, _ := os.ReadFile(output)
		if strings.Contains(string(b), "rt-") {
			t.Fatal("a refresh token was published")
		}
		return string(b)
	}
	k.Step(context.Background())
	if calls != 0 || !strings.Contains(published(), "at-1") {
		t.Fatalf("%d renewals of a fresh sign-in", calls)
	}
	if b, _ := os.ReadFile(victim); string(b) != "keep" {
		t.Fatal("the target of the symlink was written")
	}
	now = now.Add(51 * time.Minute)
	k.Step(context.Background())
	if calls != 1 || !strings.Contains(published(), "at-2") {
		t.Fatalf("%d renewals, want 1 with the new token published", calls)
	}
	// The provider refuses the next one: the CLI empties its file.
	now, refreshed = now.Add(6*time.Hour), `{}`
	for range 3 {
		k.Step(context.Background())
	}
	if calls != 2 {
		t.Errorf("%d renewals, want 2", calls)
	}
	if n := strings.Count(logs.String(), "parse"); n != 1 {
		t.Errorf("%d log lines about the emptied file:\n%s", n, logs.String())
	}
	if strings.Contains(logs.String(), "at-") || strings.Contains(logs.String(), "rt-") {
		t.Error("a token was logged")
	}
}

func TestGrokKeeperNeedsRefresh(t *testing.T) {
	if _, err := NewKeeper(KeeperConfig{Format: GrokFormat, PrivatePath: "/a", OutputPath: "/b"}); err == nil {
		t.Error("a Grok keeper without a refresh was accepted")
	}
}
