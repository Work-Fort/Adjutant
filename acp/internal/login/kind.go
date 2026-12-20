// SPDX-License-Identifier: Apache-2.0

package login

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"time"
)

// Kind names a provider's login program.
type Kind string

const (
	KindClaude      Kind = "claude-acp"
	KindAntigravity Kind = "agy-acp"
)

// spec describes how to run one provider's own login program. A new kind
// (for example one that shows a link plus a code and takes no answer) is one
// more entry in kinds.
type spec struct {
	args        []string
	hosts       []string // allowed link hosts, and their subdomains
	needsAnswer bool     // false: the program finishes by itself
	resultPath  func(home string) string
	check       func(content []byte, now time.Time) bool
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
