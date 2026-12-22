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

// redacted returns a copy of c whose secrets (API key, Hive token, webhook
// signing key) are replaced, so the copy is safe to print.
func (c Config) redacted() configPrint {
	if c.OpenAIAPIKey != "" {
		c.OpenAIAPIKey = redactedValue
	}
	if c.HiveToken != "" {
		c.HiveToken = redactedValue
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
