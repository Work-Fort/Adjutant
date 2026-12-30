// SPDX-License-Identifier: Apache-2.0

package watch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Workers of a project share one Sharkfin identity, so they cannot publish
// their metadata on it. Instead the Sharkfin CLI reads the file named by
// SenderMetadataEnv on each send and puts its metadata on that message.
const (
	SenderMetadataEnv  = "SHARKFIN_SENDER_METADATA_FILE"
	SenderMetadataFile = "sharkfin-sender-metadata.json" // in the state directory, or the tool directory in a split-UID run
)

// Sharkfin's limits for agent metadata.
const (
	maxMetadataValue = 128  // bytes of one value
	maxMetadataTotal = 1024 // bytes of the JSON
)

// Metadata describes what the agent runs on. Empty fields are unknown. It has
// no field for an endpoint or credential, which must stay private.
type Metadata struct {
	// Account is the Hive account name in use (such as claude-work), never a
	// credential, token or email: anything but a plain name is left out.
	Account string
	// HoldTarget is Flow's hold target of this run (FLOW_HOLD_TARGET, such
	// as worker:wkr_wi_1), read once at startup. Anything but
	// <agent|worker>:<id> is left out; it is never built by the runner.
	HoldTarget      string
	Runtime         string
	Harness         string
	HarnessVersion  string
	Model           string
	RequestedModel  string
	ResolvedModel   string
	Provider        string
	AdjutantVersion string
	// ProfileRevision is the revision of the applied Hive profile, sent as a
	// decimal string; 0 is unknown (always for a dispatch profile).
	ProfileRevision int64
}

// VersionedModel preserves a concrete version in a model ID. Pass only an
// observed session or provider model, never a request target, catalog
// match or profile hint. Bare aliases do not identify a version.
var versionedID = regexp.MustCompile(`^(?:[A-Za-z0-9_.-]+/)?(?:claude-(?:opus|sonnet|haiku|fable)-[0-9]+[.-][0-9]+|[A-Za-z][A-Za-z0-9_-]*-[0-9]+\.[0-9]+)(?:-[A-Za-z0-9_.-]+)?$`)

func VersionedModel(id string) string {
	if len(id) <= maxMetadataValue && versionedID.MatchString(id) {
		return id
	}
	return ""
}

// values returns m's keys for Sharkfin, cleaned and shortened; "" = unknown.
func (m Metadata) values() map[string]string {
	label := metadataText(m.Harness)
	if model := metadataText(m.Model); label == "" {
		label = model
	} else if model != "" {
		label += " · " + model
	}
	out := map[string]string{}
	for key, value := range map[string]string{
		"runtime":          m.Runtime,
		"harness":          m.Harness,
		"harness_version":  m.HarnessVersion,
		"model":            m.Model,
		"requested_model":  m.RequestedModel,
		"resolved_model":   m.ResolvedModel,
		"provider":         m.Provider,
		"adjutant_version": m.AdjutantVersion,
		"account":          accountName(m.Account),
		"profile_revision": revisionText(m.ProfileRevision),
		"label":            label,
	} {
		out[key] = shorten(metadataText(value), maxMetadataValue)
	}
	// Never shortened: a cut target would name another one. The contract
	// allows up to 135 bytes (kind, colon, 128 ID characters).
	out["hold_target"] = HoldTarget(m.HoldTarget)
	return out
}

// accountNames are plain Hive account names. Anything else, such as an email,
// a URL or a token with spaces, is not published.
var accountNames = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)

// accountName returns account if it is a plain account name, else "".
func accountName(account string) string {
	account = strings.TrimSpace(account)
	if len(account) <= maxMetadataValue && accountNames.MatchString(account) {
		return account
	}
	return ""
}

// holdTargets are the hold targets Sharkfin accepts (the agreed contract).
var holdTargets = regexp.MustCompile(`^(agent|worker):[A-Za-z0-9._-]{1,128}$`)

// HoldTarget returns target if it is a valid hold target, else "". It does
// not trim or otherwise repair the value.
func HoldTarget(target string) string {
	if holdTargets.MatchString(target) {
		return target
	}
	return ""
}

// revisionText returns revision as a decimal string, or "" unless positive.
func revisionText(revision int64) string {
	if revision <= 0 {
		return ""
	}
	return strconv.FormatInt(revision, 10)
}

// encodeMetadata returns v as compact JSON without HTML escaping.
func encodeMetadata(v any) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v) // strings cannot fail
	return strings.TrimSpace(buf.String())
}

// trimmedKeys are dropped, in this order, while the JSON is too long. Only
// reached with long values or characters that JSON escapes.
var trimmedKeys = []string{"label", "harness_version", "adjutant_version", "requested_model", "resolved_model", "provider", "profile_revision", "hold_target", "account", "runtime"}

// json returns the update for Sharkfin. It names every key, so that unknown
// ones are removed there. Too long values are shortened: Sharkfin would refuse
// the whole update.
func (m Metadata) json() string {
	update := map[string]*string{}
	for key, value := range m.values() {
		update[key] = nil // null removes the key
		if value != "" {
			update[key] = &value
		}
	}
	out := encodeMetadata(update)
	for _, key := range trimmedKeys {
		if len(out) > maxMetadataTotal {
			update[key] = nil
			out = encodeMetadata(update)
		}
	}
	return out
}

// SenderJSON returns m as the flat string map that the Sharkfin CLI puts on
// each message it sends (SenderMetadataEnv). Unknown keys are left out, not
// null; otherwise it follows the limits of json.
func (m Metadata) SenderJSON() string {
	sender := map[string]string{}
	for key, value := range m.values() {
		if value != "" {
			sender[key] = value
		}
	}
	out := encodeMetadata(sender)
	for _, key := range trimmedKeys {
		if len(out) > maxMetadataTotal {
			delete(sender, key)
			out = encodeMetadata(sender)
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
	case permanent(err):
		p.stopped = true
		p.Logf("sharkfin: agent metadata is not published until the next start: %v", err)
	case !p.failing:
		p.failing = true
		p.Logf("sharkfin: publishing the agent metadata failed, will retry before the next turn: %v", err)
	}
}

// MetadataFile keeps the sender metadata file (SenderMetadataEnv) up to date.
// A nil MetadataFile or one without Path does nothing. It is not safe for
// concurrent use.
type MetadataFile struct {
	Path string
	// Mode is the file's permission bits; 0 means 0o600. A split-UID runner
	// sets 0o640 so the tool group can read the file but not change it.
	Mode os.FileMode
	Logf func(string, ...any)

	written string // what the file has; "" = unknown
	failing bool   // the last write failed, which was logged
}

// Write puts m into the file unless it already has it. Call it before a turn.
// A failure is logged once and does not stop the turn: messages then go out
// without metadata. The next call tries again.
func (f *MetadataFile) Write(m Metadata) {
	if f == nil || f.Path == "" {
		return
	}
	data := m.SenderJSON()
	if data == f.written {
		return
	}
	err := writeFileAtomic(f.Path, []byte(data+"\n"), f.mode())
	if err == nil {
		if f.failing {
			f.logf("sharkfin: writing the sender metadata works again")
		}
		f.written, f.failing = data, false
		return
	}
	f.written = ""
	if !f.failing {
		f.failing = true
		f.logf("sharkfin: writing the sender metadata failed, will retry before the next turn: %v", err)
	}
}

// Remove deletes the file, so that nothing an earlier run left there is put on
// messages, and makes the next Write write it.
func (f *MetadataFile) Remove() {
	if f == nil || f.Path == "" {
		return
	}
	f.written = ""
	if err := os.Remove(f.Path); err != nil && !errors.Is(err, os.ErrNotExist) {
		f.logf("sharkfin: removing the old sender metadata failed: %v", err)
	}
}

func (f *MetadataFile) mode() os.FileMode {
	if f.Mode == 0 {
		return 0o600
	}
	return f.Mode
}

func (f *MetadataFile) logf(format string, args ...any) {
	if f.Logf != nil {
		f.Logf(format, args...)
	}
}

// writeFileAtomic replaces path with data, so that readers see either the old
// or the new content.
func writeFileAtomic(path string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	_, err = tmp.Write(data)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chmod(name, mode)
	}
	if err == nil {
		err = os.Rename(name, path)
	}
	if err != nil {
		_ = os.Remove(name)
	}
	return err
}
