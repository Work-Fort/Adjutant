// SPDX-License-Identifier: Apache-2.0

package login

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/Work-Fort/Adjutant/acp/internal/auth"
)

// Kind names a provider's login program.
type Kind string

const (
	KindClaude      Kind = "claude-acp"
	KindAntigravity Kind = "agy-acp"
	KindCopilot     Kind = "github-copilot"
	KindGrok        Kind = "grok-acp"
)

// spec describes how to run one provider's own login program. A new kind
// (for example one that shows a link plus a code and takes no answer) is one
// more entry in kinds.
type spec struct {
	args        []string
	hosts       []string // allowed link hosts, and their subdomains
	needsAnswer bool     // false: the program finishes by itself
	// codeRE, when set, finds the one-time code that the user types on the
	// link's page (group 1). Link then waits for both.
	codeRE *regexp.Regexp
	// env is added to the program's environment.
	env []string
	// prepare, when set, writes files into the private home before the
	// program starts.
	prepare    func(home string) error
	resultPath func(home string) string
	// extract, when set, turns the file at resultPath into the sign-in that
	// is checked and returned.
	extract func(content []byte) ([]byte, bool)
	check   func(content []byte, now time.Time) bool
}

var kinds = map[Kind]spec{
	KindClaude: {
		args:        []string{"auth", "login"},
		hosts:       []string{"claude.ai", "claude.com", "anthropic.com"},
		needsAnswer: true,
		resultPath:  func(home string) string { return filepath.Join(claudeConfigDir(home), ".credentials.json") },
		check:       checkClaude,
	},
	KindAntigravity: {
		args:        []string{"login", "--no-browser"},
		hosts:       []string{"accounts.google.com"},
		needsAnswer: true,
		resultPath: func(home string) string {
			return filepath.Join(home, ".gemini", "antigravity-cli", "antigravity-oauth-token")
		},
		// The format is not known here: only a non-empty file is required.
		check: func(content []byte, _ time.Time) bool { return len(bytes.TrimSpace(content)) > 0 },
	},
	// The Copilot CLI's device login: it shows a link and a code, the user
	// types the code on GitHub's page and the program ends by itself.
	// storeTokenPlaintext keeps it away from a system keychain and from its
	// question whether it may store the token in a plain file (which it can't
	// ask without a terminal); the token lands in config.json of COPILOT_HOME.
	KindCopilot: {
		args:        []string{"login", "--device-code"},
		hosts:       []string{"github.com"},
		needsAnswer: false,
		codeRE:      regexp.MustCompile(`(?i)\bcode[:\s]+([A-Z0-9]{4}-[A-Z0-9]{4})\b`),
		prepare: func(home string) error {
			dir := copilotHome(home)
			if err := os.MkdirAll(dir, 0o700); err != nil {
				return err
			}
			return os.WriteFile(filepath.Join(dir, "settings.json"), []byte(`{"storeTokenPlaintext":true,"autoUpdate":false}`+"\n"), 0o600)
		},
		resultPath: func(home string) string { return filepath.Join(copilotHome(home), "config.json") },
		extract:    extractCopilotToken,
		check:      func(content []byte, _ time.Time) bool { return ValidGitHubToken(strings.TrimSpace(string(content))) },
	},
	// The Grok Build CLI's device login: it shows a link that already has the
	// code in it, and two lines later the code to compare with the page. It
	// ends by itself.
	KindGrok: {
		args:        []string{"login", "--device-auth"},
		hosts:       []string{"x.ai"},
		needsAnswer: false,
		codeRE:      regexp.MustCompile(`(?i)\bcode\b[^\n:]*:\s+([A-Z0-9]{4}-[A-Z0-9]{4})\b`),
		env:         GrokEnv,
		resultPath:  GrokAuthPath,
		check:       auth.ValidGrokSignIn,
	},
}

// GrokEnv keeps the Grok Build CLI from replacing itself and from sending
// usage data.
var GrokEnv = []string{"GROK_DISABLE_AUTOUPDATER=1", "GROK_TELEMETRY_ENABLED=0"}

// GrokAuthPath is where the Grok Build CLI keeps its sign-in in home.
func GrokAuthPath(home string) string { return filepath.Join(home, ".grok", "auth.json") }

func copilotHome(home string) string { return filepath.Join(home, ".copilot") }

var githubTokenRE = regexp.MustCompile(`^(?:gho_|ghu_|github_pat_)[A-Za-z0-9_]+$`)

// ValidGitHubToken accepts a token that the Copilot CLI can use: an OAuth
// token (gho_, ghu_) or a fine-grained personal access token (github_pat_).
func ValidGitHubToken(t string) bool { return len(t) <= 1024 && githubTokenRE.MatchString(t) }

// extractCopilotToken finds the GitHub token in the Copilot CLI's config.json:
// the one string value there that has a token's format (the CLI keeps it in a
// map keyed by host and user). More than one different token is refused,
// since it is not clear which one to use. The result is one line.
func extractCopilotToken(content []byte) ([]byte, bool) {
	var root any
	if json.Unmarshal(content, &root) != nil {
		return nil, false
	}
	found := ""
	var walk func(v any) bool
	walk = func(v any) bool {
		switch x := v.(type) {
		case map[string]any:
			for _, e := range x {
				if !walk(e) {
					return false
				}
			}
		case []any:
			for _, e := range x {
				if !walk(e) {
					return false
				}
			}
		case string:
			if ValidGitHubToken(x) {
				if found != "" && found != x {
					return false
				}
				found = x
			}
		}
		return true
	}
	if !walk(root) || found == "" {
		return nil, false
	}
	return []byte(found + "\n"), true
}

func claudeConfigDir(home string) string { return filepath.Join(home, ".claude") }

func checkClaude(content []byte, now time.Time) bool {
	var f struct {
		Oauth *struct {
			AccessToken  string  `json:"accessToken"`
			RefreshToken string  `json:"refreshToken"`
			ExpiresAt    float64 `json:"expiresAt"`
		} `json:"claudeAiOauth"`
	}
	if json.Unmarshal(content, &f) != nil || f.Oauth == nil {
		return false
	}
	o := f.Oauth
	return o.AccessToken != "" && o.RefreshToken != "" && int64(o.ExpiresAt) > now.UnixMilli()
}
