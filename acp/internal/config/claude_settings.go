// SPDX-License-Identifier: Apache-2.0

package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
)

const (
	// ClaudeSettingsJSONEnv holds a JSON object merged into Claude Code's
	// settings.json.
	ClaudeSettingsJSONEnv = "ADJUTANT_CLAUDE_SETTINGS_JSON"
	// ClaudeSettingsJSONFileEnv names a file with such a JSON object. The
	// inline variable takes precedence.
	ClaudeSettingsJSONFileEnv = "ADJUTANT_CLAUDE_SETTINGS_JSON_FILE"
)

// loadClaudeSettingsOverlay reads the settings overlay of
// ADJUTANT_CLAUDE_SETTINGS_JSON or ADJUTANT_CLAUDE_SETTINGS_JSON_FILE. It
// returns nil, nil when neither is set, and nil and the reason when the
// overlay cannot be used (the caller logs it and goes on without it).
func loadClaudeSettingsOverlay(getenv func(string) string) (map[string]any, error) {
	source := ClaudeSettingsJSONEnv
	raw := []byte(strings.TrimSpace(getenv(ClaudeSettingsJSONEnv)))
	if len(raw) == 0 {
		path := strings.TrimSpace(getenv(ClaudeSettingsJSONFileEnv))
		if path == "" {
			return nil, nil
		}
		source = ClaudeSettingsJSONFileEnv
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("%s: read %s: %w", source, path, err)
		}
		raw = bytes.TrimSpace(data)
	}
	var overlay map[string]any
	if err := json.Unmarshal(raw, &overlay); err != nil {
		var typeErr *json.UnmarshalTypeError
		if errors.As(err, &typeErr) {
			return nil, fmt.Errorf("%s: not a JSON object", source)
		}
		return nil, fmt.Errorf("%s: invalid JSON: %w", source, err)
	}
	if overlay == nil { // "null"
		return nil, fmt.Errorf("%s: not a JSON object", source)
	}
	return overlay, nil
}
