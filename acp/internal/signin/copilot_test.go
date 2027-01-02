// SPDX-License-Identifier: Apache-2.0

package signin

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

const (
	copilotSecret = "gho_COPILOTSECRET123"
	copilotCode   = "WXYZ-1234"
)

// fakeCopilot behaves like `copilot login --device-code` without a terminal:
// a link and a code, then (once the user typed the code on GitHub's page) the
// token in config.json, because settings.json asks for the plain file.
func fakeCopilot(token string) string {
	return `[ "$1 $2" = "login --device-code" ] || exit 3
grep -q '"storeTokenPlaintext":true' "$HOME/.copilot/settings.json" || exit 4
echo "To authenticate, visit https://github.com/login/device?s=` + secretLink + ` and enter code ` + copilotCode + `"
echo "Waiting for authorization..."
sleep 0.3
printf '{"logged_in_users":[{"host":"https://github.com","login":"octo"}],"copilot_tokens":{"https://github.com:octo":"%s"}}' '` + token + `' > "$HOME/.copilot/config.json"
`
}

func copilotAcct(name, id string) Account {
	return Account{Account: name, Kind: KindCopilot, CredentialRef: name, StartID: id}
}

func TestCopilotDeviceLoginWritesGitHubToken(t *testing.T) {
	h := newHive(copilotAcct("octo", ""))
	e := newEnv(t, h, func(c *Config) { c.CopilotBin = script(t, fakeCopilot(copilotSecret)) })
	e.run()
	h.start("octo", "c1")
	waitFor(t, func() bool { return lastState(h, "octo").State == StateConnected })

	req := h.request("octo")
	if req.NeedsInput || req.UserCode != copilotCode || !strings.HasPrefix(req.URL, "https://github.com/login/device") || req.StartID != "c1" {
		t.Fatalf("request %+v", req)
	}
	if got := e.read("octo/github-token"); got != copilotSecret+"\n" {
		t.Fatalf("published %q", got)
	}
	if info, _ := os.Stat(filepath.Join(e.share, "octo", "github-token")); info.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", info.Mode())
	}
	// The model reports find the published token here.
	if got := e.k.PublishedFiles(KindCopilot); got["octo"] != filepath.Join(e.share, "octo", "github-token") || len(e.k.PublishedFiles(KindClaude)) != 0 {
		t.Fatalf("published files %v", got)
	}
	e.stop()
	e.tempEmpty()
	assertNoSecrets(t, e)
	if strings.Contains(e.logText(), copilotSecret) || strings.Contains(e.logText(), copilotCode) {
		t.Fatal("token or code in the log")
	}
}

func TestCopilotBadTokenIsRefused(t *testing.T) {
	for name, tok := range map[string]string{"empty": "", "classic PAT": "ghp_classic123", "garbage": "not-a-token"} {
		t.Run(name, func(t *testing.T) {
			h := newHive(copilotAcct("octo", ""))
			e := newEnv(t, h, func(c *Config) { c.CopilotBin = script(t, fakeCopilot(tok)) })
			e.run()
			h.start("octo", "c1")
			waitFor(t, func() bool { return lastState(h, "octo").State == StateFailed })
			if st := lastState(h, "octo"); st.Reason != textNoSignIn || st.Connected {
				t.Fatalf("state %+v", st)
			}
			if _, err := os.Stat(filepath.Join(e.share, "octo", "github-token")); !os.IsNotExist(err) {
				t.Fatal("a bad token was published")
			}
		})
	}
}

func TestCopilotLinkOutsideGitHubIsRefused(t *testing.T) {
	h := newHive(copilotAcct("octo", ""))
	prog := `echo "To authenticate, visit https://github.com.evil.example/login/device and enter code ` + copilotCode + `"
sleep 5
`
	e := newEnv(t, h, func(c *Config) { c.CopilotBin = script(t, prog) })
	e.run()
	h.start("octo", "c1")
	waitFor(t, func() bool { return lastState(h, "octo").State == StateFailed })
	if st := lastState(h, "octo"); st.Reason != textLinkOdd {
		t.Fatalf("state %+v", st)
	}
	if h.request("octo") != nil {
		t.Fatal("a refused link reached Hive")
	}
}

func TestServedKindsListCopilot(t *testing.T) {
	got := ServedKinds()
	for _, k := range []string{"claude-acp", "agy-acp", "github-copilot", "grok-acp"} {
		if !slices.Contains(got, k) {
			t.Fatalf("served kinds %v lack %s", got, k)
		}
	}
	if servedKind("chatgpt") {
		t.Fatal("a foreign kind is served")
	}
}

// A known Copilot account is served again after a restart (loadKnown accepts
// the kind), also while Hive cannot be reached.
func TestCopilotKnownAccountSurvivesRestart(t *testing.T) {
	h := newHive(copilotAcct("octo", ""))
	e := newEnv(t, h, func(c *Config) { c.CopilotBin = script(t, fakeCopilot(copilotSecret)) })
	e.run()
	h.start("octo", "c1")
	waitFor(t, func() bool { return lastState(h, "octo").State == StateConnected })
	e.stop()

	down := newHive()
	down.listErr = errors.New("hive get sign-ins: the request failed")
	e2 := newEnv(t, down, func(c *Config) { c.StateDir = e.state; c.ShareDir = e.share })
	e2.run()
	if got := e.read("octo/github-token"); got != copilotSecret+"\n" {
		t.Fatalf("published before the restart %q", got)
	}
	waitFor(t, func() bool { _, ok := e2.k.Accounts(KindCopilot)["octo"]; return ok })
	waitFor(t, func() bool { return e.read("octo/github-token") == copilotSecret+"\n" })
	time.Sleep(50 * time.Millisecond)
}
