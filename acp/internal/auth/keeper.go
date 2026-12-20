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
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	minRefreshBackoff     = 30 * time.Second
	maxRefreshBackoff     = 15 * time.Minute
	minNoopRefreshSpacing = 15 * time.Second
	maxNoopRefreshSpacing = 1 * time.Minute
)

var defaultClaudeRefreshArgs = []string{"-p", "--no-session-persistence", "--output-format", "text", "Reply OK"}

// RefreshFunc invokes an unmodified external CLI against claudeConfigDir so the
// CLI refreshes and persists its private credential file on disk.
type RefreshFunc func(ctx context.Context, claudeBin string, args []string, claudeConfigDir string) error

// KeeperConfig configures the single-writer auth-keeper refresh and publish loop.
type KeeperConfig struct {
	Interval       time.Duration
	RefreshLead    time.Duration
	RefreshTimeout time.Duration
	OutputMode     os.FileMode

	ClaudePrivatePath string
	ClaudeOutputPath  string
	ClaudeBin         string
	ClaudeRefreshArgs []string

	RefreshFunc RefreshFunc
	Now         func() time.Time
	Logf        func(format string, args ...any)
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

// Keeper monitors private Claude credentials (including refreshToken), triggers
// unmodified claude CLI refreshes ahead of expiry so rotated refresh tokens
// persist in private storage, and publishes refreshToken-stripped worker copies
// atomically for worker VMs.
type Keeper struct {
	cfg   KeeperConfig
	state providerState
}

// NewKeeper validates cfg, applies defaults, and returns a ready Keeper.
func NewKeeper(cfg KeeperConfig) (*Keeper, error) {
	if strings.TrimSpace(cfg.ClaudePrivatePath) == "" {
		return nil, errors.New("claude private credentials path is required")
	}
	if strings.TrimSpace(cfg.ClaudeOutputPath) == "" {
		return nil, errors.New("claude output path is required (set ADJUTANT_AUTH_KEEPER_CLAUDE_OUT or ADJUTANT_CLAUDE_CREDENTIALS_FILE)")
	}
	if filepath.Clean(cfg.ClaudeOutputPath) == filepath.Clean(cfg.ClaudePrivatePath) {
		return nil, fmt.Errorf("claude output path %q must differ from private path %q", cfg.ClaudeOutputPath, cfg.ClaudePrivatePath)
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
	if strings.TrimSpace(cfg.ClaudeBin) == "" {
		cfg.ClaudeBin = "claude"
	}
	if len(cfg.ClaudeRefreshArgs) == 0 {
		cfg.ClaudeRefreshArgs = append([]string(nil), defaultClaudeRefreshArgs...)
	}
	if cfg.RefreshFunc == nil {
		cfg.RefreshFunc = runClaudeCLI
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

// Step performs one keeper reconciliation cycle on the private Claude credential file.
func (k *Keeper) Step(ctx context.Context) {
	claudeDir := filepath.Dir(k.cfg.ClaudePrivatePath)
	raw, changedOnDisk, ready := k.readPrivateFile(
		k.cfg.ClaudePrivatePath,
		&k.state,
		fmt.Sprintf("CLAUDE_CONFIG_DIR=%s claude /login", claudeDir),
	)
	if !ready {
		return
	}
	if changedOnDisk {
		k.state.resetRetry()
	}

	root, oauthMap, expiresAt, err := parseClaudeCredentials(raw)
	if err != nil {
		k.cfg.Logf("adjutant-acp: auth-keeper parse %s failed: %v", k.cfg.ClaudePrivatePath, err)
		return
	}

	refreshToken := stringField(oauthMap, "refreshToken")
	now := k.cfg.Now().UTC()

	if (expiresAt.IsZero() || now.Add(k.cfg.RefreshLead).After(expiresAt)) && refreshToken != "" {
		if k.state.nextRefreshRetry.IsZero() || !now.Before(k.state.nextRefreshRetry) {
			refreshCtx, cancel := context.WithTimeout(ctx, k.cfg.RefreshTimeout)
			refErr := k.cfg.RefreshFunc(refreshCtx, k.cfg.ClaudeBin, k.cfg.ClaudeRefreshArgs, claudeDir)
			cancel()

			if refErr != nil {
				wait := k.state.recordFailure(now)
				k.cfg.Logf("adjutant-acp: auth-keeper claude CLI refresh failed (retrying in %s): %v", wait, refErr)
			} else {
				reloaded, reloadErr := os.ReadFile(k.cfg.ClaudePrivatePath)
				if reloadErr != nil || len(bytes.TrimSpace(reloaded)) == 0 {
					wait := k.state.recordFailure(now)
					k.cfg.Logf("adjutant-acp: auth-keeper failed to re-read %s after CLI refresh (retrying in %s): %v", k.cfg.ClaudePrivatePath, wait, reloadErr)
				} else {
					k.state.lastPrivateHash = sha256.Sum256(reloaded)
					k.state.hasPrivateHash = true
					if newRoot, newOAuth, newExp, parseErr := parseClaudeCredentials(reloaded); parseErr == nil {
						root, oauthMap, expiresAt = newRoot, newOAuth, newExp
						switch {
						case !expiresAt.IsZero() && expiresAt.After(now.Add(k.cfg.RefreshLead)):
							k.state.resetRetry()
							k.cfg.Logf("adjutant-acp: auth-keeper refreshed Claude credentials via unmodified claude CLI (expires %s)", expiresAt.Format(time.RFC3339))
						case expiresAt.After(now):
							// claude succeeded with a still-valid access token without refreshing yet; throttle until near expiry.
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
							k.cfg.Logf("adjutant-acp: auth-keeper claude CLI exited 0 but credentials remain expired (retrying in %s)", wait)
						}
					} else {
						wait := k.state.recordFailure(now)
						k.cfg.Logf("adjutant-acp: auth-keeper failed to parse reloaded %s (retrying in %s): %v", k.cfg.ClaudePrivatePath, wait, parseErr)
					}
				}
			}
		}
	}

	if stringField(oauthMap, "accessToken") == "" {
		return
	}

	stripped := StripClaudeCredentials(root)
	workerBytes, err := encodeJSONMap(stripped)
	if err != nil {
		k.cfg.Logf("adjutant-acp: auth-keeper encode worker copy failed: %v", err)
		return
	}
	published, err := writeIfChanged(k.cfg.ClaudeOutputPath, workerBytes, k.cfg.OutputMode)
	if err != nil {
		k.cfg.Logf("adjutant-acp: auth-keeper publish %s failed: %v", k.cfg.ClaudeOutputPath, err)
		return
	}
	if published {
		k.cfg.Logf("adjutant-acp: auth-keeper published stripped Claude worker credentials to %s", k.cfg.ClaudeOutputPath)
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
	cmd := exec.CommandContext(ctx, claudeBin, args...)
	cmd.Dir = claudeConfigDir
	cmd.Env = filteredEnvWithout(os.Environ(), "ANTHROPIC_API_KEY", "CLAUDE_CONFIG_DIR")
	cmd.Env = append(cmd.Env, "CLAUDE_CONFIG_DIR="+claudeConfigDir)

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

func filteredEnvWithout(environ []string, stripKeys ...string) []string {
	out := make([]string, 0, len(environ))
	for _, kv := range environ {
		key, _, found := strings.Cut(kv, "=")
		if !found {
			continue
		}
		skip := false
		for _, k := range stripKeys {
			if key == k {
				skip = true
				break
			}
		}
		if !skip {
			out = append(out, kv)
		}
	}
	return out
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
