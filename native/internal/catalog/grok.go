// SPDX-License-Identifier: Apache-2.0

package catalog

import "strings"

const (
	// Grok5DefaultWindow is the context window of grok-5 models unless one is
	// configured. A request whose prompt reaches 256k tokens is billed at twice
	// the price for all of its tokens (https://docs.x.ai/developers/pricing).
	Grok5DefaultWindow = 250_000
	// Grok5BetaMaxWindow is the whole window of grok-5-beta, input and output.
	Grok5BetaMaxWindow = 576_000
)

// IsGrok5 reports whether id names a Grok 5 model (grok-5, grok-5-beta, ...),
// also with a vendor prefix as in x-ai/grok-5-beta.
func IsGrok5(id string) bool {
	rest, ok := strings.CutPrefix(bareModelID(id), "grok-5")
	return ok && (rest == "" || rest[0] < '0' || rest[0] > '9')
}

// MaxWindow returns the documented window of a model that the runner knows, or 0.
func MaxWindow(id string) int {
	if bareModelID(id) == "grok-5-beta" {
		return Grok5BetaMaxWindow
	}
	return 0
}

func bareModelID(id string) string {
	id = strings.ToLower(strings.TrimSpace(id))
	return id[strings.LastIndexByte(id, '/')+1:]
}

// capGrok5Window keeps a reported window above the price step from becoming
// Hive's default setting, which the runner could not tell from a chosen one.
// The reported value stays visible as the maximum.
func capGrok5Window(m Model) Model {
	if IsGrok5(m.ID) && m.ContextWindow > Grok5DefaultWindow {
		m.MaxContextWindow = max(m.MaxContextWindow, m.ContextWindow)
		m.ContextWindow = Grok5DefaultWindow
	}
	return m
}
