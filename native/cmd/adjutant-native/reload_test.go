// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Work-Fort/Adjutant/native/internal/config"
	"github.com/Work-Fort/Adjutant/native/internal/hive"
)

// profileHive serves a mutable profile and records applied-profile reports.
type profileHive struct {
	*httptest.Server
	mu              sync.Mutex
	profile         string
	memoryDiscovery bool
	queries         []string
	reports         []map[string]any
	noReport        bool // answer 404, like a Hive before the endpoint
}

func newProfileHive(t *testing.T, profile string) *profileHive {
	t.Helper()
	f := &profileHive{profile: profile}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		switch r.URL.Path {
		case "/v1/agents/me/provisioning":
			if f.memoryDiscovery {
				f.queries = append(f.queries, r.URL.RawQuery)
				window := r.URL.Query().Get("context_window")
				if window == "" {
					window = "272000"
				}
				fmt.Fprintf(w, `{"agent":{"name":"tester","runtime":"adjutant-native"},"profile":%s,"model":"m1","context_window":%s,"memory_budget_tokens":1234,"memory_tokens":987}`, f.profile, window)
				return
			}
			fmt.Fprintf(w, `{"agent":{"id":"widget-lead","name":"tester","runtime":"adjutant-native"},"profile":%s}`, f.profile)
		case "/v1/agents/me/applied-profile":
			if r.Method != http.MethodPut || f.noReport {
				http.NotFound(w, r)
				return
			}
			var in map[string]any
			if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			f.reports = append(f.reports, in)
			fmt.Fprintf(w, `{"agent_id":"widget-lead","applied_profile_revision":%v,"profile_revision":%v,"in_sync":true}`, in["applied_profile_revision"], in["applied_profile_revision"])
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(f.Close)
	return f
}

func (f *profileHive) setProfile(p string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.profile = p
}

// reported returns the applied revisions reported so far, in order.
func (f *profileHive) reported() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var revs []string
	for _, r := range f.reports {
		revs = append(revs, fmt.Sprint(r["applied_profile_revision"]))
	}
	return strings.Join(revs, " ")
}

func (f *profileHive) lastReport() map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.reports) == 0 {
		return nil
	}
	return f.reports[len(f.reports)-1]
}

func nativeProfile(revision int, model, ref string) string {
	return nativeAccountProfile(revision, "a", model, ref)
}

func nativeAccountProfile(revision int, account, model, ref string) string {
	return fmt.Sprintf(`{"account":%q,"runtime":"adjutant-native","harness":"openai-loop","provider":"openai-compatible","model":%q,"credential_ref":%q,"profile_revision":%d}`, account, model, ref, revision)
}

func (h *daemonHarness) requestModels() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string{}, h.models...)
}

func profileDaemon(t *testing.T, profile string) (*daemonHarness, *profileHive, *syncBuffer) {
	t.Helper()
	logs := &syncBuffer{}
	log.SetOutput(logs)
	t.Cleanup(func() {
		log.SetOutput(os.Stderr)
		if t.Failed() {
			t.Logf("runner log:\n%s", logs.String())
		}
	})
	hive := newProfileHive(t, profile)
	secrets := t.TempDir()
	for _, name := range []string{"key", "key2"} {
		if err := os.WriteFile(filepath.Join(secrets, name), []byte("k-"+name), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	h := newDaemon(t, map[string]string{
		"HIVE_URL": hive.URL, "HIVE_TOKEN": "", "ADJUTANT_EXPECTED_RUNTIME": "",
		"ADJUTANT_SECRETS_DIR": secrets, "ADJUTANT_NOTICE_CHANNEL": "none",
	})
	return h, hive, logs
}

// A profile saved without a replacement applies at the next turn, keeps the
// conversation and is reported to Hive; one that needs a replacement is
// skipped, logged once and reported once with the applied revision.
func TestTurnBoundaryProfileReload(t *testing.T) {
	h, hive, logs := profileDaemon(t, nativeProfile(5, "gpt-5.5", "key"))
	h.start()
	h.waitFor("the boot report", func() bool { return hive.reported() == "5" })
	if r := hive.lastReport(); r["runtime"] != "adjutant-native" || r["harness"] != "openai-loop" || r["model"] != "gpt-5.5" {
		t.Fatalf("boot report %v", r)
	}

	h.deliver("1.msg", "first message")
	h.waitPrompts(1)

	snapshot := h.metadata()
	if !strings.Contains(snapshot, `"requested_model":"gpt-5.5","resolved_model":null`) || !strings.Contains(snapshot, `"account":"a"`) {
		t.Fatal(snapshot)
	}
	// The reload switches the account too (auto_switch); the next turn's
	// metadata names the new one.
	hive.setProfile(nativeAccountProfile(6, "b", "m2", "key2"))
	h.deliver("2.msg", "second message")
	h.waitPrompts(2)
	if models := h.requestModels(); models[0] != "gpt-5.5" || models[1] != "m2" {
		t.Fatalf("models %v", models)
	}
	if conv := h.conversation(1); !strings.Contains(conv, "first message") {
		t.Fatalf("history lost after the reload: %q", conv)
	}
	h.waitFor("the reload report", func() bool { return hive.reported() == "5 6" })
	if s := h.status(); s.Revision != 6 || !s.Ready {
		t.Fatalf("status %+v", s)
	}
	h.waitFor("published metadata", func() bool {
		next := strings.TrimPrefix(h.metadata(), snapshot)
		return strings.HasPrefix(h.metadata(), snapshot) && strings.Contains(next, `"requested_model":"m2","resolved_model":null`) && strings.Contains(next, `"account":"b"`)
	})

	for i, profile := range []string{
		`{"runtime":"adjutant-acp","harness":"agy","provider":"google","model":"m3","profile_revision":7}`,
		nativeProfile(8, "m3", "missing"),
		`{"runtime":"adjutant-native","provider":"openai-compatible","model":"m3","base_url":"ftp://x","profile_revision":9}`,
	} {
		rev := 7 + i
		hive.setProfile(profile)
		for j := range 2 {
			n := len(h.prompts())
			h.deliver(fmt.Sprintf("skip-%d-%d.msg", rev, j), "skipped message")
			h.waitPrompts(n + 1)
		}
		if models := h.requestModels(); models[len(models)-1] != "m2" {
			t.Fatalf("revision %d: model %v", rev, models)
		}
		if s := h.status(); s.Revision != 6 || !s.Ready {
			t.Fatalf("revision %d: status %+v", rev, s)
		}
		want := fmt.Sprintf("Hive profile_revision %d cannot be applied in place", rev)
		if got := strings.Count(logs.String(), want); got != 1 {
			t.Fatalf("revision %d: logged %d times", rev, got)
		}
	}
	// Each skipped revision is reported once, naming the applied revision 6.
	h.waitFor("the skip reports", func() bool { return hive.reported() == "5 6 6 6 6" })
	if r := hive.lastReport(); r["model"] != "m2" || r["harness"] != "openai-loop" {
		t.Fatalf("skip report %v", r)
	}
	if strings.Contains(logs.String(), "k-key") {
		t.Fatal("a key was logged")
	}
}

// Hive outages and Hives without the applied-profile endpoint never stop turns.
func TestTurnBoundaryProfileReloadFailOpen(t *testing.T) {
	h, hive, logs := profileDaemon(t, nativeProfile(5, "m1", "key"))
	hive.mu.Lock()
	hive.noReport = true
	hive.mu.Unlock()
	h.start()
	h.deliver("1.msg", "first")
	h.waitPrompts(1)
	hive.Close() // Hive is down
	h.deliver("2.msg", "second")
	h.waitPrompts(2)
	h.deliver("3.msg", "third")
	h.waitPrompts(3)
	if got := strings.Count(logs.String(), "checking Hive for a new profile failed"); got != 1 {
		t.Fatalf("fetch failure logged %d times", got)
	}
	if got := strings.Count(logs.String(), "does not take applied-profile reports"); got != 1 {
		t.Fatalf("missing endpoint logged %d times", got)
	}
}

// Ephemeral workers neither check for new profiles nor report them.
func TestWorkerDoesNotReportAppliedProfile(t *testing.T) {
	h, hive, _ := profileDaemon(t, nativeProfile(5, "m1", "key"))
	h.runWorkerTurn()
	if got := hive.reported(); got != "" {
		t.Fatalf("worker reported %q", got)
	}
}

func TestProfileReloaderCheck(t *testing.T) {
	applied := int64(3)
	var fetched *config.Profile
	var fetchErr error
	var applyErr error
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
	if r.Check(ctx) || applies != 0 { // no profile
		t.Fatal("applied without a profile")
	}
	fetched = &config.Profile{ProfileRevision: 3}
	if r.Check(ctx) || applies != 0 {
		t.Fatal("applied the same revision")
	}
	fetched = &config.Profile{ProfileRevision: 4}
	applyErr = config.ErrProfile
	if r.Check(ctx) || r.Check(ctx) || applies != 1 || applied != 3 || len(logs) != 2 || !strings.Contains(logs[1], "replacement") {
		t.Fatalf("skip: applies=%d applied=%d logs=%v", applies, applied, logs)
	}
	if fmt.Sprint(skipReports) != "[3]" {
		t.Fatalf("skip reports %v, want one naming revision 3", skipReports)
	}
	fetched = &config.Profile{ProfileRevision: 5}
	applyErr = nil
	if !r.Check(ctx) || applied != 5 || applies != 2 {
		t.Fatalf("reload: applies=%d applied=%d", applies, applied)
	}
	if fmt.Sprint(skipReports) != "[3]" {
		t.Fatalf("a reload called Skipped: %v", skipReports)
	}
	var nilReloader *profileReloader
	if nilReloader.Check(ctx) {
		t.Fatal("nil reloader reloaded")
	}
}

func TestNewProfileReloaderNeedsHiveProfile(t *testing.T) {
	for _, cfg := range []config.Config{{}, {HiveURL: "http://hive"}, {ProfileRevision: 2}} {
		if newProfileReloader(context.Background(), cfg, &cfg, new(string), new([]string), nil, nil, nil, nil, nil, nil, t.Logf) != nil {
			t.Errorf("reloader for %+v", cfg)
		}
	}
}

func TestWithProvider(t *testing.T) {
	got := withProvider([]string{"A=1", "ADJUTANT_PROVIDER=openai-compatible", "B=2"}, "anthropic")
	if strings.Join(got, " ") != "A=1 B=2 ADJUTANT_PROVIDER=anthropic" {
		t.Fatalf("env %v", got)
	}
}

// A revision that changes only the Allot slugs applies at the next turn,
// keeps the conversation and reaches the prompt_done hook; ADJUTANT_ACCOUNT
// keeps the Hive account. Without slugs, the inherited ALLOT_* pass through.
func TestTurnBoundaryAllotReload(t *testing.T) {
	allot := func(revision int, account, provider string) string {
		return strings.Replace(nativeProfile(revision, "m1", "key"), `"account":"a",`,
			fmt.Sprintf(`"account":"a","allot_account":%q,"allot_provider":%q,`, account, provider), 1)
	}
	h, hive, _ := profileDaemon(t, allot(5, " allot-a ", "openai-a"))
	t.Setenv("ALLOT_ACCOUNT", "stale-allot")
	t.Setenv("ALLOT_PROVIDER", "stale-provider")
	metaLog := filepath.Join(t.TempDir(), "allot-meta.log")
	script := "#!/usr/bin/env bash\necho \"$ADJUTANT_ACCOUNT|$ALLOT_ACCOUNT|$ALLOT_PROVIDER|$(env | grep -c '^ALLOT_ACCOUNT=')\" >> '" + metaLog + "'\n"
	if err := os.WriteFile(os.Getenv("ADJUTANT_PROMPT_DONE_HOOK"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	lines := func(n int) []string {
		var got []string
		h.waitFor(fmt.Sprintf("%d hook lines", n), func() bool {
			data, _ := os.ReadFile(metaLog)
			got = strings.Split(strings.TrimSpace(string(data)), "\n")
			return len(got) >= n && got[0] != ""
		})
		return got
	}
	h.start()
	h.waitFor("the boot report", func() bool { return hive.reported() == "5" })
	h.deliver("1.msg", "first message")
	h.waitPrompts(1)
	if got := lines(1); got[0] != "a|allot-a|openai-a|1" {
		t.Fatalf("hook metadata %q", got)
	}

	hive.setProfile(allot(6, "allot-b", "openai-b"))
	h.deliver("2.msg", "second message")
	h.waitPrompts(2)
	if got := lines(2); got[1] != "a|allot-b|openai-b|1" {
		t.Fatalf("hook metadata %q", got)
	}
	if conv := h.conversation(1); !strings.Contains(conv, "first message") {
		t.Fatalf("history lost after the reload: %q", conv)
	}
	h.waitFor("the reload report", func() bool { return hive.reported() == "5 6" })

	hive.setProfile(nativeProfile(7, "m1", "key"))
	h.deliver("3.msg", "third message")
	h.waitPrompts(3)
	if got := lines(3); got[2] != "a|stale-allot|stale-provider|1" {
		t.Fatalf("hook metadata %q", got)
	}
	h.waitFor("the reload report", func() bool { return hive.reported() == "5 6 7" })
}

func TestMemoryWindowStartupAndRefresh(t *testing.T) {
	for _, override := range []bool{false, true} {
		t.Run(fmt.Sprintf("override=%t", override), func(t *testing.T) {
			profile := nativeProfile(5, "m1", "key")
			window, queryWindow := "272000", "0"
			want := []string{""}
			if override {
				profile = strings.TrimSuffix(profile, "}") + `,"settings":{"context_window":400000}}`
				window, queryWindow = "400000", "400000"
				want = append(want, "context_window=400000&model=m1")
			}
			h, f, logs := profileDaemon(t, profile)
			f.mu.Lock()
			f.memoryDiscovery = true
			f.mu.Unlock()
			t.Setenv("ADJUTANT_CONTEXT_WINDOW", "")
			t.Setenv("ADJUTANT_COMPACT_THRESHOLD", "0.00001")
			h.start()
			h.waitFor("boot report", func() bool { return f.reported() == "5" })
			f.mu.Lock()
			got := append([]string(nil), f.queries...)
			f.mu.Unlock()
			if !slices.Equal(got, want) {
				t.Errorf("startup queries %q want %q", got, want)
			}
			h.work()
			h.forceRefresh()
			for _, stage := range []string{"startup", "refresh"} {
				found := false
				for _, line := range strings.Split(logs.String(), "\n") {
					if strings.Contains(line, "hive provisioning: "+stage) && strings.Contains(line, "query_context_window="+queryWindow+" ") && strings.Contains(line, " context_window="+window+" memory_budget_tokens=1234 memory_tokens=987") {
						found = true
					}
				}
				if !found {
					t.Errorf("missing %s memory metrics", stage)
				}
			}
			f.setProfile(strings.TrimSuffix(nativeProfile(6, "m2", "key"), "}") + `,"settings":{"context_window":320000}}`)
			h.forceRefresh()
			f.mu.Lock()
			last := f.queries[len(f.queries)-1]
			f.mu.Unlock()
			if last != "context_window=320000&model=m2" {
				t.Errorf("after reload query %q", last)
			}
			h.sigterm(5 * time.Second)
		})
	}
}

func TestWithoutEnvDropsTheHandoffProof(t *testing.T) {
	env := []string{"A=1", hive.HandoffContextEnv + "=proof", hive.HandoffContextEnv + "X=keep"}
	got, dropped := withoutEnv(env, hive.HandoffContextEnv)
	if !dropped || strings.Join(got, ",") != "A=1,"+hive.HandoffContextEnv+"X=keep" {
		t.Fatalf("withoutEnv = %q, %v", got, dropped)
	}
	if _, dropped := withoutEnv(got, hive.HandoffContextEnv); dropped {
		t.Fatal("dropped again")
	}
}
