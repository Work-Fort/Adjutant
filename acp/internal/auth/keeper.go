// SPDX-License-Identifier: Apache-2.0

package auth

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/Work-Fort/Adjutant/acp/internal/spawn"
)

const (
	minRefreshBackoff     = 30 * time.Second
	maxRefreshBackoff     = 15 * time.Minute
	minNoopRefreshSpacing = 15 * time.Second
	maxNoopRefreshSpacing = 1 * time.Minute
)

var defaultClaudeRefreshArgs = []string{"-p", "--no-session-persistence", "--output-format", "text", "Reply OK"}

// RefreshFunc invokes an unmodified external CLI against configDir, the folder
// of the private credential file, so the CLI refreshes and persists that file.
type RefreshFunc func(ctx context.Context, bin string, args []string, configDir string) error

// KeeperConfig configures the single-writer auth-keeper refresh and publish loop.
type KeeperConfig struct {
	Interval       time.Duration
	RefreshLead    time.Duration
	RefreshTimeout time.Duration
	OutputMode     os.FileMode

	// Format is the provider's credential file; nil means Claude's.
	Format *Format
	// PrivatePath is the CLI's own file, with the refresh token. OutputPath
	// gets the copy for workers, without it.
	PrivatePath string
	OutputPath  string
	// Bin and RefreshArgs are passed to RefreshFunc. Only Claude has defaults
	// for them and for RefreshFunc.
	Bin         string
	RefreshArgs []string

	RefreshFunc RefreshFunc
	Now         func() time.Time
	Logf        func(format string, args ...any)
}

// Format describes the credential file of one provider's CLI.
type Format struct {
	name      string // for the log
	loginHint func(dir string) string
	parse     func(raw []byte) (credentials, error)
}

// credentials is what a Keeper needs to know of a credential file.
type credentials struct {
	access, refresh bool // the file has such a token
	expiresAt       time.Time
	worker          map[string]any // the file without what only the keeper may have
}

var claudeFormat = &Format{
	name:      "Claude",
	loginHint: func(dir string) string { return fmt.Sprintf("CLAUDE_CONFIG_DIR=%s claude /login", dir) },
	parse: func(raw []byte) (credentials, error) {
		root, oauth, exp, err := parseClaudeCredentials(raw)
		if err != nil {
			return credentials{}, err
		}
		return credentials{
			access:    stringField(oauth, "accessToken") != "",
			refresh:   stringField(oauth, "refreshToken") != "",
			expiresAt: exp,
			worker:    StripClaudeCredentials(root),
		}, nil
	},
}

type providerState struct {
	loggedPending    bool
	hasPrivateHash   bool
	lastPrivateHash  [32]byte
	nextRefreshRetry time.Time
	backoff          time.Duration
}

func (s *providerState) resetRetry() {
	s.backoff = 0
	s.nextRefreshRetry = time.Time{}
}

func (s *providerState) recordFailure(now time.Time) time.Duration {
	if s.backoff <= 0 {
		s.backoff = minRefreshBackoff
	} else {
		s.backoff *= 2
		if s.backoff > maxRefreshBackoff {
			s.backoff = maxRefreshBackoff
		}
	}
	s.nextRefreshRetry = now.Add(s.backoff)
	return s.backoff
}

// Keeper monitors a provider CLI's private credentials (including the refresh
// token), triggers refreshes by the unmodified CLI ahead of expiry so rotated
// refresh tokens persist in private storage, and publishes worker copies
// without the refresh token atomically for worker VMs.
type Keeper struct {
	cfg   KeeperConfig
	state providerState
}

// NewKeeper validates cfg, applies defaults, and returns a ready Keeper.
func NewKeeper(cfg KeeperConfig) (*Keeper, error) {
	if cfg.Format == nil {
		cfg.Format = claudeFormat
	}
	name := strings.ToLower(cfg.Format.name)
	if strings.TrimSpace(cfg.PrivatePath) == "" {
		return nil, fmt.Errorf("%s private credentials path is required", name)
	}
	if strings.TrimSpace(cfg.OutputPath) == "" {
		if cfg.Format != claudeFormat {
			return nil, fmt.Errorf("%s output path is required", name)
		}
		return nil, errors.New("claude output path is required (set ADJUTANT_AUTH_KEEPER_CLAUDE_OUT or ADJUTANT_CLAUDE_CREDENTIALS_FILE)")
	}
	if filepath.Clean(cfg.OutputPath) == filepath.Clean(cfg.PrivatePath) {
		return nil, fmt.Errorf("%s output path %q must differ from private path %q", name, cfg.OutputPath, cfg.PrivatePath)
	}

	if cfg.Interval <= 0 {
		cfg.Interval = 15 * time.Second
	}
	if cfg.RefreshLead <= 0 {
		cfg.RefreshLead = 5 * time.Minute
	}
	if cfg.RefreshTimeout <= 0 {
		cfg.RefreshTimeout = 2 * time.Minute
	}
	if cfg.OutputMode == 0 {
		cfg.OutputMode = 0o600
	}
	if cfg.Format != claudeFormat {
		if cfg.RefreshFunc == nil {
			return nil, fmt.Errorf("%s refresh is required", name)
		}
	} else {
		if strings.TrimSpace(cfg.Bin) == "" {
			cfg.Bin = "claude"
		}
		if len(cfg.RefreshArgs) == 0 {
			cfg.RefreshArgs = append([]string(nil), defaultClaudeRefreshArgs...)
		}
		if cfg.RefreshFunc == nil {
			cfg.RefreshFunc = runClaudeCLI
		}
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Logf == nil {
		cfg.Logf = log.Printf
	}

	return &Keeper{cfg: cfg}, nil
}

// Run executes Step immediately and then on each cfg.Interval tick until ctx is cancelled.
func (k *Keeper) Run(ctx context.Context) error {
	k.Step(ctx)

	ticker := time.NewTicker(k.cfg.Interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			k.Step(ctx)
		}
	}
}

// Step performs one keeper reconciliation cycle on the private credential file.
func (k *Keeper) Step(ctx context.Context) {
	dir, format := filepath.Dir(k.cfg.PrivatePath), k.cfg.Format
	cli := strings.ToLower(format.name)
	raw, changedOnDisk, ready := k.readPrivateFile(
		k.cfg.PrivatePath,
		&k.state,
		format.loginHint(dir),
	)
	if !ready {
		return
	}
	if changedOnDisk {
		k.state.resetRetry()
	}

	creds, err := format.parse(raw)
	if err != nil {
		if changedOnDisk { // once per content, not on every step
			k.cfg.Logf("adjutant-acp: auth-keeper parse %s failed: %v", k.cfg.PrivatePath, err)
		}
		return
	}

	now := k.cfg.Now().UTC()

	if (creds.expiresAt.IsZero() || now.Add(k.cfg.RefreshLead).After(creds.expiresAt)) && creds.refresh {
		if k.state.nextRefreshRetry.IsZero() || !now.Before(k.state.nextRefreshRetry) {
			refreshCtx, cancel := context.WithTimeout(ctx, k.cfg.RefreshTimeout)
			refErr := k.cfg.RefreshFunc(refreshCtx, k.cfg.Bin, k.cfg.RefreshArgs, dir)
			cancel()

			if refErr != nil {
				wait := k.state.recordFailure(now)
				k.cfg.Logf("adjutant-acp: auth-keeper %s CLI refresh failed (retrying in %s): %v", cli, wait, refErr)
			} else {
				reloaded, reloadErr := os.ReadFile(k.cfg.PrivatePath)
				if reloadErr != nil || len(bytes.TrimSpace(reloaded)) == 0 {
					wait := k.state.recordFailure(now)
					k.cfg.Logf("adjutant-acp: auth-keeper failed to re-read %s after CLI refresh (retrying in %s): %v", k.cfg.PrivatePath, wait, reloadErr)
				} else {
					k.state.lastPrivateHash = sha256.Sum256(reloaded)
					k.state.hasPrivateHash = true
					if reparsed, parseErr := format.parse(reloaded); parseErr == nil {
						creds = reparsed
						expiresAt := creds.expiresAt
						switch {
						case !expiresAt.IsZero() && expiresAt.After(now.Add(k.cfg.RefreshLead)):
							k.state.resetRetry()
							k.cfg.Logf("adjutant-acp: auth-keeper refreshed %s credentials via unmodified %s CLI (expires %s)", format.name, cli, expiresAt.Format(time.RFC3339))
						case expiresAt.After(now):
							// The CLI succeeded with a still-valid access token without refreshing yet; throttle until near expiry.
							target := expiresAt.Add(2 * time.Second)
							if maxWait := now.Add(maxNoopRefreshSpacing); target.After(maxWait) {
								target = maxWait
							}
							if minWait := now.Add(minNoopRefreshSpacing); target.Before(minWait) {
								target = minWait
							}
							k.state.backoff = 0
							k.state.nextRefreshRetry = target
						default:
							wait := k.state.recordFailure(now)
							k.cfg.Logf("adjutant-acp: auth-keeper %s CLI exited 0 but credentials remain expired (retrying in %s)", cli, wait)
						}
					} else {
						wait := k.state.recordFailure(now)
						k.cfg.Logf("adjutant-acp: auth-keeper failed to parse reloaded %s (retrying in %s): %v", k.cfg.PrivatePath, wait, parseErr)
					}
				}
			}
		}
	}

	if !creds.access {
		return
	}

	workerBytes, err := encodeJSONMap(creds.worker)
	if err != nil {
		k.cfg.Logf("adjutant-acp: auth-keeper encode worker copy failed: %v", err)
		return
	}
	published, err := writeIfChanged(k.cfg.OutputPath, workerBytes, k.cfg.OutputMode)
	if err != nil {
		k.cfg.Logf("adjutant-acp: auth-keeper publish %s failed: %v", k.cfg.OutputPath, err)
		return
	}
	if published {
		k.cfg.Logf("adjutant-acp: auth-keeper published stripped %s worker credentials to %s", format.name, k.cfg.OutputPath)
	}
}

func (k *Keeper) readPrivateFile(path string, st *providerState, loginHint string) ([]byte, bool, bool) {
	data, err := os.ReadFile(path)
	if err != nil || len(bytes.TrimSpace(data)) == 0 {
		if !st.loggedPending {
			st.loggedPending = true
			k.cfg.Logf("adjutant-acp: auth-keeper pending-auth — waiting for %s (run: %s)", path, loginHint)
		}
		return nil, false, false
	}
	st.loggedPending = false
	sum := sha256.Sum256(data)
	changed := !st.hasPrivateHash || st.lastPrivateHash != sum
	st.lastPrivateHash = sum
	st.hasPrivateHash = true
	return data, changed, true
}

func runClaudeCLI(ctx context.Context, claudeBin string, args []string, claudeConfigDir string) error {
	if err := os.MkdirAll(claudeConfigDir, 0o700); err != nil {
		return fmt.Errorf("mkdir %s: %w", claudeConfigDir, err)
	}
	cmd := spawn.Tool(ctx, claudeBin, args, spawn.Options{
		Dir:  claudeConfigDir,
		Drop: []string{"ANTHROPIC_API_KEY", "CLAUDE_CONFIG_DIR"},
		Env:  []string{"CLAUDE_CONFIG_DIR=" + claudeConfigDir},
	})

	out, err := cmd.CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if len(msg) > 200 {
			msg = msg[:200] + "..."
		}
		if msg != "" {
			return fmt.Errorf("%w (%s)", err, msg)
		}
		return err
	}
	return nil
}

// StripClaudeCredentials returns a copy of root with claudeAiOauth refreshToken
// and refreshTokenExpiresAt removed for worker consumption.
func StripClaudeCredentials(root map[string]any) map[string]any {
	cloned := cloneMap(root)
	if oauthMap, ok := cloned["claudeAiOauth"].(map[string]any); ok {
		delete(oauthMap, "refreshToken")
		delete(oauthMap, "refreshTokenExpiresAt")
	}
	return cloned
}

func parseClaudeCredentials(raw []byte) (map[string]any, map[string]any, time.Time, error) {
	root, err := decodeJSONMap(raw)
	if err != nil {
		return nil, nil, time.Time{}, err
	}
	oauthMap, ok := nestedMap(root, "claudeAiOauth")
	if !ok {
		return nil, nil, time.Time{}, errors.New("missing claudeAiOauth object")
	}
	expiresAt := parseEpochTimestamp(oauthMap["expiresAt"])
	return root, oauthMap, expiresAt, nil
}

func decodeJSONMap(raw []byte) (map[string]any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var out map[string]any
	if err := dec.Decode(&out); err != nil {
		return nil, err
	}
	if out == nil {
		return nil, errors.New("JSON value is null")
	}
	return out, nil
}

func encodeJSONMap(v map[string]any) ([]byte, error) {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}

func cloneMap(src map[string]any) map[string]any {
	dst := make(map[string]any, len(src))
	for k, v := range src {
		dst[k] = cloneValue(v)
	}
	return dst
}

func cloneValue(v any) any {
	switch typed := v.(type) {
	case map[string]any:
		return cloneMap(typed)
	case []any:
		out := make([]any, len(typed))
		for i, elem := range typed {
			out[i] = cloneValue(elem)
		}
		return out
	default:
		return v
	}
}

func nestedMap(root map[string]any, key string) (map[string]any, bool) {
	v, ok := root[key]
	if !ok {
		return nil, false
	}
	m, ok := v.(map[string]any)
	return m, ok
}

func stringField(m map[string]any, key string) string {
	v, ok := m[key]
	if !ok {
		return ""
	}
	s, _ := v.(string)
	return strings.TrimSpace(s)
}

func parseEpochTimestamp(v any) time.Time {
	var raw int64
	switch n := v.(type) {
	case json.Number:
		parsed, err := n.Int64()
		if err != nil {
			f, fErr := n.Float64()
			if fErr != nil {
				return time.Time{}
			}
			parsed = int64(f)
		}
		raw = parsed
	case float64:
		raw = int64(n)
	case int64:
		raw = n
	case string:
		parsed, err := strconv.ParseInt(strings.TrimSpace(n), 10, 64)
		if err != nil {
			return time.Time{}
		}
		raw = parsed
	default:
		return time.Time{}
	}

	if raw <= 0 {
		return time.Time{}
	}
	if raw > 1_000_000_000_000 {
		return time.UnixMilli(raw).UTC()
	}
	return time.Unix(raw, 0).UTC()
}

// ClaudeExpiry returns the access token's expiry of a Claude credentials file.
// ok is false when the file has no usable expiry.
func ClaudeExpiry(raw []byte) (time.Time, bool) {
	_, _, exp, err := parseClaudeCredentials(raw)
	return exp, err == nil && !exp.IsZero()
}

// DefaultRefresh is the refresh that a Keeper runs without a RefreshFunc.
var DefaultRefresh RefreshFunc = runClaudeCLI
