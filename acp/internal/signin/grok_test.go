// SPDX-License-Identifier: Apache-2.0

package signin

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Work-Fort/Adjutant/acp/internal/auth"
)

const grokCode = "WCYM-AC3B"

func grokAcct(name, id string) Account {
	return Account{Account: name, Kind: KindGrok, CredentialRef: name, StartID: id}
}

func grokSignIn(access, refresh string, ttl time.Duration) string {
	return fmt.Sprintf(`{"https://auth.x.ai::client":{"key":%q,"auth_mode":"oidc","refresh_token":%q,"expires_at":%q}}`,
		access, refresh, time.Now().Add(ttl).UTC().Format(time.RFC3339))
}

// fakeGrok behaves like the Grok Build CLI: `login --device-auth` leaves
// signIn, and `models` replaces the sign-in with renewed.
func fakeGrok(signIn, renewed string) string {
	return `[ -z "$XAI_API_KEY$GROK_AUTH$GROK_HOME" ] || exit 5
case "$*" in
"login --device-auth")
  printf 'Open:\n  https://accounts.x.ai/oauth2/device?user_code=` + grokCode + `\nConfirm this code in your browser:\n\n  ` + grokCode + `\n\n'
  sleep 0.2
  mkdir -p "$HOME/.grok"
  printf '%s' '` + signIn + `' > "$HOME/.grok/auth.json" ;;
models)
  [ "$GROK_DISABLE_API_KEY_AUTH" = 1 ] && [ "$GROK_AUTH_EARLY_INVALIDATION_SECS" -gt 600 ] || exit 6
  echo x >> "$HOME/renewals"
  printf '%s' '` + renewed + `' > "$HOME/.grok/auth.json"
  echo "You are not authenticated." ;;
*) exit 3 ;;
esac
`
}

func requireNoGrokSecrets(t *testing.T, e *env) {
	t.Helper()
	for _, secret := range []string{"GROKAT", "GROKRT", grokCode, "accounts.x.ai"} {
		if strings.Contains(e.logText(), secret) {
			t.Errorf("%s is in the log", secret)
		}
	}
	err := filepath.WalkDir(e.share, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		if b, _ := os.ReadFile(path); strings.Contains(string(b), "GROKRT") || strings.Contains(string(b), "refresh_token") {
			t.Errorf("a refresh token is on the share (%s)", d.Name())
		}
		return nil
	})
	if err != nil {
		t.Error(err)
	}
}

// The keeper signs a Grok account in, publishes it without the refresh token,
// and renews it before it expires.
func TestGrokSignInAndRenewal(t *testing.T) {
	t.Setenv("XAI_API_KEY", "xai-ambient")
	t.Setenv("GROK_AUTH", "ambient")
	t.Setenv("GROK_HOME", "/other")
	h := newHive(grokAcct("gwork", ""))
	// 8 minutes are left: less than auth.GrokRefreshLead, more than the 5 that
	// Claude accounts get.
	e := newEnv(t, h, func(c *Config) {
		c.GrokBin = script(t, fakeGrok(grokSignIn("GROKAT-1", "GROKRT-1", 8*time.Minute), grokSignIn("GROKAT-2", "GROKRT-2", 6*time.Hour)))
	})
	e.run()
	h.start("gwork", "g1")
	waitFor(t, func() bool { return lastState(h, "gwork").State == StateConnected })
	if req := h.request("gwork"); req.NeedsInput || req.UserCode != grokCode || req.URL != "https://accounts.x.ai/oauth2/device?user_code="+grokCode {
		t.Fatalf("request %+v", req)
	}
	waitFor(t, func() bool { return strings.Contains(e.read("gwork/auth.json"), "GROKAT-2") })
	time.Sleep(100 * time.Millisecond) // a few more rounds
	e.stop()
	home := e.k.grokHome("gwork")
	if b, _ := os.ReadFile(filepath.Join(home, "renewals")); string(b) != "x\n" {
		t.Errorf("renewals %q, want one", b)
	}
	if b, _ := os.ReadFile(filepath.Join(home, ".grok", "auth.json")); !strings.Contains(string(b), "GROKRT-2") {
		t.Error("the new refresh token was not kept")
	}
	for path, want := range map[string]os.FileMode{
		filepath.Join(e.share, "gwork", "auth.json"): 0o600, filepath.Join(e.share, "gwork"): 0o700, filepath.Join(home, ".grok"): 0o700,
	} {
		if info, err := os.Stat(path); err != nil || info.Mode().Perm() != want {
			t.Errorf("%s: %v, %v", path, info, err)
		}
	}
	if got := e.k.PublishedFiles(KindGrok)["gwork"]; got != filepath.Join(e.share, "gwork", "auth.json") {
		t.Errorf("published file %q", got)
	}
	e.tempEmpty()
	requireNoGrokSecrets(t, e)
}

// When xAI refuses to renew, the CLI empties its file and still exits with 0:
// Hive is told that a new sign-in is needed.
func TestGrokRevokedSignInIsReported(t *testing.T) {
	h := newHive(grokAcct("gwork", ""))
	e := newEnv(t, h, func(c *Config) {
		c.GrokBin = script(t, fakeGrok(grokSignIn("GROKAT-1", "GROKRT-1", 8*time.Minute), `{}`))
	})
	e.run()
	h.start("gwork", "g1")
	waitFor(t, func() bool { s := lastState(h, "gwork"); return s.State == StateFailed && s.Reason == textRenew })
	e.stop()
	requireNoGrokSecrets(t, e)
}

func TestGrokUnusableSignInIsRefused(t *testing.T) {
	for name, signIn := range map[string]string{
		"api key": `{"xai::api_key":{"key":"xai-k","auth_mode":"api_key"}}`, "expired": grokSignIn("GROKAT", "GROKRT", -time.Minute), "empty": "",
	} {
		t.Run(name, func(t *testing.T) {
			h := newHive(grokAcct("gwork", ""))
			e := newEnv(t, h, func(c *Config) { c.GrokBin = script(t, fakeGrok(signIn, "")) })
			e.run()
			h.start("gwork", "g1")
			waitFor(t, func() bool { return lastState(h, "gwork").State == StateFailed })
			if st := lastState(h, "gwork"); st.Reason != textNoSignIn || st.Connected || e.read("gwork/auth.json") != "" {
				t.Fatalf("state %+v", st)
			}
		})
	}
}

// Each account has its own home and its own folder; one that changes its kind
// gets nothing of the earlier sign-in, in either direction.
func TestCredentialOfAnotherKindIsNeverPublished(t *testing.T) {
	h := newHive(grokAcct("work", ""), grokAcct("other", ""))
	e := newEnv(t, h, func(c *Config) { c.GrokBin = script(t, fakeGrok(grokSignIn("GROKAT-1", "GROKRT-1", time.Hour), "")) })
	ctx := context.Background()
	e.k.Poll(ctx)
	e.k.mu.Lock()
	a := e.k.accts["work"]
	e.k.mu.Unlock()
	if err := e.k.store(a, []byte(grokSignIn("GROKAT-1", "GROKRT-1", time.Hour))); err != nil {
		t.Fatal(err)
	}
	if e.read("work/auth.json") == "" || e.read("other/auth.json") != "" {
		t.Fatal("the sign-in is not in its own folder only")
	}
	if err := e.k.store(a, []byte(`{"xai::api_key":{"key":"xai-k","auth_mode":"api_key"}}`)); err == nil || strings.Contains(e.read("work/auth.json"), "xai-k") {
		t.Fatal("an API key was published")
	}
	for _, kind := range []string{KindClaude, KindCopilot, KindAntigravity} {
		changed := grokAcct("work", "")
		changed.Kind = kind
		h.setAccounts(changed)
		e.k.Poll(ctx)
		waitFor(t, func() bool { return e.read("work/auth.json") == "" })
		time.Sleep(100 * time.Millisecond) // a few renewal rounds
		if entries, _ := os.ReadDir(filepath.Join(e.share, "work")); len(entries) != 0 {
			t.Errorf("published for kind %s: %v", kind, entries)
		}
	}
	// A Claude sign-in kept for the account is not taken for Grok's.
	claude := e.k.privateFile(&acct{name: "swap", kind: KindClaude})
	if err := errors.Join(auth.WriteFileAtomic(claude, []byte(`{"claudeAiOauth":{"accessToken":"c","refreshToken":"r"}}`), 0o600)); err != nil {
		t.Fatal(err)
	}
	h.setAccounts(grokAcct("swap", ""))
	e.k.Poll(ctx)
	time.Sleep(100 * time.Millisecond)
	if got := e.read("swap/auth.json"); got != "" {
		t.Errorf("published %q for a Grok account", got)
	}
	requireNoGrokSecrets(t, e)
}
