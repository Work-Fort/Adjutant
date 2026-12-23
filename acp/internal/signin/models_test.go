// SPDX-License-Identifier: Apache-2.0

package signin

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// agyBoth signs in like agyLogin and, as `agy models`, lists models when the
// kept sign-in is in its home.
const agyBoth = `if [ "$1" = models ]; then
  tok="$HOME/.gemini/antigravity-cli/antigravity-oauth-token"
  [ "$(cat "$tok")" = agy-token-SECRET ] || { echo "Error: Please sign in to view available models." >&2; exit 1; }
  [ "$(stat -c %a "$tok")" = 600 ] || exit 3
  echo "Fetching available models..."
  echo "Available models:"
  echo "  gemini-4-hydrogen  Gemini 4 Hydrogen"
  echo "HOME $HOME"
  exit 0
fi
` + agyLogin

// agyFailing fails as `agy models` after printing secrets.
const agyFailing = `if [ "$1" = models ]; then echo "agy-token-SECRET"; echo "user@example.com" >&2; exit 1; fi
` + agyLogin

func signedInAgy(t *testing.T, prog string) *env {
	t.Helper()
	h := newHive(agyAcct("gina", ""))
	e := newEnv(t, h, func(c *Config) { c.AgyBin = script(t, prog) })
	e.run()
	h.start("gina", "g1")
	h.answer(t, "gina", goodCode)
	waitFor(t, func() bool { return lastState(h, "gina").State == StateConnected })
	return e
}

func TestAgyModelsRunsInThePrivateHomeWithTheKeptSignIn(t *testing.T) {
	e := signedInAgy(t, agyBoth)
	if _, ok := e.k.KeptSignIns(KindAntigravity)["gina"]; !ok {
		t.Fatal("the kept sign-in is not listed")
	}
	out, err := e.k.AgyModels(context.Background(), "gina")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), "gemini-4-hydrogen  Gemini 4 Hydrogen") {
		t.Fatalf("output %q", out)
	}
	home := filepath.Join(e.k.acctDir("gina"), modelsHome)
	if !strings.Contains(string(out), "HOME "+home+"\n") {
		t.Fatalf("not run in %s: %q", home, out)
	}
	if _, err := os.Lstat(home); !os.IsNotExist(err) {
		t.Fatalf("the private home is left: %v", err)
	}
	assertNoSecrets(t, e)
}

func TestAgyModelsFailureHoldsNoOutput(t *testing.T) {
	e := signedInAgy(t, agyFailing)
	_, err := e.k.AgyModels(context.Background(), "gina")
	if err == nil {
		t.Fatal("no error")
	}
	if strings.Contains(err.Error(), "SECRET") || strings.Contains(err.Error(), "example.com") {
		t.Fatalf("the error holds output: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(e.k.acctDir("gina"), modelsHome)); !os.IsNotExist(err) {
		t.Fatalf("the private home is left: %v", err)
	}
}

func TestAgyModelsNeedsAServedAccountWithASignIn(t *testing.T) {
	h := newHive(agyAcct("gina", ""), claudeAcct("carl", ""))
	e := newEnv(t, h, func(c *Config) { c.AgyBin = script(t, agyBoth) })
	e.run()
	waitFor(t, func() bool { return len(e.k.Accounts(KindAntigravity)) == 1 })
	if _, err := e.k.AgyModels(context.Background(), "gina"); !errors.Is(err, ErrNoSignIn) {
		t.Errorf("without a sign-in: %v", err)
	}
	if len(e.k.KeptSignIns(KindAntigravity)) != 0 {
		t.Error("an account without a sign-in is listed")
	}
	for _, a := range []string{"carl", "nobody"} {
		if _, err := e.k.AgyModels(context.Background(), a); !errors.Is(err, ErrNotServed) {
			t.Errorf("%s: %v", a, err)
		}
	}
}

// The listing waits for the account's lock, which a renewal or a new sign-in
// holds.
func TestAgyModelsWaitsForTheAccountLock(t *testing.T) {
	e := signedInAgy(t, agyBoth)
	e.k.mu.Lock()
	mu := e.k.accts["gina"].mu
	e.k.mu.Unlock()
	mu.Lock()
	done := make(chan error, 1)
	go func() {
		_, err := e.k.AgyModels(context.Background(), "gina")
		done <- err
	}()
	select {
	case <-done:
		mu.Unlock()
		t.Fatal("ran while the account's lock was held")
	case <-time.After(200 * time.Millisecond):
	}
	mu.Unlock()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
