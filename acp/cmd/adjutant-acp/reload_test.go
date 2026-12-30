// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Work-Fort/Adjutant/acp/internal/config"
	"github.com/Work-Fort/Adjutant/acp/internal/hive"
)

func (p *profileHive) reported() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return strings.Join(p.reports, ", ")
}

// starts counts how often the agent was started.
func (d *profileDaemon) starts() int {
	return strings.Count(d.file("fake-acp.args"), "\n")
}

// turn delivers a message and waits until the agent has it.
func (d *profileDaemon) turn(name string) {
	d.t.Helper()
	n := len(d.prompts())
	d.deliver(name+".msg", name)
	d.waitPrompts(n + 1)
}

func reloadDaemon(t *testing.T) *profileDaemon {
	t.Helper()
	d := newProfileDaemon(t, claudeProfile("opus-y", "claude", 4), map[string]string{"ADJUTANT_ACP_MODE": "claude"})
	d.write("auth/claude2/.credentials.json", `{"token":"SHARED-TOKEN-claude2"}`)
	d.start()
	d.waitReady(4)
	d.waitFor("the boot report", func() bool { return d.hive.reported() == "4 claude-agent-acp opus-y" })
	d.turn("first")
	return d
}

// A new model applies in the live session at the next turn.
func TestTurnBoundaryModelReload(t *testing.T) {
	d := reloadDaemon(t)
	d.hive.set(claudeProfile("opus-z", "claude", 5))
	d.turn("second")
	if got := d.file("fake-acp.models"); got != "opus-y\nopus-z\n" {
		t.Errorf("models %q", got)
	}
	if d.starts() != 1 {
		t.Errorf("agent started %d times, want 1 (the session is kept)", d.starts())
	}
	d.waitReady(5)
	d.waitFor("the reload report", func() bool {
		return d.hive.reported() == "4 claude-agent-acp opus-y, 5 claude-agent-acp opus-z"
	})
	if p := d.prompts(); !strings.Contains(p[0], "WorkFort agent") || strings.Contains(p[1], "WorkFort agent") {
		t.Errorf("the bootstrap must not be sent again in the kept session: %q", p)
	}
}

// A model the live session refuses applies in a new session.
func TestTurnBoundaryModelReloadRestartsWhenRefused(t *testing.T) {
	d := reloadDaemon(t)
	d.write("refuse-once", "")
	d.hive.set(claudeProfile("opus-z", "claude", 5))
	d.turn("second")
	if got := d.file("fake-acp.models"); got != "opus-y\nopus-z\nopus-z\n" {
		t.Errorf("models %q", got)
	}
	if d.starts() != 2 {
		t.Errorf("agent started %d times, want 2", d.starts())
	}
	d.waitReady(5)
	d.waitFor("the reload report", func() bool { return strings.HasSuffix(d.hive.reported(), "5 claude-agent-acp opus-z") })
}

// Another mounted credential_ref applies in a new session with its credentials.
func TestTurnBoundaryCredentialReload(t *testing.T) {
	d := reloadDaemon(t)
	d.hive.set(claudeProfile("opus-y", "claude2", 5))
	d.turn("second")
	if d.starts() != 2 {
		t.Errorf("agent started %d times, want 2", d.starts())
	}
	if got := d.file("state/claude/.credentials.json"); !strings.Contains(got, "SHARED-TOKEN-claude2") {
		t.Errorf("credentials not synced: %q", got)
	}
	d.waitReady(5)
	d.waitFor("the reload report", func() bool { return strings.HasSuffix(d.hive.reported(), "5 claude-agent-acp opus-y") })
}

// Profiles that need a replacement are skipped once each: the agent keeps
// running on its profile, which stays the applied one.
func TestTurnBoundaryReloadSkips(t *testing.T) {
	d := reloadDaemon(t)
	if err := os.Remove(filepath.Join(d.root, "tools/bin/agy")); err != nil {
		t.Fatal(err)
	}
	for i, profile := range []string{
		`{"runtime":"adjutant-native","provider":"openai-compatible","model":"m","profile_revision":5}`,
		agyProfile("", 6),                     // agy is not installed
		claudeProfile("opus-z", "nope", 7),    // not mounted
		claudeProfile("opus-z", "Bad/Ref", 8), // invalid
		claudeProfile("bad-model", "claude", 9),
	} {
		rev := 5 + i
		d.hive.set(profile)
		d.turn(fmt.Sprintf("skip-%d-a", rev))
		d.turn(fmt.Sprintf("skip-%d-b", rev))
		want := fmt.Sprintf("Hive profile_revision %d cannot be applied in place", rev)
		if got := strings.Count(d.logs.String(), want); got != 1 {
			t.Fatalf("revision %d: logged %d times", rev, got)
		}
		if s := d.status(); s.Revision != 4 || !s.Ready {
			t.Fatalf("revision %d: status %+v", rev, s)
		}
	}
	// Each skipped revision is reported once, naming the applied revision 4.
	want := strings.TrimSuffix(strings.Repeat("4 claude-agent-acp opus-y, ", 6), ", ")
	d.waitFor("the skip reports", func() bool { return d.hive.reported() == want })
	// Only the refused model restarted the agent: once to try it, once to go
	// back to the applied profile.
	if d.starts() != 3 {
		t.Errorf("agent started %d times, want 3", d.starts())
	}
	if models := strings.Fields(d.file("fake-acp.models")); models[len(models)-1] != "opus-y" {
		t.Errorf("models %v", models)
	}
}

func TestProfileReloaderCheck(t *testing.T) {
	applied := int64(3)
	var fetched *config.Profile
	var fetchErr, applyErr error
	applies := 0
	var logs []string
	var skipReports []int64 // the applied revision each Skipped call reports
	r := &profileReloader{
		Skipped: func(context.Context) { skipReports = append(skipReports, applied) },
		Fetch:   func(context.Context) (*config.Profile, error) { return fetched, fetchErr },
		Applied: func() int64 { return applied },
		Apply: func(_ context.Context, p *config.Profile) error {
			applies++
			if applyErr == nil {
				applied = p.ProfileRevision
			}
			return applyErr
		},
		Logf: func(f string, a ...any) { logs = append(logs, fmt.Sprintf(f, a...)) },
	}
	ctx := context.Background()
	fetchErr = errors.New("HTTP 503")
	if r.Check(ctx) || r.Check(ctx) || len(logs) != 1 {
		t.Fatalf("fetch failure: logs %v", logs)
	}
	fetchErr = nil
	fetched = &config.Profile{ProfileRevision: 3}
	if r.Check(ctx) || applies != 0 {
		t.Fatal("applied the same revision")
	}
	fetched = &config.Profile{ProfileRevision: 4}
	applyErr = config.ErrNoBinary
	if r.Check(ctx) || r.Check(ctx) || applies != 1 || applied != 3 || len(logs) != 2 {
		t.Fatalf("skip: applies=%d applied=%d logs=%v", applies, applied, logs)
	}
	if fmt.Sprint(skipReports) != "[3]" {
		t.Fatalf("skip reports %v, want one naming revision 3", skipReports)
	}
	fetched, applyErr = &config.Profile{ProfileRevision: 5}, nil
	if !r.Check(ctx) || applied != 5 {
		t.Fatalf("reload: applied=%d", applied)
	}
	if fmt.Sprint(skipReports) != "[3]" {
		t.Fatalf("a reload called Skipped: %v", skipReports)
	}
}

// withAllot adds Hive's allot_account / allot_provider (Hive v0.48.0+) to a
// profile from claudeProfile.
func withAllot(profile, account, provider string) string {
	return strings.Replace(profile, `"account":"claude-personal",`,
		fmt.Sprintf(`"account":"claude-personal","allot_account":%q,"allot_provider":%q,`, account, provider), 1)
}

// A revision that changes only the Allot slugs applies in place (the session
// is kept) and reaches the next prompt_done hook; ADJUTANT_ACCOUNT keeps the
// Hive account. Without slugs, the inherited ALLOT_* pass through.
func TestTurnBoundaryAllotReload(t *testing.T) {
	d := newProfileDaemon(t, withAllot(claudeProfile("opus-y", "claude", 4), " allot-a ", "anthropic-a"),
		map[string]string{"ADJUTANT_ACP_MODE": "claude", "ALLOT_ACCOUNT": "stale-allot", "ALLOT_PROVIDER": "stale-provider"})
	metaLog := filepath.Join(d.root, "allot-meta.log")
	d.script("hook", "#!/usr/bin/env bash\necho \"$ADJUTANT_ACCOUNT|$ALLOT_ACCOUNT|$ALLOT_PROVIDER|$(env | grep -c '^ALLOT_ACCOUNT=')\" >> "+shellQuote(metaLog)+"\n")
	d.start()
	d.waitReady(4)
	lines := func(n int) []string {
		var got []string
		d.waitFor(fmt.Sprintf("%d hook lines", n), func() bool {
			got = strings.Split(strings.TrimSpace(d.file("allot-meta.log")), "\n")
			return len(got) >= n && got[0] != ""
		})
		return got
	}
	d.turn("first")
	if got := lines(1); got[0] != "claude-personal|allot-a|anthropic-a|1" {
		t.Fatalf("hook metadata %q", got)
	}
	d.hive.set(withAllot(claudeProfile("opus-y", "claude", 5), "allot-b", "anthropic-b"))
	d.turn("second")
	if got := lines(2); got[1] != "claude-personal|allot-b|anthropic-b|1" {
		t.Fatalf("hook metadata %q", got)
	}
	d.waitReady(5)
	d.waitFor("the reload report", func() bool { return strings.HasSuffix(d.hive.reported(), "5 claude-agent-acp opus-y") })
	d.hive.set(claudeProfile("opus-y", "claude", 6))
	d.turn("third")
	if got := lines(3); got[2] != "claude-personal|stale-allot|stale-provider|1" {
		t.Fatalf("hook metadata %q", got)
	}
	d.waitReady(6)
	if d.starts() != 1 {
		t.Errorf("agent started %d times, want 1 (the session is kept)", d.starts())
	}
}

func TestTurnBoundaryHarnessCleanup(t *testing.T) {
	d := reloadDaemon(t)
	const credentials = "state/claude/.credentials.json"
	const marker = "state/claude/" + claudeMarker
	const token = "state/gemini/antigravity-cli/antigravity-oauth-token"
	const tokenMarker = "state/gemini/antigravity-cli/" + agyMarker
	if d.file(marker) == "" {
		t.Fatal("shared Claude credentials not marked")
	}
	d.write("auth/gemini/antigravity-oauth-token", "shared")
	d.write("refuse-once", "")
	d.hive.set(agyProfile("gemini", 5))
	d.turn("failed")
	d.waitReady(4)
	if d.file(credentials) == "" || d.file(marker) == "" {
		t.Fatal("failed reload removed Claude login")
	}
	d.hive.set(agyProfile("gemini", 6))
	d.turn("switch")
	d.waitReady(6)
	if d.file(credentials) != "" || d.file(marker) != "" || d.file(token) != "shared" || d.file(tokenMarker) == "" {
		t.Fatal("wrong sign-ins after switch to agy")
	}
	d.write("refuse-once", "")
	d.hive.set(claudeProfile("opus-y", "claude", 7))
	d.turn("failed return")
	d.waitReady(6)
	if d.file(token) != "shared" || d.file(tokenMarker) == "" {
		t.Fatal("failed reload removed Antigravity login")
	}
	d.hive.set(claudeProfile("opus-y", "claude", 8))
	d.turn("back")
	d.waitReady(8)
	if d.file(token) != "" || d.file(tokenMarker) != "" || d.file(credentials) == "" {
		t.Fatal("wrong sign-ins after switch to Claude")
	}
}

// Check calls Rejected on HTTP 401 and 403 only: an outage of the optional
// profile poll is tolerated.
func TestProfileReloaderRejected(t *testing.T) {
	var fetchErr error
	rejected := 0
	r := &profileReloader{
		Fetch:    func(context.Context) (*config.Profile, error) { return nil, fetchErr },
		Applied:  func() int64 { return 3 },
		Apply:    func(context.Context, *config.Profile) error { return nil },
		Rejected: func() { rejected++ },
		Logf:     func(string, ...any) {},
	}
	ctx := context.Background()
	for _, err := range []error{&hive.HTTPError{Status: 503}, errors.New("connection refused")} {
		fetchErr = err
		r.Check(ctx)
	}
	if rejected != 0 {
		t.Fatalf("an outage called Rejected %d times", rejected)
	}
	for _, status := range []int{401, 403} {
		fetchErr = fmt.Errorf("fetch: %w", &hive.HTTPError{Status: status})
		r.Check(ctx)
	}
	if rejected != 2 {
		t.Fatalf("Rejected called %d times, want 2", rejected)
	}
}
