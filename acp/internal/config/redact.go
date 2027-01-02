// SPDX-License-Identifier: Apache-2.0

package config

import (
	"fmt"
	"log/slog"
)

// redactedValue replaces a secret in printed or logged configuration.
const redactedValue = "[REDACTED]"

// configPrint is Config without its methods, so String can print the fields
// with fmt without calling itself.
type configPrint Config

// redacted returns a copy of c whose secrets (Anthropic API key, Copilot
// GitHub token, xAI API key, Hive token, webhook signing key) are replaced, so the copy is
// safe to print. File paths stay visible; they are not secrets.
func (c Config) redacted() configPrint {
	for _, s := range []*string{&c.AnthropicAPIKey, &c.CopilotGitHubToken, &c.XAIAPIKey, &c.HiveToken} {
		if *s != "" {
			*s = redactedValue
		}
	}
	if len(c.Webhook.Key) > 0 {
		c.Webhook.Key = []byte(redactedValue)
	}
	return configPrint(c)
}

// String prints the configuration with its secrets redacted, so a Config
// printed by accident (%v, %+v, %s) never shows a credential.
func (c Config) String() string { return fmt.Sprintf("%+v", c.redacted()) }

// GoString is String for %#v.
func (c Config) GoString() string { return fmt.Sprintf("%#v", c.redacted()) }

// LogValue keeps secrets out of slog output.
func (c Config) LogValue() slog.Value { return slog.StringValue(c.String()) }
