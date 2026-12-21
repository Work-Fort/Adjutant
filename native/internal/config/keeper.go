// SPDX-License-Identifier: Apache-2.0

package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// KeeperSettings configure the ChatGPT plan keeper (--auth-keeper).
type KeeperSettings struct {
	// Enabled is ADJUTANT_AUTH_KEEPER (the --auth-keeper flag also enables it).
	Enabled bool
	// ShareDir turns on the multi-account mode: the token of each account goes
	// to <ShareDir>/<credential_ref>/access-token (ADJUTANT_AUTH_KEEPER_SHARE_DIR).
	ShareDir string
	// Account is the Hive account name of the single-account mode (ADJUTANT_AUTH_KEEPER_ACCOUNT).
	Account string
	// OutputPath receives its access token alone (ADJUTANT_AUTH_KEEPER_CHATGPT_OUT).
	OutputPath string
	// StateDir is the private directory of the sign-in
	// (ADJUTANT_AUTH_KEEPER_STATE_DIR, default <ADJUTANT_STATE_DIR>/chatgpt-keeper).
	StateDir       string
	Interval       time.Duration
	ProbeInterval  time.Duration // ChatGPT access token checks (0 disables)
	RefreshLead    time.Duration
	RefreshTimeout time.Duration
	RequestTTL     time.Duration
	OutputMode     os.FileMode
}

// CheckMode refuses settings of both modes together, and of neither.
func (k KeeperSettings) CheckMode() error {
	single := k.Account != "" || k.OutputPath != ""
	switch {
	case k.ShareDir != "" && single:
		return errors.New("ADJUTANT_AUTH_KEEPER_SHARE_DIR (all accounts) cannot be combined with ADJUTANT_AUTH_KEEPER_ACCOUNT or ADJUTANT_AUTH_KEEPER_CHATGPT_OUT (one account)")
	case k.ShareDir == "" && !single:
		return errors.New("ADJUTANT_AUTH_KEEPER_SHARE_DIR (all accounts), or ADJUTANT_AUTH_KEEPER_ACCOUNT with ADJUTANT_AUTH_KEEPER_CHATGPT_OUT (one account), is required")
	}
	return nil
}

// maxKeeperRequestTTL is the longest life of a sign-in request in Hive.
const maxKeeperRequestTTL = 48 * time.Hour

// LoadKeeper reads the keeper settings. Invalid values are errors: the keeper
// holds a sign-in that a wrong setting could lose.
func LoadKeeper(getenv func(string) string) (KeeperSettings, error) {
	enabled, err := envBool(getenv, "ADJUTANT_AUTH_KEEPER", false)
	if err != nil {
		return KeeperSettings{}, err
	}
	k := KeeperSettings{
		Enabled:    enabled,
		ShareDir:   strings.TrimSpace(getenv("ADJUTANT_AUTH_KEEPER_SHARE_DIR")),
		Account:    strings.TrimSpace(getenv("ADJUTANT_AUTH_KEEPER_ACCOUNT")),
		OutputPath: strings.TrimSpace(getenv("ADJUTANT_AUTH_KEEPER_CHATGPT_OUT")),
		StateDir:   strings.TrimSpace(getenv("ADJUTANT_AUTH_KEEPER_STATE_DIR")),
	}
	if k.StateDir == "" {
		k.StateDir = filepath.Join(envString(getenv, "ADJUTANT_STATE_DIR", "/state"), "chatgpt-keeper")
	}
	k.ProbeInterval = 5 * time.Minute
	if v := strings.TrimSpace(getenv("ADJUTANT_AUTH_KEEPER_PROBE_INTERVAL")); v != "" {
		interval, err := time.ParseDuration(v)
		if err != nil || interval < 0 {
			return KeeperSettings{}, fmt.Errorf("ADJUTANT_AUTH_KEEPER_PROBE_INTERVAL must be a non-negative duration, got %q", v)
		}
		k.ProbeInterval = interval
	}
	for _, d := range []struct {
		key string
		def time.Duration
		dst *time.Duration
	}{
		{"ADJUTANT_AUTH_KEEPER_INTERVAL", 5 * time.Second, &k.Interval},
		{"ADJUTANT_AUTH_KEEPER_REFRESH_LEAD", 5 * time.Minute, &k.RefreshLead},
		{"ADJUTANT_AUTH_KEEPER_REFRESH_TIMEOUT", 30 * time.Second, &k.RefreshTimeout},
		{"ADJUTANT_AUTH_KEEPER_REQUEST_TTL", 24 * time.Hour, &k.RequestTTL},
	} {
		*d.dst = d.def
		if v := strings.TrimSpace(getenv(d.key)); v != "" {
			parsed, err := time.ParseDuration(v)
			if err != nil || parsed <= 0 {
				return KeeperSettings{}, fmt.Errorf("%s must be a positive duration, got %q", d.key, v)
			}
			*d.dst = parsed
		}
	}
	if k.RequestTTL > maxKeeperRequestTTL {
		return KeeperSettings{}, fmt.Errorf("ADJUTANT_AUTH_KEEPER_REQUEST_TTL must be at most %s, got %s", maxKeeperRequestTTL, k.RequestTTL)
	}
	k.OutputMode = 0o600
	if v := strings.TrimSpace(getenv("ADJUTANT_AUTH_KEEPER_OUTPUT_MODE")); v != "" {
		mode, err := strconv.ParseUint(v, 8, 32)
		if err != nil || mode == 0 || mode > 0o777 {
			return KeeperSettings{}, fmt.Errorf("ADJUTANT_AUTH_KEEPER_OUTPUT_MODE must be an octal file mode such as 0640, got %q", v)
		}
		k.OutputMode = os.FileMode(mode)
	}
	return k, nil
}
