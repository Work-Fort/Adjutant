// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Work-Fort/Adjutant/acp/internal/acpclient"
	"github.com/Work-Fort/Adjutant/acp/internal/config"
	"github.com/Work-Fort/Adjutant/acp/internal/hive"
)

// fakeCatalog is a fake Hive.
type fakeCatalog struct {
	mu        sync.Mutex
	kinds     map[string]string
	models    map[string][]hive.CatalogModel
	failKind  bool
	noKind    bool // the models answer carries no kind
	status    int  // HTTP status of the models of the account itself (0 = ok)
	apiStatus int  // HTTP status of the models of other accounts
	reads     []string
	failModel string // account whose models cannot be read
	failList  bool
	failPut   bool
	puts      []fakePut
}

type fakePut struct {
	Account  string
	Models   []hive.PutModel
	Complete bool
}

func (f *fakeCatalog) Accounts(context.Context) ([]hive.Account, error) {
	if f.failList {
		return nil, errors.New("forbidden")
	}
	var out []hive.Account
	for n, k := range f.kinds {
		out = append(out, hive.Account{Name: n, Kind: k})
	}
	return out, nil
}

func (f *fakeCatalog) AccountModels(_ context.Context, a string) (hive.AccountModels, error) {
	f.mu.Lock()
	f.reads = append(f.reads, a)
	f.mu.Unlock()
	if f.failKind || a == f.failModel {
		return hive.AccountModels{}, errors.New("hive down")
	}
	if f.kinds[a] == "anthropic-api" && f.apiStatus != 0 {
		return hive.AccountModels{}, &hive.StatusError{Op: "get models", Status: f.apiStatus}
	}
	if f.kinds[a] != "anthropic-api" && f.status != 0 {
		return hive.AccountModels{}, &hive.StatusError{Op: "get models", Status: f.status}
	}
	kind := f.kinds[a]
	if f.noKind {
		kind = ""
	}
	return hive.AccountModels{Kind: kind, Models: f.models[a]}, nil
}

func (f *fakeCatalog) Models(ctx context.Context, a string) ([]hive.CatalogModel, error) {
	r, err := f.AccountModels(ctx, a)
	return r.Models, err
}

func (f *fakeCatalog) PutModels(_ context.Context, a string, m []hive.PutModel, complete bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failPut {
		return errors.New("refused")
	}
	f.puts = append(f.puts, fakePut{a, m, complete})
	return nil
}

func newFakeCatalog() *fakeCatalog {
	return &fakeCatalog{
		kinds: map[string]string{"claude": "claude-acp", "api": "anthropic-api", "gpt": "openai"},
		models: map[string][]hive.CatalogModel{
			"claude": {
				{ID: "claude-opus-5-5"},
				{ID: "claude-sonnet-4-5", UnavailableSince: "2026-12-01T00:00:00Z"}, // retired
				{ID: "claude-haiku-4-5", DisplayName: "Haiku 4.5"},                  // alias
			},
			"api": {{ID: "claude-3-7-sonnet"}},
		},
	}
}

var knownAnswer = acpclient.ProviderModels{
	KnownModels:     []acpclient.KnownModel{{ID: "claude-opus-5-5", Name: "Opus 5.5"}, {ID: "claude-haiku-5-5", Name: "Haiku 5.5"}},
	KnownCandidates: []acpclient.KnownCandidate{{ID: "claude-haiku-4-5", KnownID: "claude-haiku-4-5-20251001"}},
}

// reporter returns a reporter whose connector gives answer (or err) and
// records the candidates it was asked about.
func reporter(h *fakeCatalog, answer acpclient.ProviderModels, err error, asked *[][]string) modelReporter {
	return modelReporter{hive: h, ask: func(_ context.Context, c []string) (acpclient.ProviderModels, error) {
		*asked = append(*asked, c)
		return answer, err
	}}
}

func TestModelsRound(t *testing.T) {
	h := newFakeCatalog()
	var asked [][]string
	var out strings.Builder
	if err := reporter(h, knownAnswer, nil, &asked).round(context.Background(), "claude", true, false, &out); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(asked[0], " "); got != "claude-3-7-sonnet claude-haiku-4-5 claude-opus-5-5 claude-sonnet-4-5" {
		t.Errorf("candidates: %s", got)
	}
	if len(h.puts) != 1 || h.puts[0].Account != "claude" || !h.puts[0].Complete {
		t.Fatalf("puts: %+v", h.puts)
	}
	b, _ := json.Marshal(h.puts[0].Models)
	want := `[{"id":"claude-haiku-4-5","display_name":"Haiku 4.5"},{"id":"claude-haiku-5-5","display_name":"Haiku 5.5"},{"id":"claude-opus-5-5","display_name":"Opus 5.5"}]`
	if string(b) != want {
		t.Errorf("sent %s, want %s", b, want) // the alias is kept, the retired model is not
	}
	if out.String() != "claude-haiku-4-5\nclaude-haiku-5-5\nclaude-opus-5-5\n" {
		t.Errorf("printed %q", out.String())
	}
}

func TestModelsRoundWithoutPushOnlyPrints(t *testing.T) {
	h := newFakeCatalog()
	var asked [][]string
	var out strings.Builder
	if err := reporter(h, knownAnswer, nil, &asked).round(context.Background(), "claude", false, true, &out); err != nil {
		t.Fatal(err)
	}
	if len(h.puts) != 0 || !strings.Contains(out.String(), `"claude-opus-5-5"`) {
		t.Errorf("puts %v, output %q", h.puts, out.String())
	}
}

func TestModelsRoundSendsNothing(t *testing.T) {
	notFound := &acpclient.CallError{Method: "_providers/models", Code: acpclient.MethodNotFound, Message: "Method not found"}
	cases := []struct {
		name    string
		setup   func(*fakeCatalog)
		answer  acpclient.ProviderModels
		askErr  error
		account string
		want    string
	}{
		{"models unreadable", func(h *fakeCatalog) { h.failKind = true }, knownAnswer, nil, "claude", "could not be read"},
		{"own models unreadable", func(h *fakeCatalog) { h.failModel = "claude" }, knownAnswer, nil, "claude", "could not be read"},
		{"connector fails", nil, knownAnswer, errors.New("exited"), "claude", "connector"},
		{"connector times out", nil, knownAnswer, context.DeadlineExceeded, "claude", "connector"},
		{"no known model", nil, acpclient.ProviderModels{}, nil, "claude", "knows no model"},
		{"method unknown", nil, knownAnswer, notFound, "claude", "does not know"},
		{"wrong kind", nil, knownAnswer, nil, "api", "only claude-acp"},
		{"other kind", nil, knownAnswer, nil, "gpt", "only claude-acp"},
		{"Hive refuses", func(h *fakeCatalog) { h.failPut = true }, knownAnswer, nil, "claude", "refused"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newFakeCatalog()
			if tc.setup != nil {
				tc.setup(h)
			}
			var asked [][]string
			err := reporter(h, tc.answer, tc.askErr, &asked).round(context.Background(), tc.account, true, false, io.Discard)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %v, want one with %q", err, tc.want)
			}
			if len(h.puts) != 0 {
				t.Errorf("sent %+v", h.puts)
			}
			if tc.account == "api" || tc.account == "gpt" {
				if len(asked) != 0 {
					t.Error("the connector was started for a refused account")
				}
			}
		})
	}
}

// An unreadable list of anthropic-api accounts only narrows the question.
func TestModelsRoundAPIAccountsUnreadable(t *testing.T) {
	h := newFakeCatalog()
	h.failList = true
	var asked [][]string
	if err := reporter(h, knownAnswer, nil, &asked).round(context.Background(), "claude", true, false, io.Discard); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.Join(asked[0], " "), "claude-3-7-sonnet") || len(h.puts) != 1 {
		t.Errorf("asked %v, puts %d", asked, len(h.puts))
	}
}

func TestModelRoundsSurviveFailure(t *testing.T) {
	h := newFakeCatalog()
	calls := 0
	r := modelReporter{hive: h, ask: func(context.Context, []string) (acpclient.ProviderModels, error) {
		calls++
		if calls == 1 {
			return acpclient.ProviderModels{}, errors.New("exited")
		}
		return knownAnswer, nil
	}}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	go func() {
		for ctx.Err() == nil {
			h.mu.Lock()
			n := len(h.puts)
			h.mu.Unlock()
			if n > 0 {
				cancel()
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()
	modelRounds(ctx, r, []string{"claude"}, true, false, 10*time.Millisecond, time.Second, io.Discard)
	if calls < 2 || len(h.puts) == 0 {
		t.Fatalf("calls %d, puts %d", calls, len(h.puts))
	}
}

func TestKeeperModelReports(t *testing.T) {
	h := newFakeCatalog()
	orig := newModelReporter
	defer func() { newModelReporter = orig }()
	built := 0
	newModelReporter = func(config.Config) (modelReporter, error) {
		built++
		return modelReporter{hive: h, ask: func(context.Context, []string) (acpclient.ProviderModels, error) { return knownAnswer, nil }}, nil
	}

	// Without Hive, or without an account, nothing starts.
	startKeeperModelReports(context.Background(), config.Config{ModelAccounts: []string{"claude"}})()
	startKeeperModelReports(context.Background(), config.Config{HiveURL: "http://hive.invalid"})()
	if built != 0 || len(h.puts) != 0 {
		t.Fatalf("built %d, puts %d", built, len(h.puts))
	}

	// With both, a round runs at start.
	stop := startKeeperModelReports(context.Background(), config.Config{HiveURL: "http://hive.invalid", ModelAccounts: []string{"claude"}})
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		h.mu.Lock()
		n := len(h.puts)
		h.mu.Unlock()
		if n > 0 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	stop()
	if len(h.puts) != 1 || !h.puts[0].Complete {
		t.Fatalf("puts %+v", h.puts)
	}
}

// The failure of a round never reaches the keeper: it only logs.
func TestKeeperModelReportsFailureIsQuiet(t *testing.T) {
	orig := newModelReporter
	defer func() { newModelReporter = orig }()
	done := make(chan struct{}, 1)
	newModelReporter = func(config.Config) (modelReporter, error) {
		return modelReporter{hive: newFakeCatalog(), ask: func(context.Context, []string) (acpclient.ProviderModels, error) {
			select {
			case done <- struct{}{}:
			default:
			}
			return acpclient.ProviderModels{}, errors.New("exited")
		}}, nil
	}
	stop := startKeeperModelReports(context.Background(), config.Config{HiveURL: "http://hive.invalid", ModelAccounts: []string{"claude"}})
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("no round")
	}
	stop()
}

const fakeModelsACP = `#!/usr/bin/env bash
echo $$ >> "$FAKE_LOG.pids"
{ echo "DIR=$CLAUDE_CONFIG_DIR $([ -d "$CLAUDE_CONFIG_DIR" ] && ls -A "$CLAUDE_CONFIG_DIR" | wc -l)"; echo "AUTH_TOKEN=$ANTHROPIC_AUTH_TOKEN"; echo "OAUTH_TOKEN=$CLAUDE_CODE_OAUTH_TOKEN"; echo "API_KEY=$ANTHROPIC_API_KEY"; echo "EXEC=$CLAUDE_CODE_EXECUTABLE"; } > "$FAKE_LOG.env"
while IFS= read -r line; do
  printf '%s\n' "$line" >> "$FAKE_LOG"
  id=$(printf '%s' "$line" | sed -n 's/.*"id":\([0-9]*\).*/\1/p')
  method=$(printf '%s' "$line" | sed -n 's/.*"method":"\([^"]*\)".*/\1/p')
  case "$method" in
    initialize) printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1}}\n' "$id" ;;
    _providers/models)
      if [ -n "$FAKE_NO_METHOD" ]; then
        printf '{"jsonrpc":"2.0","id":%s,"error":{"code":-32601,"message":"Method not found"}}\n' "$id"
      else
        printf '{"jsonrpc":"2.0","id":%s,"result":{"knownModels":[{"id":"claude-opus-5-5","name":"Opus 5.5"}],"knownCandidates":[]}}\n' "$id"
      fi ;;
  esac
done
`

func fakeModelsEnv(t *testing.T) (log string) {
	t.Helper()
	root := t.TempDir()
	bin := filepath.Join(root, "fake-acp")
	if err := os.WriteFile(bin, []byte(fakeModelsACP), 0o755); err != nil {
		t.Fatal(err)
	}
	log = filepath.Join(root, "acp.log")
	claude := filepath.Join(root, "claude-bin")
	if err := os.WriteFile(claude, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil { // sizes cannot be read
		t.Fatal(err)
	}
	for k, v := range map[string]string{
		"ADJUTANT_ACP_BIN":           bin,
		"ADJUTANT_ACP_MODE":          "claude",
		"ANTHROPIC_API_KEY":          "",
		"ANTHROPIC_API_KEY_FILE":     "",
		"HIVE_URL":                   "",
		"HIVE_TOKEN_FILE":            "",
		"HIVE_TOKEN":                 "",
		"FAKE_LOG":                   log,
		"CLAUDE_CODE_EXECUTABLE":     claude,
		"FAKE_NO_METHOD":             "",
		"CLAUDE_CONFIG_DIR":          filepath.Join(root, "claude"),
		"ADJUTANT_CLAUDE_CONFIG_DIR": filepath.Join(root, "claude"),
	} {
		t.Setenv(k, v)
	}
	return log
}

// Every round starts a new connector process, and a stopped one is gone.
func TestAskConnectorModelsStartsNewProcess(t *testing.T) {
	logFile := fakeModelsEnv(t)
	cfg, err := config.LoadFromLookup(os.LookupEnv)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		got, err := askConnectorModels(context.Background(), cfg, []string{"claude-haiku-4-5"})
		if err != nil || len(got.KnownModels) != 1 {
			t.Fatalf("round %d: %+v, %v", i, got, err)
		}
	}
	pids, _ := os.ReadFile(logFile + ".pids")
	if n := len(strings.Fields(string(pids))); n != 2 {
		t.Fatalf("%d process(es) for 2 rounds", n)
	}
	for _, pid := range strings.Fields(string(pids)) {
		if processRunsText(pid) {
			t.Errorf("process %s is left", pid)
		}
	}
	sent, _ := os.ReadFile(logFile)
	if !strings.Contains(string(sent), `"candidateModels":["claude-haiku-4-5"]`) {
		t.Errorf("request log: %s", sent)
	}
	t.Setenv("FAKE_NO_METHOD", "1")
	_, err = askConnectorModels(context.Background(), cfg, nil)
	var call *acpclient.CallError
	if !errors.As(err, &call) || call.Code != acpclient.MethodNotFound {
		t.Errorf("error %v", err)
	}
}

func processRunsText(pid string) bool {
	_, err := os.Stat("/proc/" + pid)
	if err != nil {
		return false
	}
	b, _ := os.ReadFile("/proc/" + pid + "/stat")
	return !strings.Contains(string(b), ") Z ")
}

// A Hive identity that is not an agent works: no agent endpoint is called.
func TestRunModelsNonAgentIdentity(t *testing.T) {
	fakeModelsEnv(t)
	var mu sync.Mutex
	var requests []string
	var put map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		requests = append(requests, r.Method+" "+r.URL.Path)
		switch {
		case strings.HasPrefix(r.URL.Path, "/v1/agents/"):
			http.Error(w, "not an agent", http.StatusForbidden)
		case r.Method == http.MethodPut:
			_ = json.NewDecoder(r.Body).Decode(&put)
		case r.URL.Path == "/v1/catalog/accounts/claude":
			_, _ = io.WriteString(w, `{"account":"claude","kind":"claude-acp"}`)
		case r.URL.Path == "/v1/catalog/accounts/claude/models":
			_, _ = io.WriteString(w, `{"models":[{"id":"claude-sonnet-4-5","unavailable_since":"2026-12-01T00:00:00Z"}]}`)
		case r.URL.Path == "/v1/catalog/accounts":
			_, _ = io.WriteString(w, `[{"account":"claude","kind":"claude-acp"}]`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	t.Setenv("HIVE_URL", srv.URL)
	t.Setenv("HIVE_TOKEN", "catalog-token")

	var out strings.Builder
	if code := runModels([]string{"--push", "--account", "claude"}, &out); code != 0 {
		t.Fatalf("exit %d", code)
	}
	for _, r := range requests {
		if strings.Contains(r, "/v1/agents/") {
			t.Errorf("agent endpoint called: %s", r)
		}
	}
	models, _ := json.Marshal(put["models"])
	if put["complete"] != true || string(models) != `[{"display_name":"Opus 5.5","id":"claude-opus-5-5"}]` {
		t.Errorf("put %v", put)
	}
	if code := runModels([]string{"--push"}, io.Discard); code != 2 {
		t.Errorf("--push without --account: exit %d", code)
	}
	if code := runModels([]string{"--interval", "10s"}, io.Discard); code != 2 {
		t.Errorf("short interval: exit %d", code)
	}
}

// A: the kind comes from the models answer; the accounts list is the fallback.
func TestModelsRoundKindSources(t *testing.T) {
	h := newFakeCatalog()
	var asked [][]string
	if err := reporter(h, knownAnswer, nil, &asked).round(context.Background(), "claude", true, false, io.Discard); err != nil || len(h.puts) != 1 {
		t.Fatalf("kind in the models answer: %v, %d", err, len(h.puts))
	}
	h = newFakeCatalog()
	h.noKind, h.failList = true, true // kind in neither: nothing is sent
	if err := reporter(h, knownAnswer, nil, &asked).round(context.Background(), "claude", true, false, io.Discard); err == nil || len(h.puts) != 0 {
		t.Fatalf("no kind anywhere: %v, %d", err, len(h.puts))
	}
	h = newFakeCatalog()
	h.noKind = true // fallback to the accounts list
	if err := reporter(h, knownAnswer, nil, &asked).round(context.Background(), "claude", true, false, io.Discard); err != nil || len(h.puts) != 1 {
		t.Fatalf("fallback: %v, %d", err, len(h.puts))
	}
	h = newFakeCatalog()
	h.noKind = true
	h.kinds["claude"] = "openai"
	if err := reporter(h, knownAnswer, nil, &asked).round(context.Background(), "claude", true, false, io.Discard); err == nil || len(h.puts) != 0 {
		t.Fatalf("wrong kind from the list: %v", err)
	}
}

// B: keeper mode asks for no other account; the command does, and a 403 or
// 404 there is normal.
func TestModelsRoundKeeperReadsOnlyOwnModels(t *testing.T) {
	h := newFakeCatalog()
	var asked [][]string
	r := reporter(h, knownAnswer, nil, &asked)
	r.keeper = true
	if err := r.round(context.Background(), "claude", true, false, io.Discard); err != nil {
		t.Fatal(err)
	}
	if strings.Join(h.reads, " ") != "claude" || strings.Contains(strings.Join(asked[0], " "), "claude-3-7-sonnet") {
		t.Errorf("reads %v, asked %v", h.reads, asked)
	}
	for _, st := range []int{403, 404} {
		h = newFakeCatalog()
		h.apiStatus = st
		if err := reporter(h, knownAnswer, nil, &asked).round(context.Background(), "claude", true, false, io.Discard); err != nil || len(h.puts) != 1 {
			t.Errorf("status %d: %v, %d puts", st, err, len(h.puts))
		}
	}
	h = newFakeCatalog()
	h.failList = true
	h.status = 0
	if err := reporter(h, knownAnswer, nil, &asked).round(context.Background(), "claude", true, false, io.Discard); err != nil {
		t.Fatal(err)
	}
}

// C: a 403 for the account itself says what to do, and sends nothing.
func TestModelsRoundForbiddenSaysWhatToDo(t *testing.T) {
	h := newFakeCatalog()
	h.status = 403
	var asked [][]string
	err := reporter(h, knownAnswer, nil, &asked).round(context.Background(), "claude", true, false, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "agent:configure") || !strings.Contains(err.Error(), "keeper") || len(h.puts) != 0 || len(asked) != 0 {
		t.Fatalf("%v, puts %d, asked %d", err, len(h.puts), len(asked))
	}
}

// 6: the connector runs in a new empty config folder without Claude credentials.
func TestAskConnectorModelsIsolatedFromSignIn(t *testing.T) {
	logFile := fakeModelsEnv(t)
	real := filepath.Join(t.TempDir(), "real")
	if err := os.MkdirAll(real, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLAUDE_CONFIG_DIR", real)
	t.Setenv("ADJUTANT_CLAUDE_CONFIG_DIR", real)
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "tok")
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "oauth")
	t.Setenv("ANTHROPIC_API_KEY", "key")
	t.Setenv("CLAUDE_CODE_EXECUTABLE", "/opt/claude")
	cfg, err := config.LoadFromLookup(os.LookupEnv)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ClaudeConfigDir = real
	cfg.ClaudeCodeExecutable = "/opt/claude"
	cfg.AnthropicAPIKey = "key"
	var dirs []string
	for i := 0; i < 2; i++ {
		if _, err := askConnectorModels(context.Background(), cfg, nil); err != nil {
			t.Fatal(err)
		}
		b, _ := os.ReadFile(logFile + ".env")
		dirs = append(dirs, string(b))
	}
	if dirs[0] == "" || dirs[0] == dirs[1] {
		t.Errorf("config folders must be new for each round: %q", dirs)
	}
	for _, line := range strings.Split(strings.TrimSpace(dirs[1]), "\n") {
		if strings.Contains(line, real) {
			t.Errorf("the real config folder is used: %s", line)
		}
	}
	envLog, _ := os.ReadFile(logFile + ".env")
	for _, bad := range []string{"AUTH_TOKEN=", "OAUTH_TOKEN=", "API_KEY="} {
		if strings.Contains(string(envLog), bad+"tok") || strings.Contains(string(envLog), bad+"oauth") || strings.Contains(string(envLog), bad+"key") {
			t.Errorf("credential passed: %s", bad)
		}
	}
	if !strings.Contains(string(envLog), "EXEC=/opt/claude") {
		t.Errorf("CLAUDE_CODE_EXECUTABLE missing: %s", envLog)
	}
	if entries, _ := os.ReadDir(real); len(entries) != 0 {
		t.Errorf("the real config folder was written: %v", entries)
	}
}

// The connector is claude-agent-acp whatever ADJUTANT_ACP_MODE says; an
// explicit ADJUTANT_ACP_BIN is kept only in Claude mode.
func TestAskConnectorModelsAlwaysClaude(t *testing.T) {
	tools := t.TempDir()
	if err := os.MkdirAll(filepath.Join(tools, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"", "agy", "claude"} {
		logFile := fakeModelsEnv(t)
		t.Setenv("ADJUTANT_ACP_MODE", mode)
		explicit := os.Getenv("ADJUTANT_ACP_BIN")
		// The tools folder holds the real connector for the non-Claude modes.
		t.Setenv("ADJUTANT_TOOLS_DIR", tools)
		data, _ := os.ReadFile(explicit)
		if err := os.WriteFile(filepath.Join(tools, "bin", "claude-agent-acp"), data, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(tools, "bin", "agy"), []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		cfg, err := config.LoadFromLookup(os.LookupEnv)
		if err != nil {
			t.Fatalf("%q: %v", mode, err)
		}
		bin, args := cfg.ClaudeConnector()
		if mode == "claude" {
			if bin != explicit {
				t.Errorf("%q: explicit bin dropped: %s", mode, bin)
			}
		} else if bin != filepath.Join(tools, "bin", "claude-agent-acp") || len(args) != 0 {
			t.Errorf("%q: %s %v", mode, bin, args)
		}
		if got, err := askConnectorModels(context.Background(), cfg, nil); err != nil || len(got.KnownModels) != 1 {
			t.Errorf("%q: %+v, %v", mode, got, err)
		}
		if b, _ := os.ReadFile(logFile); !strings.Contains(string(b), "_providers/models") {
			t.Errorf("%q: connector not asked", mode)
		}
	}
}

// The keeper reports through claude-agent-acp too.
func TestKeeperModelReportsUseClaudeConnector(t *testing.T) {
	t.Setenv("ADJUTANT_ACP_MODE", "agy")
	t.Setenv("ADJUTANT_TOOLS_DIR", t.TempDir())
	cfg, err := config.LoadFromLookup(os.LookupEnv)
	if err != nil {
		t.Fatal(err)
	}
	cfg.AuthKeeper = true
	cfg.HiveURL = "http://hive.invalid"
	cfg.ModelAccounts = []string{"claude"}
	r, err := newModelReporter(cfg)
	if err != nil {
		t.Fatal(err)
	}
	_, askErr := r.ask(context.Background(), nil)
	if askErr == nil || strings.Contains(askErr.Error(), "agy") || !strings.Contains(askErr.Error(), "claude-agent-acp") {
		t.Errorf("keeper did not use claude-agent-acp: %v", askErr)
	}
}
