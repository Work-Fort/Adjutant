// SPDX-License-Identifier: Apache-2.0

package main

import (
	"cmp"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Work-Fort/Adjutant/acp/internal/config"
)

// fakeProfileACP is an agent with a model option. It logs its arguments,
// environment and the requested models to $FAKE_DIR/<name>.*, and refuses
// bad-model like Claude Code does (any model while $FAKE_DIR/refuse exists).
const fakeProfileACP = `#!/usr/bin/env bash
log="$FAKE_DIR/$(basename "$0")"
echo "$*" >> "$log.args"
env > "$log.env"
while IFS= read -r line; do
  id=$(printf '%s' "$line" | sed -n 's/.*"id":\([0-9]*\).*/\1/p')
  case "$line" in
    *'"method":"initialize"'*) printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1,"agentInfo":{"name":"fake","version":"1.2.3"}}}\n' "$id" ;;
    *'"method":"session/new"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"s","configOptions":[{"id":"fast","category":"model_config","currentValue":false},{"id":"model","category":"model","currentValue":"default","options":[{"value":"default","name":"Default"},{"value":"gemini-x","name":"Gemini X"}]}]}}\n' "$id" ;;
    *'"method":"session/set_config_option"'*)
      value=$(printf '%s' "$line" | sed -n 's/.*"value":"\([^"]*\)".*/\1/p')
      echo "$value" >> "$log.models"
      if [ -e "$FAKE_DIR/empty-ack" ]; then
        printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id"
      elif [ "$value" = bad-model ] || [ -e "$FAKE_DIR/refuse" ] || rm "$FAKE_DIR/refuse-once" 2>/dev/null; then
        printf '{"jsonrpc":"2.0","id":%s,"error":{"code":-32603,"message":"Internal error","data":{"details":"Model not found, key sk-ant-api-LEAK"}}}\n' "$id"
      else
        printf '{"jsonrpc":"2.0","id":%s,"result":{"configOptions":[{"id":"model","currentValue":"%s"}]}}\n' "$id" "$value"
      fi ;;
    *'"method":"session/prompt"'*)
      printf '%s\n' "$line" >> "$FAKE_DIR/prompts"
      if rm "$FAKE_DIR/fail-prompt-once" 2>/dev/null; then
        printf '{"jsonrpc":"2.0","id":%s,"error":{"code":-32603,"message":"Internal error"}}\n' "$id"
        continue
      fi
      [ ! -e "$FAKE_DIR/update" ] || cat "$FAKE_DIR/update"
      printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn"}}\n' "$id" ;;
  esac
done
`

// profileHive serves a profile that a test can change.
type profileHive struct {
	mu      sync.Mutex
	profile string // JSON
	runtime string // of the agent record; empty: acp
	fetches int
	reports []string // applied-profile reports: "<revision> <harness> <model>"
	status  int      // non-zero: provisioning answers with this HTTP status; <0 drops the connection
	memory  string   // agent memory content, if any
	handoff string   // non-empty: provisioning sends a writer proof and this handoff note
	writes  []string // PUT and DELETE requests of /v1/agents/me/handoff, in order
}

func (p *profileHive) set(profile string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.profile = profile
}

func (p *profileHive) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.fetches
}

type profileDaemon struct {
	*daemonHarness
	hive           *profileHive
	logs           *syncBuffer
	share, notices string
}

// claudeProfile has the shape Hive sends for a claude-acp account. The account
// name differs from the credential_ref on purpose.
func claudeProfile(model, ref string, revision int) string {
	return fmt.Sprintf(`{"account":"claude-personal","account_kind":"claude-acp","runtime":"adjutant-acp","harness":"claude-agent-acp","provider":"anthropic","model":%q,"credential_ref":%q,"settings":{},"profile_revision":%d,"restart_requested_revision":0}`, model, ref, revision)
}

func agyProfile(ref string, revision int) string {
	return fmt.Sprintf(`{"account":"google-work","account_kind":"agy-acp","runtime":"adjutant-acp","harness":"agy","provider":"google","model":"Gemini X","credential_ref":%q,"settings":{},"profile_revision":%d}`, ref, revision)
}

// newProfileDaemon returns an unstarted runner whose env config is another
// account and model than any profile here. Only the folder "claude" is mounted.
func newProfileDaemon(t *testing.T, profile string, env map[string]string) *profileDaemon {
	t.Helper()
	logs := &syncBuffer{}
	log.SetOutput(logs)
	t.Cleanup(func() {
		log.SetOutput(os.Stderr)
		for _, secret := range []string{"SHARED-TOKEN", "sk-ant-api-LEAK", "sk-ant-api-test"} {
			if strings.Contains(logs.String(), secret) {
				t.Errorf("%s was logged", secret)
			}
		}
		if t.Failed() {
			t.Logf("runner log:\n%s", logs.String())
		}
	})
	p := &profileHive{profile: profile}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		defer p.mu.Unlock()
		if r.URL.Path == "/v1/agents/me/applied-profile" && r.Method == http.MethodPut {
			var in struct {
				Revision int64  `json:"applied_profile_revision"`
				Runtime  string `json:"runtime"`
				Harness  string `json:"harness"`
				Model    string `json:"model"`
			}
			if err := json.NewDecoder(r.Body).Decode(&in); err != nil || in.Runtime != "adjutant-acp" {
				http.Error(w, "bad report", http.StatusBadRequest)
				return
			}
			p.reports = append(p.reports, fmt.Sprintf("%d %s %s", in.Revision, in.Harness, in.Model))
			fmt.Fprintf(w, `{"agent_id":"widget-dev","applied_profile_revision":%d,"in_sync":true}`, in.Revision)
			return
		}
		if r.URL.Path == "/v1/agents/me/handoff" && r.Method != http.MethodGet {
			p.writes = append(p.writes, r.Method)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.URL.Path != "/v1/agents/me/provisioning" {
			http.NotFound(w, r)
			return
		}
		p.fetches++
		if p.status < 0 { // unreachable: the connection drops without an answer
			if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
				_ = conn.Close()
			}
			return
		}
		if p.status != 0 {
			http.Error(w, "refused", p.status)
			return
		}
		memory := ""
		if p.memory != "" {
			memory = fmt.Sprintf(`,"memory":[{"ID":"doc_1","Kind":"agent","Title":"Notes","Content":%q}]`, p.memory)
		}
		if p.handoff != "" {
			memory += fmt.Sprintf(`,"handoff_context_ref":"proof-of-this-session","shutdown_handoff_prompt":"HANDOFF-PLEASE","handoff":{"agent_id":"widget-dev","content":%q,"updated_at":"2026-12-15T06:00:01Z","note_version":"nv-1"}`, p.handoff)
		}
		fmt.Fprintf(w, `{"agent":{"id":"widget-dev","name":"Widget Dev","runtime":%q},"profile":%s%s}`, cmp.Or(p.runtime, "acp"), p.profile, memory)
	}))
	t.Cleanup(srv.Close)

	all := map[string]string{
		"HIVE_URL":                        srv.URL,
		"HIVE_TOKEN":                      "",
		"ADJUTANT_EXPECTED_RUNTIME":       "",
		"ADJUTANT_HIVE_RETRY_INTERVAL":    "10ms",
		"ADJUTANT_PROFILE_RETRY_INTERVAL": "50ms",
		"ADJUTANT_NOTICE_CHANNEL":         "",
		"ANTHROPIC_MODEL":                 "env-model",
		"ANTHROPIC_AUTH_TOKEN":            "env-token",
		"GEMINI_API_KEY":                  "env-gemini",
		"ADJUTANT_GEMINI_DIR":             "",
		"ADJUTANT_GEMINI_TOKEN_FILE":      "",
	}
	for k, v := range env {
		all[k] = v
	}
	d := &profileDaemon{daemonHarness: newDaemon(t, all), hive: p, logs: logs}
	d.share = filepath.Join(d.root, "auth")
	d.notices = filepath.Join(d.root, "notices")
	t.Setenv("ADJUTANT_AUTH_SHARE_DIR", d.share)
	d.write("auth/claude/.credentials.json", `{"token":"SHARED-TOKEN-claude"}`)
	d.script("fake-acp", fakeProfileACP)
	d.script("tools/bin/agy", fakeProfileACP)
	d.script("sharkfin", "#!/usr/bin/env bash\nif [ \"$1\" = send ]; then { echo \"to $2\"; cat; echo; } >> "+shellQuote(d.notices)+"; exit 0; fi\n"+
		strings.TrimPrefix(fakeSharkfin, "#!/usr/bin/env bash\n"))
	return d
}

func (d *profileDaemon) put(name, body string, mode os.FileMode) {
	d.t.Helper()
	path := filepath.Join(d.root, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		d.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), mode); err != nil {
		d.t.Fatal(err)
	}
}

func (d *profileDaemon) write(name, body string)  { d.t.Helper(); d.put(name, body, 0o600) }
func (d *profileDaemon) script(name, body string) { d.t.Helper(); d.put(name, body, 0o755) }

func (d *profileDaemon) file(name string) string {
	d.t.Helper()
	return readLog(d.t, filepath.Join(d.root, name))
}

type bootStatus struct {
	State    string `json:"state"`
	Revision int64  `json:"profile_revision"`
	Ready    bool   `json:"ready"`
	Error    string `json:"error"`
}

func (d *profileDaemon) status() bootStatus {
	d.t.Helper()
	code, out, errOut := drainCLI("--status", "--json")
	var s bootStatus
	if err := json.Unmarshal([]byte(out), &s); code != 0 || err != nil {
		d.t.Fatalf("status: code=%d out=%q err=%q", code, out, errOut)
	}
	return s
}

func (d *profileDaemon) waitReady(revision int64) {
	d.t.Helper()
	d.waitFor(fmt.Sprintf("ready on revision %d", revision), func() bool { return d.status().Ready })
	if s := d.status(); s.Revision != revision || s.Error != "" || s.State != "running" {
		d.t.Fatalf("status %+v, want ready on revision %d", s, revision)
	}
}

func (d *profileDaemon) waitError(want string) {
	d.t.Helper()
	d.waitFor("error "+want, func() bool { return strings.Contains(d.status().Error, want) })
	if d.status().Ready {
		d.t.Fatal("ready with an error")
	}
}

func (d *profileDaemon) requireNoEnv(agent string, names ...string) {
	d.t.Helper()
	for _, line := range strings.Split(d.file(agent+".env"), "\n") {
		for _, name := range names {
			if strings.HasPrefix(line, name+"=") {
				d.t.Errorf("%s inherited %s", agent, name)
			}
		}
	}
}

func TestNoProfileKeepsEnvConfig(t *testing.T) {
	d := newProfileDaemon(t, "null", nil)
	d.start()
	d.waitReady(0)
	env := d.file("fake-acp.env")
	for _, want := range []string{"ANTHROPIC_MODEL=env-model\n", "ANTHROPIC_API_KEY=sk-ant-api-test\n"} {
		if !strings.Contains(env, want) {
			t.Errorf("agent env lacks %q", want)
		}
	}
	if got := d.file("fake-acp.models"); got != "" {
		t.Errorf("model set over ACP without a profile: %q", got)
	}
	if len(d.prompts()) != 0 {
		t.Error("starting the agent must not prompt it")
	}
}

// The account is claude-personal, the ref claude, and only the ref's folder is
// mounted (#adjutant#316).
func TestClaudeProfile(t *testing.T) {
	profile := strings.Replace(claudeProfile("opus-y", "claude", 4), `"settings":{}`, `"base_url":"https://example.test","settings":{"temperature":1,"context_window":"x"}`, 1)
	d := newProfileDaemon(t, profile, map[string]string{"ADJUTANT_ACP_MODE": "claude"})
	d.start()
	d.waitReady(4)
	if got := d.file("fake-acp.models"); got != "opus-y\n" {
		t.Errorf("models %q", got)
	}
	if got := d.file("state/claude/.credentials.json"); !strings.Contains(got, "SHARED-TOKEN-claude") {
		t.Errorf("credentials not copied: %q", got)
	}
	d.requireNoEnv("fake-acp", "ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_MODEL")
	logs := d.logs.String()
	if want := "applied Hive profile (account=claude-personal, harness=claude-agent-acp, model=opus-y, profile_revision=4)"; strings.Count(logs, want) != 1 {
		t.Errorf("log lacks %q", want)
	}
	if want := "ignored by ACP agents: base_url, settings.context_window, settings.temperature"; strings.Count(logs, want) != 1 {
		t.Errorf("log lacks %q", want)
	}

	// The same session takes the first message.
	d.deliver("1.msg", "hello")
	d.waitPrompts(1)
	if got := strings.Count(d.file("fake-acp.args"), "\n"); got != 1 {
		t.Errorf("agent started %d times, want 1", got)
	}
	if d.file("notices") != "" {
		t.Error("unexpected notice")
	}
}

// The env config is Claude with its own binary; the profile switches to agy.
func TestAgyProfile(t *testing.T) {
	d := newProfileDaemon(t, agyProfile("gemini", 2), map[string]string{"ADJUTANT_ACP_ARGS": "--for-claude"})
	d.write("auth/gemini/antigravity-oauth-token", "SHARED-TOKEN-gemini")
	d.start()
	d.waitReady(2)
	if got := d.file("agy.args"); !strings.HasPrefix(got, "acp --stdio --gemini-dir "+filepath.Join(d.state, "gemini")) || strings.Contains(got, "for-claude") {
		t.Errorf("agy args %q", got)
	}
	if got := d.file("agy.models"); got != "gemini-x\n" {
		t.Errorf("models %q, want the listed value of Gemini X", got)
	}
	if got := d.file("state/gemini/antigravity-cli/antigravity-oauth-token"); got != "SHARED-TOKEN-gemini" {
		t.Errorf("token %q", got)
	}
	d.requireNoEnv("agy", "GEMINI_API_KEY")
	if d.file("fake-acp.args") != "" {
		t.Error("the env-configured agent was started")
	}
}

// Without a credential_ref agy uses its own login, never a copied token.
func TestAgyProfileWithoutRefRejectsSharedToken(t *testing.T) {
	const token = "state/gemini/antigravity-cli/antigravity-oauth-token"
	d := newProfileDaemon(t, agyProfile("", 3), nil)
	d.write(token, "SHARED-TOKEN-other")
	d.write("state/gemini/antigravity-cli/"+agyMarker, "x")
	d.start()
	d.waitError("no login of its own")
	if got := d.file(token); got != "SHARED-TOKEN-other" {
		t.Fatal("failed profile changed the old token")
	}
	d.write(token, "own-login") // agy acp --login
	if err := os.Remove(filepath.Join(d.state, "gemini/antigravity-cli", agyMarker)); err != nil {
		t.Fatal(err)
	}
	d.waitReady(3)
	if got := d.file(token); got != "own-login" {
		t.Fatalf("own login was changed: %q", got)
	}
}

// Each unusable profile keeps the runner up and answering, starts no agent,
// posts one notice and recovers once Hive has a corrected profile.
func TestUnusableProfileRecovers(t *testing.T) {
	for _, tc := range []struct{ name, profile, want string }{
		{"bad ref", claudeProfile("m", "../claude", 5), "must match"},
		{"account name is no ref", claudeProfile("m", "", 5), "needs a credential_ref"},
		{"missing mount", claudeProfile("m", "claude-work", 5), "auth/claude-work is not mounted"},
		{"wrong runtime", `{"account":"a","runtime":"adjutant-native","harness":"openai-loop","provider":"google","model":"m","credential_ref":"claude","profile_revision":5}`, `does not contain runtime "adjutant-native"`},
		{"unknown harness", strings.Replace(claudeProfile("m", "claude", 5), "claude-agent-acp", "codex", 1), `unknown harness "codex"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newProfileDaemon(t, tc.profile, nil)
			d.start()
			d.waitError(tc.want)
			if s := d.status(); s.Revision != 0 || s.State != "running" {
				t.Errorf("status %+v", s)
			}
			seen := d.hive.count()
			d.waitFor("several attempts", func() bool { return d.hive.count() > seen+4 })
			if d.file("fake-acp.args") != "" {
				t.Error("an agent was started on the env config")
			}
			notice := d.file("notices")
			if strings.Count(notice, "to widget\n") != 1 || !strings.Contains(notice, "profile_revision=5") {
				t.Errorf("notices %q, want one to #widget", notice)
			}
			if strings.Contains(notice, "claude-work") || strings.Contains(notice, d.share) {
				t.Errorf("the notice names the credential: %q", notice)
			}

			d.hive.set(claudeProfile("opus-y", "claude", 6))
			d.waitReady(6)
			d.deliver("1.msg", "hello")
			d.waitPrompts(1)
		})
	}
}

// Fixing the mount is enough, the revision does not change. The notice is not
// repeated after a restart.
func TestMissingMountRecoversWhenMounted(t *testing.T) {
	d := newProfileDaemon(t, claudeProfile("m", "late", 5), nil)
	d.write("state/profile-notice", "5\n")
	d.start()
	d.waitError("is not mounted")
	d.write("auth/late/.credentials.json", "SHARED-TOKEN-late")
	d.waitReady(5)
	if got := d.file("notices"); got != "" {
		t.Errorf("notice repeated: %q", got)
	}
}

func TestRefusedModelRecovers(t *testing.T) {
	const dir = "state/gemini/antigravity-cli/"
	const token = dir + "antigravity-oauth-token"
	d := newProfileDaemon(t, claudeProfile("bad-model", "claude", 5), nil)
	d.write(token, "old")
	digest := sha256.Sum256([]byte("old"))
	d.write(dir+agyMarker, string(digest[:]))
	d.start()
	d.waitError("Model not found, key [redacted]")
	if d.file(token) != "old" || d.file(dir+agyMarker) == "" {
		t.Fatal("failed boot removed previous login")
	}
	if s := d.status(); s.Revision != 5 {
		t.Errorf("status %+v", s)
	}
	d.hive.set(claudeProfile("opus-y", "claude", 6))
	d.waitReady(6)
	d.waitFor("inactive token cleanup", func() bool { return d.file(token) == "" && d.file(dir+agyMarker) == "" })
}

// Hive drains an agent before replacing it, also one that never started.
func TestDrainWithUnusableProfile(t *testing.T) {
	d := newProfileDaemon(t, claudeProfile("m", "nope", 5), nil)
	d.start()
	d.waitError("is not mounted")
	d.requireDrainStarted() // an idle runner may already be drained
	d.waitStatus("drained")
	if s := d.status(); s.Ready || s.Error == "" {
		t.Errorf("status %+v", s)
	}
	d.requireDrain("running", "--cancel")
	d.hive.set(claudeProfile("m", "claude", 6))
	d.waitReady(6)
	d.sigterm(5 * time.Second)
}

func TestSIGTERMWithUnusableProfile(t *testing.T) {
	d := newProfileDaemon(t, claudeProfile("m", "nope", 5), nil)
	d.start()
	d.waitError("is not mounted")
	d.sigterm(5 * time.Second)
}

func TestClaudeSettingsForAnotherAccountAreRefused(t *testing.T) {
	d := newProfileDaemon(t, claudeProfile("m", "claude", 5), nil)
	d.write("state/claude/settings.json", `{"env":{"ANTHROPIC_API_KEY":"sk-ant-api-LEAK"}}`)
	d.start()
	d.waitError("env.ANTHROPIC_API_KEY in")
	d.write("state/claude/settings.json", `{}`)
	d.waitReady(5)
}

// runProfileWorker runs a one-shot worker without a dispatch profile (the Hive
// profile applies) and returns its exit code.
func (d *profileDaemon) runProfileWorker() int {
	d.t.Helper()
	d.t.Setenv("FAKE_STEP_FILE", filepath.Join(d.root, "step"))
	d.t.Setenv("FAKE_FLOW_HANDS_IN", "1")
	d.t.Setenv(config.DispatchProfileEnv, "")
	exit := make(chan int, 1)
	saved := os.Args
	os.Args = []string{"adjutant-acp", "--work-item", "wi_e2e"}
	defer func() { os.Args = saved }()
	go func() { exit <- run() }()
	select {
	case code := <-exit:
		return code
	case <-time.After(15 * time.Second):
		d.t.Fatal("the worker did not exit")
		return -1
	}
}

// requireWorkerFailedFast checks that a worker exited without waiting for a
// new profile: no persistent agent's notice, no prompt, and a last log line
// that names the work item and the Hive profile.
func (d *profileDaemon) requireWorkerFailedFast(code, wantCode int, wantLog string) {
	d.t.Helper()
	if code != wantCode {
		d.t.Fatalf("exit code %d, want %d", code, wantCode)
	}
	if got := d.file("notices"); got != "" {
		d.t.Errorf("a worker posted the persistent agent's notice: %q", got)
	}
	if n := len(d.prompts()); n != 0 {
		d.t.Errorf("%d prompts", n)
	}
	if got := d.hive.reported(); got != "" {
		d.t.Errorf("the worker reported its profile to Hive: %q", got)
	}
	lines := strings.Split(strings.TrimSpace(d.logs.String()), "\n")
	if last := lines[len(lines)-1]; !strings.Contains(last, wantLog) {
		d.t.Errorf("last log line %q, want %q", last, wantLog)
	}
	if strings.Contains(d.logs.String(), "drain --status") {
		d.t.Errorf("the log points a worker to drain --status:\n%s", d.logs.String())
	}
}

// A worker's mounts are fixed when its VM boots: an unusable Hive profile ends
// it at once, with no notice (#flow#1092).
func TestWorkerUnusableHiveProfileFailsFast(t *testing.T) {
	setSignInWait(t, 5*time.Second)
	d := newProfileDaemon(t, claudeProfile("m", "nope", 5), nil)
	start := time.Now()
	code := d.runProfileWorker()
	d.requireWorkerFailedFast(code, 2, "the Hive profile cannot be used; work item wi_e2e was NOT handed in: ")
	if !strings.Contains(d.logs.String(), "is not mounted") {
		t.Errorf("the log lacks the reason:\n%s", d.logs.String())
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Errorf("the worker waited %s", elapsed)
	}
	if n := d.hive.count(); n != 1 {
		t.Errorf("%d provisioning fetches, want 1", n)
	}
}

func TestWorkerHiveProfileStartFailureFailsFast(t *testing.T) {
	d := newProfileDaemon(t, claudeProfile("bad-model", "claude", 5), nil)
	code := d.runProfileWorker()
	d.requireWorkerFailedFast(code, 1, "the agent did not start with the Hive profile; work item wi_e2e was NOT handed in: ")
	if n := d.hive.count(); n != 1 {
		t.Errorf("%d provisioning fetches, want 1", n)
	}
}

// A missing sign-in is still waited for, briefly.
func TestWorkerHiveProfileMissingSignInWaits(t *testing.T) {
	setSignInWait(t, 300*time.Millisecond)
	d := newProfileDaemon(t, claudeProfile("m", "empty", 5), nil)
	if err := os.MkdirAll(filepath.Join(d.share, "empty"), 0o700); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	code := d.runProfileWorker()
	d.requireWorkerFailedFast(code, 77, noSignInLog)
	if !strings.Contains(d.logs.String(), "pending-auth") {
		t.Errorf("the worker did not wait for the sign-in:\n%s", d.logs.String())
	}
	if elapsed := time.Since(start); elapsed < 300*time.Millisecond {
		t.Errorf("the worker waited only %s", elapsed)
	}
}

// Without a profile, a failed agent start is reported as well.
func TestNoProfileReportsFailedStart(t *testing.T) {
	d := newProfileDaemon(t, "null", nil)
	d.script("fake-acp", "#!/usr/bin/env bash\nexit 3\n")
	d.start()
	d.waitError("the agent did not start")
}

func TestInactiveUnmarkedCredentials(t *testing.T) {
	for _, tc := range []struct {
		name, source string
		env, remove  bool
	}{
		{"unmounted", "", false, false},
		{"own login", "different", false, false},
		{"legacy mounted", "same", false, true},
		{"legacy env", "same", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			cfg := config.Config{
				ACPMode:         config.HarnessCopilot,
				ClaudeConfigDir: filepath.Join(root, "claude"),
				GeminiDir:       filepath.Join(root, "gemini"),
				AuthShareDir:    filepath.Join(root, "auth"),
			}
			put := func(path, data string) {
				t.Helper()
				if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			paths := map[string]*string{
				filepath.Join(cfg.ClaudeConfigDir, ".credentials.json"): &cfg.ClaudeCredentialsFile,
				cfg.AgyTokenPath(): &cfg.GeminiTokenFile,
			}
			for dst, env := range paths {
				put(dst, "same")
				if tc.env {
					*env = dst + ".shared"
					put(*env, tc.source)
				} else if tc.source != "" {
					put(filepath.Join(cfg.AuthShareDir, "old", filepath.Base(dst)), tc.source)
				}
			}
			dropInactiveCopies(cfg, cfg)
			for dst := range paths {
				data, err := os.ReadFile(dst)
				if tc.remove && !os.IsNotExist(err) || !tc.remove && string(data) != "same" {
					t.Errorf("unexpected cleanup for %s: %v", dst, err)
				}
			}
		})
	}
}
