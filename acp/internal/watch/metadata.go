// SPDX-License-Identifier: Apache-2.0

package watch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Sharkfin's limits for agent metadata.
const (
	maxMetadataValue = 128  // bytes of one value
	maxMetadataTotal = 1024 // bytes of the JSON
)

// Metadata describes what the agent runs on. Empty fields are unknown. It has
// no field for an endpoint, account or credential, which must stay private.
type Metadata struct {
	Runtime         string
	Harness         string
	HarnessVersion  string
	Model           string
	Provider        string
	AdjutantVersion string
}

// json returns the update for Sharkfin. It names every key, so that unknown
// ones are removed there. Too long values are shortened: Sharkfin would refuse
// the whole update.
func (m Metadata) json() string {
	label := metadataText(m.Harness)
	if model := metadataText(m.Model); label == "" {
		label = model
	} else if model != "" {
		label += " · " + model
	}
	update := map[string]*string{}
	for key, value := range map[string]string{
		"runtime":          m.Runtime,
		"harness":          m.Harness,
		"harness_version":  m.HarnessVersion,
		"model":            m.Model,
		"provider":         m.Provider,
		"adjutant_version": m.AdjutantVersion,
		"label":            label,
	} {
		update[key] = nil // null removes the key
		if value = shorten(metadataText(value), maxMetadataValue); value != "" {
			update[key] = &value
		}
	}
	encode := func() string {
		var buf bytes.Buffer
		enc := json.NewEncoder(&buf)
		enc.SetEscapeHTML(false)
		_ = enc.Encode(update) // strings cannot fail
		return strings.TrimSpace(buf.String())
	}
	out := encode()
	// Only reached by long values full of characters that JSON escapes.
	for _, key := range []string{"label", "harness_version", "adjutant_version"} {
		if len(out) > maxMetadataTotal {
			update[key] = nil
			out = encode()
		}
	}
	return out
}

// metadataText returns s as one line of valid UTF-8, or "" for a URL, which
// could name a host.
func metadataText(s string) string {
	if strings.Contains(s, "://") {
		return ""
	}
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, strings.ToValidUTF8(s, ""))
	return strings.TrimSpace(s)
}

// shorten cuts s to at most limit bytes without splitting a character.
func shorten(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	const ellipsis = "…"
	cut := limit - len(ellipsis)
	for !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + ellipsis
}

// MetadataPublisher keeps the agent's metadata in Sharkfin up to date. A nil
// MetadataPublisher does nothing. It is not safe for concurrent use.
type MetadataPublisher struct {
	SharkfinBin string
	Timeout     time.Duration // of one call (2s)
	Logf        func(string, ...any)

	published string // what Sharkfin has; "" = unknown
	failing   bool   // the last call failed, which was logged
	stopped   bool   // the CLI or server does not support metadata
}

// Publish sends m unless Sharkfin already has it. Call it before a turn:
// Sharkfin copies the metadata onto each message as it is sent. It waits at
// most Timeout for the result. After a failure the next call tries again.
func (p *MetadataPublisher) Publish(ctx context.Context, m Metadata) {
	if p == nil || p.stopped || ctx.Err() != nil {
		return
	}
	update := m.json()
	if update == p.published {
		return
	}
	timeout := p.Timeout
	if timeout <= 0 {
		timeout = 2 * time.Second
	}
	err := runCLI(ctx, p.SharkfinBin, timeout, "metadata", "set", "--json", update)
	if err == nil {
		if p.failing {
			p.Logf("sharkfin: publishing the agent metadata works again")
		}
		p.published, p.failing = update, false
		return
	}
	p.published = "" // it may have arrived
	switch {
	case ctx.Err() != nil: // shutting down
	case errors.Is(err, errUnsupported):
		p.stopped = true
		p.Logf("sharkfin: agent metadata is not published until the next start: %v", err)
	case !p.failing:
		p.failing = true
		p.Logf("sharkfin: publishing the agent metadata failed, will retry before the next turn: %v", err)
	}
}
