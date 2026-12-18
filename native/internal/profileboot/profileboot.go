// SPDX-License-Identifier: Apache-2.0

// Package profileboot keeps a runner alive while its Hive profile cannot be
// used, so that a corrected profile is picked up without a restart.
package profileboot

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/Work-Fort/Adjutant/native/internal/drain"
	"github.com/Work-Fort/Adjutant/native/internal/network"
)

const (
	// MaxDelay caps the delay between attempts that start the agent.
	MaxDelay = 5 * time.Minute
	// MaxCheckDelay caps it when only files are checked, which costs nothing.
	MaxCheckDelay = 30 * time.Second

	noticeFile     = "profile-notice"
	maxErrorLength = 300
)

// Waiter handles failed attempts to apply a profile.
type Waiter struct {
	Ctl *drain.Controller
	// Poll returns the current profile revision in Hive (0 = no profile).
	Poll func(ctx context.Context) (int64, error)
	// Notify posts one notice for a revision; nil when there is no channel.
	Notify func(ctx context.Context) error
	// StateDir remembers the last notice, so a restart does not repeat it.
	StateDir string
	// Interval is the first delay. Hive is polled at least every 6 intervals.
	Interval time.Duration
	Logf     func(string, ...any)
	// Reason returns the health reason for a failure (nil: start_failed).
	Reason func(error) drain.Reason

	delay    time.Duration
	revision int64
}

// Failed reports that revision could not be used because of cause, and returns
// when it is time for the next attempt: after a delay that doubles up to
// maxDelay, or as soon as Hive has another revision. applied is the revision
// to report as applied (0 if the failure came before that). A drain requested
// meanwhile completes at once, because there is no turn and no message.
func (w *Waiter) Failed(ctx context.Context, revision, applied int64, cause error, maxDelay time.Duration) {
	if ctx.Err() != nil {
		return
	}
	interval := w.Interval
	if interval <= 0 {
		interval = 5 * time.Second
	}
	if w.delay == 0 || w.revision != revision {
		w.delay = interval
	} else {
		w.delay *= 2
	}
	w.delay = min(w.delay, maxDelay)
	w.revision = revision

	reason := Sanitize(cause)
	boot := drain.Boot{ProfileRevision: applied, Error: reason, AwaitingSignIn: errors.Is(cause, drain.ErrNoSignIn)}
	if w.Reason != nil {
		boot.Reason = w.Reason(cause)
	}
	w.Ctl.SetBoot(boot)
	w.Logf("cannot run on Hive profile_revision %d (next attempt in %s): %s", revision, w.delay, reason)
	w.notifyOnce(ctx, revision)

	deadline := time.Now().Add(w.delay)
	for ctx.Err() == nil {
		changed := w.Ctl.Changed()
		if w.Ctl.Active() {
			w.Ctl.Hold(ctx, func() error { return nil })
			continue
		}
		left := time.Until(deadline)
		if left <= 0 {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-changed:
			continue
		case <-time.After(min(left, 6*interval)):
		}
		if time.Until(deadline) <= 0 {
			return
		}
		if current, err := w.Poll(ctx); err != nil {
			w.Logf("polling Hive for a corrected profile failed: %s", Sanitize(err))
		} else if current != revision {
			w.Logf("Hive has profile_revision %d; trying again", current)
			return
		}
	}
}

func (w *Waiter) notifyOnce(ctx context.Context, revision int64) {
	if w.Notify == nil {
		return
	}
	path := filepath.Join(w.StateDir, noticeFile)
	mark := strconv.FormatInt(revision, 10)
	if data, err := os.ReadFile(path); err == nil && strings.TrimSpace(string(data)) == mark {
		return
	}
	if err := w.Notify(ctx); err != nil {
		w.Logf("posting the profile notice failed: %s", Sanitize(err))
		return
	}
	err := os.MkdirAll(w.StateDir, 0o700)
	if err == nil {
		err = os.WriteFile(path, []byte(mark+"\n"), 0o600)
	}
	if err != nil {
		w.Logf("the profile notice may be repeated: %v", err)
	}
}

// NoticeText is the Sharkfin notice for a failed profile. It leaves out the
// reason, which can name the credential_ref or endpoint.
func NoticeText(agent, account, harness, model string, revision int64) string {
	return fmt.Sprintf("⚠️ %s cannot run on its Hive profile (account=%s, harness=%s, model=%s, profile_revision=%d) and is not working. It keeps trying and recovers when the profile or its mounts are corrected. The reason is in the runner log and in `adjutant drain --status --json`.",
		agent, account, harness, model, revision)
}

// NoticeChannel returns the channel for notices: override if set ("none"
// disables them), else the project of a `<project>-lead|dev|worker` agent id
// or of handle, else "".
func NoticeChannel(override, agentID, handle string) string {
	if override == "none" {
		return ""
	}
	if override != "" {
		return strings.TrimPrefix(override, "#")
	}
	for _, role := range []string{"-lead", "-dev", "-worker"} {
		if project, ok := strings.CutSuffix(agentID, role); ok && project != "" {
			return project
		}
	}
	return handle
}

// secretPattern matches common API key and token shapes.
var secretPattern = regexp.MustCompile(`(?i)\b(sk-|sfk_|hvk_|ya29\.|AIza|eyJ|bearer\s+)[A-Za-z0-9._~+/=-]+|//[^/\s@]+@`)

// detailPatterns match what secretPattern leaves, in text that comes from a
// provider: partly masked keys, other token shapes and named values.
var detailPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)()\b(?:(?:sk-|sfk_|hvk_|ya29\.|AIza|eyJ|gh[a-z]_|github_pat_|bearer\s+)[^\s"',;]+|1//[A-Za-z0-9_-]+)`),
	regexp.MustCompile(`(?i)((?:api[ _-]?key|access[ _-]?token|refresh[ _-]?token|secret|password)(?: provided)?["']?\s*[:=]\s*["']?)[^\s"',;&]+`),
	regexp.MustCompile(`(?i)([?&](?:key|token|sig|signature)=)[^\s"'&]+`),
}

// minSecretLength keeps SanitizeDetail from replacing single letters.
const minSecretLength = 6

// SanitizeDetail is Sanitize for errors with text from a provider or agent,
// which can repeat a credential. It also removes the given secrets.
func SanitizeDetail(err error, secrets ...string) string {
	s := err.Error()
	for _, secret := range secrets {
		if len(secret) >= minSecretLength {
			s = strings.ReplaceAll(s, secret, "[redacted]")
		}
	}
	for _, p := range detailPatterns {
		s = p.ReplaceAllString(s, "${1}[redacted]")
	}
	return Sanitize(errors.New(s))
}

// Sanitize returns err as one short line without anything that looks like a
// secret or is the address of the proxy.
func Sanitize(err error) string {
	s := secretPattern.ReplaceAllString(strings.Join(strings.Fields(network.Redact(err.Error())), " "), "[redacted]")
	if r := []rune(s); len(r) > maxErrorLength {
		s = string(r[:maxErrorLength]) + "…"
	}
	return s
}
