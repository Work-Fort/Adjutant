// SPDX-License-Identifier: Apache-2.0

package webhook

import (
	"encoding/base64"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"
)

// Event types (the Standard Webhooks `type`) of workfort.adjutant.v1.
const (
	EventTurnFinished      = "turn.finished"
	EventAgentStateChanged = "agent.state_changed"
)

// KnownEvents lists every event type the runners emit, in the default order.
var KnownEvents = []string{EventTurnFinished, EventAgentStateChanged}

// DefaultTimeout bounds one delivery request when ADJUTANT_WEBHOOK_TIMEOUT is unset.
const DefaultTimeout = 5 * time.Second

// Environment variables read by LoadConfig.
const (
	EnvURLs       = "ADJUTANT_WEBHOOK_URLS"
	EnvSecretFile = "ADJUTANT_WEBHOOK_SECRET_FILE"
	EnvEvents     = "ADJUTANT_WEBHOOK_EVENTS"
	EnvTimeout    = "ADJUTANT_WEBHOOK_TIMEOUT"
)

// secretPrefix is the Standard Webhooks prefix of a base64 signing secret.
const secretPrefix = "whsec_"

// Config is the outbound webhook configuration. The zero value is disabled.
type Config struct {
	// URLs are the sinks every event is sent to; none disables the emitter.
	URLs []string
	// Key is the decoded Standard Webhooks signing key; nil sends no
	// webhook-signature header.
	Key []byte
	// Events are the enabled event types.
	Events []string
	// Timeout bounds one delivery request.
	Timeout time.Duration
}

// Enabled reports whether any sink is configured.
func (c Config) Enabled() bool { return len(c.URLs) > 0 }

// Wants reports whether event is enabled.
func (c Config) Wants(event string) bool { return slices.Contains(c.Events, event) }

// LoadConfig reads the ADJUTANT_WEBHOOK_* variables. readSecret reads the
// signing secret file (the runners' config.ReadSecretFile). The secret is
// never part of an error.
func LoadConfig(getenv func(string) string, readSecret func(string) (string, error)) (Config, error) {
	cfg := Config{Events: slices.Clone(KnownEvents), Timeout: DefaultTimeout}

	for _, raw := range splitList(getenv(EnvURLs)) {
		u, err := url.Parse(raw)
		if err != nil {
			return Config{}, fmt.Errorf("%s: entry %d is not a URL", EnvURLs, len(cfg.URLs)+1)
		}
		if u.Scheme != "http" && u.Scheme != "https" {
			return Config{}, fmt.Errorf("%s: entry %d must use http or https", EnvURLs, len(cfg.URLs)+1)
		}
		if u.Host == "" || u.Hostname() == "" {
			return Config{}, fmt.Errorf("%s: entry %d has no host", EnvURLs, len(cfg.URLs)+1)
		}
		cfg.URLs = append(cfg.URLs, raw)
	}

	if v := splitList(getenv(EnvEvents)); len(v) > 0 {
		cfg.Events = nil
		for _, ev := range v {
			if !slices.Contains(KnownEvents, ev) {
				return Config{}, fmt.Errorf("%s: unknown event %q (known: %s)", EnvEvents, ev, strings.Join(KnownEvents, ", "))
			}
			if !slices.Contains(cfg.Events, ev) {
				cfg.Events = append(cfg.Events, ev)
			}
		}
	}

	if v := strings.TrimSpace(getenv(EnvTimeout)); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d <= 0 {
			return Config{}, fmt.Errorf("%s: %q is not a positive duration", EnvTimeout, v)
		}
		cfg.Timeout = d
	}

	if path := strings.TrimSpace(getenv(EnvSecretFile)); path != "" {
		secret, err := readSecret(path)
		if err != nil {
			return Config{}, fmt.Errorf("%s: %w", EnvSecretFile, err)
		}
		key, err := DecodeSecret(secret)
		if err != nil {
			return Config{}, fmt.Errorf("%s: %w", EnvSecretFile, err)
		}
		cfg.Key = key
	}
	return cfg, nil
}

// DecodeSecret decodes a Standard Webhooks secret ("whsec_<base64>"; the
// prefix is optional) into the HMAC key.
func DecodeSecret(secret string) ([]byte, error) {
	b64 := strings.TrimPrefix(strings.TrimSpace(secret), secretPrefix)
	key, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return nil, errors.New("signing secret is not whsec_<base64>")
	}
	if len(key) == 0 {
		return nil, errors.New("signing secret is empty")
	}
	return key, nil
}

func splitList(s string) []string {
	var out []string
	for part := range strings.SplitSeq(s, ",") {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	return out
}
