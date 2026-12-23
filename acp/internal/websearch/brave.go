// SPDX-License-Identifier: Apache-2.0

package websearch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// BraveTool is the program that the brave provider runs: Brave's own CLI
// (github.com/brave/brave-search-cli), pinned in the images.
const BraveTool = "bx"

// maxConfigBytes caps how much of the key file is read.
const maxConfigBytes = 64 << 10

// brave searches with Brave's `bx web`. One call is one API request: bx does
// not retry, also not on a rate limit.
type brave struct{}

func (brave) Name() string { return "brave" }

// BraveAccountPath is where a Brave Search tool account is mounted like the
// other logins: a folder below the account share (/run/workfort-auth, the
// default of ADJUTANT_AUTH_SHARE_DIR), with bx's config file in it.
const BraveAccountPath = "/run/workfort-auth/brave-search/config.json"

// BraveConfigPath is bx's own place for its key file:
// $XDG_CONFIG_HOME/brave-search/config.json or else
// ~/.config/brave-search/config.json, a JSON object with "api_key".
func BraveConfigPath(getenv func(string) string) string {
	if dir := getenv("XDG_CONFIG_HOME"); filepath.IsAbs(dir) {
		return filepath.Join(dir, "brave-search", "config.json")
	}
	home := getenv("HOME")
	if home == "" {
		home = "/home/agent"
	}
	return filepath.Join(home, ".config", "brave-search", "config.json")
}

// braveAccountPath is BraveAccountPath outside tests.
var braveAccountPath = BraveAccountPath

// braveConfig is the key file that is used without Hive: bx's own place if a
// file is there, else the mounted account.
func braveConfig(getenv func(string) string) string {
	own := BraveConfigPath(getenv)
	if _, err := os.Stat(own); err == nil {
		return own
	}
	return braveAccountPath
}

// braveKeyHint says where a key goes today: a Hive tool binding, whose plain
// key file sits in the auth share. The bx config.json paths are older.
const braveKeyHint = "The preferred route is a Hive tool binding (" + BraveToolID + ") that grants the agent a Brave Search tool account; " +
	"its plain key goes in $ADJUTANT_AUTH_SHARE_DIR/brave-search/api-key (default " + DefaultCredentialDir + "/brave-search/api-key)"

// BraveToolID is the Hive tool ID of Brave Search tool accounts.
const BraveToolID = "web-search.brave"

// credential is the key file: from the agent's Hive tool binding when the
// runner has Hive, else braveConfig.
func (brave) credential(env Env) (toolCredential, *Error) {
	cred, hive, e := boundCredential(env, BraveToolID)
	if hive {
		return cred, e
	}
	return toolCredential{Path: braveConfig(env.Getenv)}, nil
}

// Tool is the Hive tool ID and account that a search is counted on.
func (b brave) Tool(env Env) (tool, account string) {
	cred, _ := b.credential(env)
	return BraveToolID, cred.AccountID
}

// Ready checks the key file and the tool. Without the key bx would ask for
// it, so the file is checked first. The key itself is never shown.
func (b brave) Ready(env Env) *Error {
	if _, err := env.LookPath(BraveTool); err != nil {
		return &Error{Code: CodeToolMissing, Message: "the brave provider needs " + BraveTool + " on PATH; it is not installed"}
	}
	cred, e := b.credential(env)
	if e != nil {
		return e
	}
	path := cred.Path
	missing := &Error{Code: CodeNoKey, Message: "no Brave Search key: neither " + BraveConfigPath(env.Getenv) + " nor " + braveAccountPath + " is a readable file. " + braveKeyHint}
	if cred.Hive {
		if _, err := readPlainKey(path); err != nil {
			return &Error{Code: CodeNoKey, Message: "no Brave Search key: " + path + ", named by the agent's Hive tool binding, is not a readable file with the key; no request was made"}
		}
		return nil
	}
	f, err := os.Open(path)
	if err != nil {
		return missing
	}
	defer f.Close()
	if st, err := f.Stat(); err != nil || !st.Mode().IsRegular() {
		return missing
	}
	data, err := io.ReadAll(io.LimitReader(f, maxConfigBytes+1))
	if err != nil {
		return missing
	}
	var cfg struct {
		APIKey any `json:"api_key"`
	}
	// The parse error is not shown: it could quote part of the file.
	if len(data) > maxConfigBytes || json.Unmarshal(data, &cfg) != nil {
		return &Error{Code: CodeNoKey, Message: path + " is not a JSON object with \"api_key\""}
	}
	if key, ok := cfg.APIKey.(string); !ok || strings.TrimSpace(key) == "" {
		return &Error{Code: CodeNoKey, Message: path + " has no \"api_key\""}
	}
	return nil
}

func (b brave) Search(ctx context.Context, env Env, q Query) ([]Result, *Error) {
	// Whole seconds, at least 1, and bx stops before we do.
	cred, e := b.credential(env)
	if e != nil {
		return nil, e // Ready checked it; the bindings did not change since
	}
	config := cred.Path
	if cred.Hive {
		tmp, cleanup, e := bxConfig(cred.Path)
		if e != nil {
			return nil, e
		}
		defer cleanup()
		config = tmp
	}
	seconds := max(1, int(q.Timeout.Seconds()))
	args := []string{"web",
		"--config", config,
		"--timeout", strconv.Itoa(seconds),
		"--count", strconv.Itoa(q.Count),
		"--result-filter", "web",
		"--text-decorations=false",
	}
	if q.Freshness != "" {
		args = append(args, "--freshness", q.Freshness)
	}
	for _, s := range q.Sites {
		args = append(args, "--include-site", s)
	}
	args = append(args, "--", q.Text)

	cmd := env.Command(ctx, BraveTool, args...)
	if cmd.Env == nil {
		cmd.Env = os.Environ()
	}
	cmd.Env = braveEnv(cmd.Env)
	cmd.Stdin = nil // empty: bx never waits for input
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	if ctx.Err() != nil {
		return nil, &Error{Code: CodeTimeout, Message: "Brave did not answer within " + q.Timeout.String()}
	}
	if err != nil {
		var exit *exec.ExitError
		if !errors.As(err, &exit) {
			return nil, &Error{Code: CodeToolMissing, Message: BraveTool + " could not be started"}
		}
		return nil, braveFailure(exit.ExitCode(), stderr.String())
	}
	return parseBrave(stdout.Bytes(), q.Count)
}

// readPlainKey reads a plain key file (a Hive tool account's api-key): one
// regular file, trimmed, not empty. Its content is never shown.
func readPlainKey(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	if st, err := f.Stat(); err != nil || !st.Mode().IsRegular() {
		return "", errors.New("not a regular file")
	}
	data, err := io.ReadAll(io.LimitReader(f, maxConfigBytes+1))
	if err != nil {
		return "", err
	}
	key := strings.TrimSpace(string(data))
	if len(data) > maxConfigBytes || key == "" || strings.ContainsAny(key, "\r\n") {
		return "", errors.New("not one key")
	}
	return key, nil
}

// bxConfig writes the plain key at keyPath as a bx config ({"api_key": ...})
// in a new private folder (0700, file 0600) and returns its path; cleanup
// removes it. bx takes its key only from such a file.
func bxConfig(keyPath string) (path string, cleanup func(), e *Error) {
	missing := &Error{Code: CodeNoKey, Message: "no Brave Search key: " + keyPath + " is not a readable file with the key; no request was made"}
	key, err := readPlainKey(keyPath)
	if err != nil {
		return "", nil, missing
	}
	dir, err := os.MkdirTemp("", "websearch-")
	if err != nil {
		return "", nil, &Error{Code: CodeProviderError, Message: "could not create a private folder for bx's config; nothing was sent"}
	}
	cleanup = func() { _ = os.RemoveAll(dir) }
	data, _ := json.Marshal(map[string]string{"api_key": key})
	path = filepath.Join(dir, "config.json")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		cleanup()
		return "", nil, &Error{Code: CodeProviderError, Message: "could not write bx's config; nothing was sent"}
	}
	return path, cleanup, nil
}

// braveEnv is env without bx's own variables, so the key comes only from the
// mounted file and requests go only to Brave.
func braveEnv(env []string) []string {
	var out []string
	for _, kv := range env {
		if !strings.HasPrefix(kv, "BRAVE_SEARCH_") {
			out = append(out, kv)
		}
	}
	return out
}

// braveFailure maps bx's documented exit codes to fixed messages. bx's own
// output is not passed on: it suggests `bx config show-key`, which prints the
// key, and may quote the provider's raw error.
func braveFailure(code int, stderr string) *Error {
	switch code {
	case 1:
		return &Error{Code: CodeProviderError, Message: "Brave refused the request; change the query or flags"}
	case 2:
		return &Error{Code: CodeProviderError, Message: BraveTool + " refused its arguments or configuration; nothing was sent"}
	case 3:
		return &Error{Code: CodeKeyRejected, Message: "Brave rejected the key (401/403); the tool account needs a valid key or plan"}
	case 4:
		return &Error{Code: CodeRateLimited, Message: "Brave's rate limit or quota is reached (429); try again later, not in a loop"}
	case 5:
		if strings.Contains(strings.ToLower(stderr), "timeout") {
			return &Error{Code: CodeTimeout, Message: "Brave did not answer in time"}
		}
		return &Error{Code: CodeUnreachable, Message: "Brave is unreachable or failed (network or server error)"}
	default:
		return &Error{Code: CodeProviderError, Message: fmt.Sprintf("%s failed with exit code %d", BraveTool, code)}
	}
}

var htmlTag = regexp.MustCompile(`<[^>]*>`)

// plain removes tags and entities from Brave's text.
func plain(s string) string {
	return strings.Join(strings.Fields(html.UnescapeString(htmlTag.ReplaceAllString(s, ""))), " ")
}

func parseBrave(data []byte, count int) ([]Result, *Error) {
	var body struct {
		Web struct {
			Results []struct {
				Title       string `json:"title"`
				URL         string `json:"url"`
				Description string `json:"description"`
			} `json:"results"`
		} `json:"web"`
	}
	if err := json.Unmarshal(data, &body); err != nil {
		return nil, &Error{Code: CodeBadResponse, Message: "Brave's answer is not the expected JSON"}
	}
	results := []Result{}
	for _, r := range body.Web.Results {
		if r.URL == "" || len(results) == count {
			continue
		}
		results = append(results, Result{
			Rank:     int32(len(results) + 1),
			Title:    plain(r.Title),
			URL:      r.URL,
			Snippet:  plain(r.Description),
			Provider: "brave",
		})
	}
	return results, nil
}
