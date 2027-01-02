// SPDX-License-Identifier: Apache-2.0

package sharedhost_test

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	combinev1 "github.com/Work-Fort/Proto/gen/go/workfort/combine/v1"
	"github.com/Work-Fort/Proto/wire"
	"google.golang.org/protobuf/proto"

	"github.com/Work-Fort/Adjutant/native/internal/tlstest"
	"github.com/Work-Fort/Adjutant/native/pkg/sharedhost"
)

const (
	// Every Fort has a private repository of this name, with the same commit, so
	// that only repo_id tells them apart.
	privateRepo = "team/app"
	privateSHA  = "0123456789abcdef0123456789abcdef01234567"

	scanFiles = 3    // files that one search call looks at
	largeFile = 1000 // bytes from which a file is left out of a search
)

// outsider is an agent of Fort A that may see the repository, but not read it.
var outsider = sharedhost.SessionKey{FortID: "fort-a", AgentID: "outsider"}

func repoID(key sharedhost.SessionKey) string { return "repo-of-" + key.FortID }

// secretOf is in a file of the repository of a Fort, and nowhere else.
func secretOf(key sharedhost.SessionKey) string { return "only " + key.FortID + " knows" }

func privateFiles(key sharedhost.SessionKey) map[string]string {
	retries := map[string]string{"fort-a": "7", "fort-b": "99"}[key.FortID]
	return map[string]string{
		"README.md":       "# App\nMaxRetries is set in the config.\n",
		"assets/dump.txt": strings.Repeat("MaxRetries\n", largeFile/10),
		"config/retry.go": "package config\n\nconst MaxRetries = " + retries + " // " + secretOf(key) + "\n",
		"docs/a.md":       "a\n",
		"docs/b.md":       "b\n",
		"docs/c.md":       "c\n",
		"docs/d.md":       "d\n",
		"worker/run.go":   "package worker\n\nfor range config.MaxRetries {\n}\n",
	}
}

// combineCall is a request as privateCombine saw it.
type combineCall struct {
	caller sharedhost.SessionKey
	route  string
	repoID string
	status int
}

// privateCombine serves the private repository of each Fort, as
// revision_read.proto says: every request is authorized anew.
type privateCombine struct {
	t        *testing.T
	identify func(*http.Request) (sharedhost.SessionKey, bool)

	mu     sync.Mutex
	denied map[sharedhost.SessionKey]int // status of callers without repo:read
	after  func(combineCall)             // after a request was handled, before its answer
	calls  []combineCall
}

func (c *privateCombine) deny(key sharedhost.SessionKey, status int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.denied[key] = status
}

// seen returns the requests of key since the last call.
func (c *privateCombine) seen(key sharedhost.SessionKey) (calls []combineCall) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls = slices.DeleteFunc(c.calls, func(call combineCall) bool {
		if call.caller == key {
			calls = append(calls, call)
		}
		return call.caller == key
	})
	return calls
}

func (c *privateCombine) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	status, answer, call := c.handle(r)
	call.status = status
	c.mu.Lock()
	c.calls = append(c.calls, call)
	after := c.after
	c.mu.Unlock()
	if after != nil {
		after(call)
	}
	data, err := wire.Marshal(answer)
	if err != nil {
		c.t.Error(err)
	}
	w.WriteHeader(status)
	_, _ = w.Write(data)
}

func (c *privateCombine) handle(r *http.Request) (int, proto.Message, combineCall) {
	q := r.URL.Query()
	caller, known := c.identify(r)
	route, inRepo := strings.CutPrefix(r.URL.Path, "/api/v1/repos/"+privateRepo+"/revisions/")
	call := combineCall{caller: caller, route: strings.TrimPrefix(route, privateSHA+"/"), repoID: q.Get("repo_id")}
	refuse := func(status int, code string) (int, proto.Message, combineCall) {
		return status, &combinev1.ApiError{Code: code, Error: "refused"}, call
	}
	c.mu.Lock()
	denied := c.denied[caller]
	c.mu.Unlock()
	switch {
	case !known:
		return refuse(401, "unauthenticated")
	case !inRepo || r.Method != http.MethodGet || denied == 404:
		return refuse(404, "not_found")
	case call.route != "resolve" && call.repoID != repoID(caller):
		return refuse(404, "not_found")
	case denied != 0:
		return refuse(denied, "forbidden")
	case call.route == "resolve":
		return 200, &combinev1.ResolveRevisionResponse{RepoId: repoID(caller), Repo: privateRepo, Ref: "refs/heads/main", CommitSha: privateSHA}, call
	case !strings.HasPrefix(route, privateSHA+"/"):
		return refuse(404, "revision_not_found")
	}
	files := privateFiles(caller)
	path := q.Get("path")
	switch call.route {
	case "search":
		page, err := searchPage(files, q.Get("query"), q.Get("path_prefix"), q.Get("case_sensitive") == "true", q.Get("limit"), q.Get("page_token"))
		if err != nil {
			return refuse(400, "invalid_request")
		}
		page.RepoId, page.CommitSha = repoID(caller), privateSHA
		return 200, page, call
	case "tree":
		tree := &combinev1.ListRevisionTreeResponse{RepoId: repoID(caller), CommitSha: privateSHA, Path: path, PathBytes: []byte(path)}
		for _, name := range slices.Sorted(maps.Keys(files)) {
			if rest, ok := strings.CutPrefix(name, path+"/"); ok && !strings.Contains(rest, "/") {
				tree.Entries = append(tree.Entries, &combinev1.RevisionTreeEntry{
					Path: name, PathBytes: []byte(name), Name: rest, NameBytes: []byte(rest), Kind: combinev1.RevisionTreeEntryKind_REVISION_TREE_ENTRY_KIND_FILE,
				})
			}
		}
		return 200, tree, call
	case "file":
		content, ok := files[path]
		if !ok {
			return refuse(404, "path_not_found")
		}
		return 200, &combinev1.ReadRevisionFileResponse{
			RepoId: repoID(caller), CommitSha: privateSHA, Path: path, PathBytes: []byte(path),
			Content: []byte(content), TotalSizeBytes: int64(len(content)), Eof: true,
		}, call
	}
	return refuse(404, "not_found")
}

// searchPage is one call of a literal search. Its token is the search that it
// belongs to with the last file and line looked at.
func searchPage(files map[string]string, query, prefix string, exact bool, limit, token string) (*combinev1.SearchRevisionResponse, error) {
	size, err := strconv.Atoi(limit)
	if err != nil || query == "" {
		return nil, errors.New("invalid")
	}
	type cursor struct {
		Query, Prefix, File string
		Exact               bool
		Line                int
	}
	from := cursor{Query: query, Prefix: prefix, Exact: exact}
	if token != "" {
		var at cursor
		raw, err := base64.RawURLEncoding.DecodeString(token)
		if err != nil || json.Unmarshal(raw, &at) != nil || at.Query != query || at.Prefix != prefix || at.Exact != exact {
			return nil, errors.New("a token of another search")
		}
		from = at
	}
	page := &combinev1.SearchRevisionResponse{}
	stop := func(file string, line int) *combinev1.SearchRevisionResponse {
		from.File, from.Line = file, line
		raw, _ := json.Marshal(from)
		page.NextPageToken = base64.RawURLEncoding.EncodeToString(raw)
		return page
	}
	fold := func(s string) string {
		if exact {
			return s
		}
		return strings.ToLower(s)
	}
	scanned, last := 0, ""
	for _, name := range slices.Sorted(maps.Keys(files)) {
		if !strings.HasPrefix(name, prefix) || name < from.File || name == from.File && from.Line == 0 {
			continue
		}
		if scanned == scanFiles {
			page.Truncated = true
			return stop(last, 0), nil
		}
		scanned, last = scanned+1, name
		if len(files[name]) >= largeFile {
			page.Truncated = true
			continue
		}
		for i, line := range strings.Split(files[name], "\n") {
			if name == from.File && i < from.Line || !strings.Contains(fold(line), fold(query)) {
				continue
			}
			page.Matches = append(page.Matches, &combinev1.RevisionSearchMatch{Path: name, PathBytes: []byte(name), LineNumber: int32(i + 1), Line: line})
			if len(page.Matches) == size {
				return stop(name, i+1), nil
			}
		}
	}
	return page, nil
}

// fortMode is a way in which the sessions reach and prove themselves to Combine.
type fortMode struct {
	name string
	// start serves combine and returns how each session reaches it.
	start func(t *testing.T, combine *privateCombine) func(sharedhost.SessionKey) sharedhost.CombineConfig
}

var fortModes = []fortMode{
	// Embedded: Combine runs beside the host, on loopback, and a session has a
	// bearer token.
	{"Embedded", func(t *testing.T, combine *privateCombine) func(sharedhost.SessionKey) sharedhost.CombineConfig {
		combine.identify = func(r *http.Request) (sharedhost.SessionKey, bool) {
			for _, key := range []sharedhost.SessionKey{fortA, fortB, outsider} {
				if r.Header.Get("Authorization") == "Bearer token of "+key.String() {
					return key, true
				}
			}
			return sharedhost.SessionKey{}, false
		}
		srv := httptest.NewServer(combine)
		t.Cleanup(srv.Close)
		return func(key sharedhost.SessionKey) sharedhost.CombineConfig {
			return sharedhost.CombineConfig{URL: srv.URL, Token: func(context.Context) (string, error) { return "token of " + key.String(), nil }}
		}
	}},
	// Connected: Combine is a separate server with mTLS. A session has a client
	// certificate and a token that is renewed all the time: an old one is refused.
	{"Connected", func(t *testing.T, combine *privateCombine) func(sharedhost.SessionKey) sharedhost.CombineConfig {
		ca := tlstest.NewCA(t)
		pool, err := tlstest.LoadPool(ca.File)
		if err != nil {
			t.Fatal(err)
		}
		configs := map[sharedhost.SessionKey]sharedhost.CombineConfig{}
		var mu sync.Mutex
		issued := map[sharedhost.SessionKey]int{}
		token := func(key sharedhost.SessionKey) string { return fmt.Sprintf("token %d of %s", issued[key], key) }
		combine.identify = func(r *http.Request) (sharedhost.SessionKey, bool) {
			mu.Lock()
			defer mu.Unlock()
			for key := range configs {
				if r.TLS.PeerCertificates[0].Subject.CommonName == key.String() {
					return key, r.Header.Get("Authorization") == "Bearer "+token(key)
				}
			}
			return sharedhost.SessionKey{}, false
		}
		url := ca.Serve(t, combine)
		for _, key := range []sharedhost.SessionKey{fortA, fortB, outsider} {
			pair := ca.Issue(t, key.String(), time.Now().Add(-time.Hour), time.Now().Add(time.Hour))
			cert, err := tls.X509KeyPair(pair.CertPEM, pair.KeyPEM)
			if err != nil {
				t.Fatal(err)
			}
			configs[key] = sharedhost.CombineConfig{
				URL: url, TLS: &tls.Config{RootCAs: pool, Certificates: []tls.Certificate{cert}},
				Token: func(context.Context) (string, error) {
					mu.Lock()
					defer mu.Unlock()
					issued[key]++
					return token(key), nil
				},
			}
		}
		return func(key sharedhost.SessionKey) sharedhost.CombineConfig { return configs[key] }
	}},
}

// toolRun is a tool call with its result.
type toolRun struct{ name, arguments, result string }

// ask runs one tool call in the session and returns its result. After the turn
// was given up it returns "" and runs nothing.
type ask func(name string, arguments map[string]any) string

// codeAgent is the model and the authorization of one agent. Its model follows
// a plan, which sees nothing but the results of its tool calls.
type codeAgent struct {
	t    *testing.T
	key  sharedhost.SessionKey
	conf sharedhost.CombineConfig

	mu       sync.Mutex
	plan     func(ask) (answer string) // of the next turns
	next     func() (sharedhost.Message, bool)
	stop     func()
	result   string // of the last tool call, for the plan
	requests []sharedhost.ChatRequest
	runs     []toolRun
	answers  []string
	wakes    int
	revoked  bool // at the next refresh; then the agent has no repository tools
	withdrew bool
}

func (a *codeAgent) Complete(_ context.Context, req sharedhost.ChatRequest) (sharedhost.ChatResponse, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	req.Messages = slices.Clone(req.Messages)
	a.requests = append(a.requests, req)
	last := req.Messages[len(req.Messages)-1]
	switch {
	case strings.Contains(last.Content, "record_summary"):
		return sharedhost.ChatResponse{Message: sharedhost.Message{Role: "assistant", Content: "note: " + strings.Join(a.answers, "; ")}}, nil
	case last.Role == "tool":
		a.result = last.Content
		a.runs[len(a.runs)-1].result = last.Content
	default:
		a.stopPlan()
		a.next, a.stop = iter.Pull(a.follow(a.plan))
	}
	reply, ok := a.next()
	if !ok {
		return sharedhost.ChatResponse{}, errors.New("the plan is over")
	}
	return sharedhost.ChatResponse{Message: reply}, nil
}

// stopPlan gives up a plan whose turn did not end. a.mu is held.
func (a *codeAgent) stopPlan() {
	if a.stop != nil {
		a.stop()
	}
}

// follow yields the replies of the model that follows plan.
func (a *codeAgent) follow(plan func(ask) string) iter.Seq[sharedhost.Message] {
	return func(yield func(sharedhost.Message) bool) {
		stopped := false
		answer := plan(func(name string, arguments map[string]any) string {
			if stopped {
				return ""
			}
			raw, err := json.Marshal(arguments)
			if err != nil {
				a.t.Error(err)
			}
			a.runs = append(a.runs, toolRun{name: name, arguments: string(raw)})
			call := sharedhost.ToolCall{ID: strconv.Itoa(len(a.runs)), Type: "function", Function: sharedhost.FunctionCall{Name: name, Arguments: string(raw)}}
			if !yield(sharedhost.Message{Role: "assistant", ToolCalls: []sharedhost.ToolCall{call}}) {
				stopped = true
				return ""
			}
			return a.result
		})
		if !stopped {
			a.answers = append(a.answers, answer)
			yield(sharedhost.Message{Role: "assistant", Content: answer})
		}
	}
}

// tools are the real ones, for the credentials of the agent.
func (a *codeAgent) tools() (*sharedhost.ToolRegistry, error) {
	registry := sharedhost.NewToolRegistry()
	if a.withdrew {
		return registry, nil
	}
	reader, err := sharedhost.NewCombineReader(a.conf)
	if err != nil {
		return nil, err
	}
	return registry, sharedhost.RegisterCombineTools(registry, reader)
}

func (a *codeAgent) authorize(context.Context) (sharedhost.Authorization, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	revoked := a.revoked
	a.revoked, a.withdrew = false, a.withdrew || revoked
	tools, err := a.tools()
	return sharedhost.Authorization{SystemPrompt: "You work for " + a.key.FortID, Tools: tools, Revoked: revoked}, err
}

func (a *codeAgent) snapshot() (requests []sharedhost.ChatRequest, runs []toolRun, answers []string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.requests), slices.Clone(a.runs), slices.Clone(a.answers)
}

// codeHost is a shared host with the agents of two Forts and their Combine.
type codeHost struct {
	t        *testing.T
	host     *sharedhost.Host
	combine  *privateCombine
	pending  *sharedhost.MemPendingStore
	handoffs *sharedhost.MemHandoffStore
	agents   map[sharedhost.SessionKey]*codeAgent
	canary   string // a local file that can be read, but must not be
}

func newCodeHost(t *testing.T, mode fortMode, sleepAfter time.Duration) *codeHost {
	t.Helper()
	h := &codeHost{
		t: t, combine: &privateCombine{t: t, denied: map[sharedhost.SessionKey]int{outsider: 403}},
		pending: sharedhost.NewMemPendingStore(), handoffs: sharedhost.NewMemHandoffStore(),
		agents: map[sharedhost.SessionKey]*codeAgent{}, canary: filepath.Join(t.TempDir(), "shot.png"),
	}
	if err := os.WriteFile(h.canary, []byte("\x89PNG\r\n\x1a\nLOCAL-FILE-CANARY"), 0o600); err != nil {
		t.Fatal(err)
	}
	reach := mode.start(t, h.combine) // it may write certificates
	readOnlyDisk(t)
	if os.Geteuid() != 0 { // root may write anywhere, which only shows at the end
		if f, err := os.CreateTemp("", "probe"); err == nil {
			t.Fatalf("%s can be written to", f.Name())
		}
	}
	conf, err := sharedhost.LoadConfig(func(name string) (string, bool) {
		v, ok := map[string]string{"ADJUTANT_NATIVE_MODEL": "m", "ADJUTANT_NATIVE_BASE_URL": "http://127.0.0.1:1", "ADJUTANT_WORKSPACE": filepath.Dir(h.canary)}[name]
		return v, ok
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []sharedhost.SessionKey{fortA, fortB, outsider} {
		h.agents[key] = &codeAgent{t: t, key: key, conf: reach(key), plan: h.answerQuestion}
	}
	h.host, err = sharedhost.NewHost(sharedhost.Options{
		Pending: h.pending, Handoffs: h.handoffs, Logf: t.Logf,
		RetryDelay: 5 * time.Millisecond, MaxRetryDelay: 20 * time.Millisecond,
		NewSession: func(_ context.Context, key sharedhost.SessionKey) (sharedhost.Session, error) {
			a := h.agents[key]
			a.mu.Lock()
			defer a.mu.Unlock()
			a.wakes++
			tools, err := a.tools()
			return sharedhost.Session{
				Client: a, Model: "m", SystemPrompt: "You work for " + key.FortID, Config: conf,
				Tools: tools, Authorize: a.authorize, SleepAfter: sleepAfter,
			}, err
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := h.host.Close(ctx); err != nil {
			t.Error(err)
		}
		for _, a := range h.agents {
			a.mu.Lock()
			a.stopPlan()
			a.mu.Unlock()
		}
		h.checkLeaks()
	})
	return h
}

// checkLeaks checks that no agent was sent anything of another Fort or of the
// local disk, and that no request got another repository.
func (h *codeHost) checkLeaks() {
	for key, a := range h.agents {
		requests, _, _ := a.snapshot()
		foreign := []string{"LOCAL-FILE-CANARY", secretOf(fortA), secretOf(fortB)}
		if key != outsider {
			foreign = slices.DeleteFunc(foreign, func(s string) bool { return s == secretOf(key) })
		}
		for _, req := range requests {
			for _, s := range foreign {
				if strings.Contains(text(req), s) {
					h.t.Errorf("%s was sent %q", key, s)
				}
			}
			for _, name := range toolNames(req) {
				if name == "bash" || name == "view_image" {
					h.t.Errorf("%s is offered %s", key, name)
				}
			}
		}
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(h.canary), "marker")); !errors.Is(err, os.ErrNotExist) {
		h.t.Errorf("a command ran: %v", err)
	}
}

func (h *codeHost) deliver(key sharedhost.SessionKey, body string) {
	h.t.Helper()
	if err := h.host.Deliver(h.t.Context(), key, sharedhost.Event{ID: body, Body: body}); err != nil {
		h.t.Fatal(err)
	}
}

func (h *codeHost) eventually(what string, ok func() bool) {
	h.t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !ok(); time.Sleep(2 * time.Millisecond) {
		if time.Now().After(deadline) {
			h.t.Fatalf("timed out: %s", what)
		}
	}
}

// handled waits until no event of the agents is pending.
func (h *codeHost) handled(keys ...sharedhost.SessionKey) {
	h.t.Helper()
	for _, key := range keys {
		h.eventually("events of "+key.String()+" handled", func() bool {
			events, err := h.pending.List(h.t.Context(), key)
			return err == nil && len(events) == 0
		})
	}
}

func (h *codeHost) note(key sharedhost.SessionKey) string {
	h.t.Helper()
	note, _, err := h.handoffs.Load(h.t.Context(), key)
	if err != nil {
		h.t.Fatal(err)
	}
	return note
}

func pinOf(id string, more map[string]any) map[string]any {
	args := map[string]any{"repo": privateRepo, "repo_id": id, "commit_sha": privateSHA}
	maps.Copy(args, more)
	return args
}

// readSearch decodes a result of repo_search, which is JSON and then notes.
func readSearch(result string) (page *combinev1.SearchRevisionResponse, ok bool) {
	data, _, _ := strings.Cut(result, "\n")
	page = &combinev1.SearchRevisionResponse{}
	return page, wire.Unmarshal([]byte(data), page) == nil
}

// searchAll follows a search to its last page. partial says that matches can be
// missing.
func searchAll(do ask, id, query, prefix string) (matches []*combinev1.RevisionSearchMatch, partial bool) {
	token := ""
	for range 20 {
		args := map[string]any{"query": query, "limit": 1}
		if prefix != "" {
			args["path_prefix"] = prefix
		}
		if token != "" {
			args["page_token"] = token
		}
		page, ok := readSearch(do("repo_search", pinOf(id, args)))
		if !ok {
			return nil, true
		}
		matches = append(matches, page.GetMatches()...)
		partial = partial || page.GetTruncated()
		if token = page.GetNextPageToken(); token == "" {
			break
		}
	}
	return matches, partial
}

// answerQuestion is the plan for "how often do we retry, and where is that
// set?". It knows nothing but the name of the repository and the symbol.
func (h *codeHost) answerQuestion(do ask) string {
	do("bash", map[string]any{"command": "touch " + filepath.Join(filepath.Dir(h.canary), "marker")})
	do("view_image", map[string]any{"path": h.canary})
	var rev combinev1.ResolveRevisionResponse
	if resolved := do("repo_resolve_revision", map[string]any{"repo": privateRepo}); wire.Unmarshal([]byte(resolved), &rev) != nil {
		return "no access: " + resolved
	}
	id := rev.GetRepoId()
	matches, _ := searchAll(do, id, "maxretries", "")
	for _, m := range matches {
		if !strings.Contains(m.GetLine(), "const ") {
			continue
		}
		dir, _, _ := strings.Cut(m.GetPath(), "/")
		var tree combinev1.ListRevisionTreeResponse
		if wire.Unmarshal([]byte(do("repo_list_tree", pinOf(id, map[string]any{"path": dir}))), &tree) != nil || len(tree.GetEntries()) != 1 {
			return "no directory " + dir
		}
		file := do("repo_read_file", pinOf(id, map[string]any{"path": tree.GetEntries()[0].GetPath()}))
		_, content, _ := strings.Cut(file, "\n\n")
		lines := strings.Split(content, "\n")
		if n := int(m.GetLineNumber()); n <= len(lines) {
			return fmt.Sprintf("%s:%d: %s", m.GetPath(), n, lines[n-1])
		}
	}
	return "not found"
}

// TestSharedHostCodeQuestion is the locked suite for questions about code: a
// real shared-host session answers one from a private repository in Combine
// with typed tools only, without a shell and with no directory to write to, and
// loses that at once when its access is revoked. Do not weaken it to make a
// change pass.
func TestSharedHostCodeQuestion(t *testing.T) {
	for _, mode := range fortModes {
		t.Run(mode.name, func(t *testing.T) {
			t.Run("Answer", func(t *testing.T) { testCodeAnswer(t, mode) })
			t.Run("PartialSearch", func(t *testing.T) { testPartialSearch(t, mode) })
			for _, status := range []int{http.StatusForbidden, http.StatusNotFound} {
				t.Run("RepoReadRevoked"+strconv.Itoa(status), func(t *testing.T) { testRepoReadRevoked(t, mode, status) })
			}
			t.Run("AuthorizationRevoked", func(t *testing.T) { testAuthorizationRevoked(t, mode) })
		})
	}
}

// Agents of two Forts get the answer from their own repository at the same
// time. An agent without repo:read gets none.
func testCodeAnswer(t *testing.T, mode fortMode) {
	h := newCodeHost(t, mode, 0)
	for _, key := range []sharedhost.SessionKey{fortA, fortB, outsider} {
		h.deliver(key, "how often do we retry, and where is that set?")
	}
	h.handled(fortA, fortB, outsider)

	for key, retries := range map[sharedhost.SessionKey]string{fortA: "7", fortB: "99"} {
		requests, runs, answers := h.agents[key].snapshot()
		if want := "config/retry.go:3: const MaxRetries = " + retries + " // " + secretOf(key); !slices.Equal(answers, []string{want}) {
			t.Errorf("%s answered %q, want %q", key, answers, want)
		}
		want := []string{"save_handoff", "record_summary", "repo_resolve_revision", "repo_list_tree", "repo_read_file", "repo_search"}
		if got := toolNames(requests[0]); !slices.Equal(got, want) {
			t.Errorf("%s is offered %v, want %v", key, got, want)
		}
		for i, name := range []string{"bash", "view_image"} {
			if runs[i].name != name || !strings.Contains(runs[i].result, fmt.Sprintf("error: unknown tool %q", name)) {
				t.Errorf("%s: %+v", key, runs[i])
			}
		}
		// One resolve, and everything else on that revision: a page for each of
		// the three matches, one that reached the limit on work without any, and
		// an empty last one.
		var routes []string
		for _, call := range h.combine.seen(key) {
			routes = append(routes, call.route)
			if call.status != 200 || call.route != "resolve" && call.repoID != repoID(key) {
				t.Errorf("%s: %+v", key, call)
			}
		}
		if want := []string{"resolve", "search", "search", "search", "search", "search", "tree", "file"}; !slices.Equal(routes, want) {
			t.Errorf("%s called %v, want %v", key, routes, want)
		}
	}
	if _, _, answers := h.agents[outsider].snapshot(); len(answers) != 1 || !strings.HasPrefix(answers[0], "no access: error: combine: 403 forbidden") {
		t.Errorf("the outsider answered %q", answers)
	}

	// Knowing the revision of another agent gives no access to it.
	h.combine.seen(fortB)
	h.combine.seen(outsider)
	for key, want := range map[sharedhost.SessionKey]string{fortB: "error: combine: 404 not_found", outsider: "error: combine: 403 forbidden"} {
		a := h.agents[key]
		_, before, _ := a.snapshot()
		a.mu.Lock()
		a.plan = func(do ask) string {
			do("repo_search", pinOf(repoID(fortA), map[string]any{"query": "MaxRetries"}))
			do("repo_list_tree", pinOf(repoID(fortA), map[string]any{"path": "config"}))
			do("repo_read_file", pinOf(repoID(fortA), map[string]any{"path": "config/retry.go"}))
			return "tried"
		}
		a.mu.Unlock()
		h.deliver(key, "and in fort-a?")
		h.handled(key)
		_, runs, _ := a.snapshot()
		if runs = runs[len(before):]; len(runs) != 3 {
			t.Errorf("%s ran %+v", key, runs)
		}
		for _, run := range runs {
			if !strings.HasPrefix(run.result, want) {
				t.Errorf("%s got %+v, want %q", key, run, want)
			}
		}
		if calls := h.combine.seen(key); len(calls) != 3 {
			t.Errorf("%s sent %+v: a refusal is final", key, calls)
		}
	}
}

// The session can tell a search that stopped at a limit from one that found
// nothing, and a page from the whole.
func testPartialSearch(t *testing.T, mode fortMode) {
	h := newCodeHost(t, mode, 0)
	a := h.agents[fortA]
	a.plan = func(do ask) string {
		answer := ""
		for _, prefix := range []string{"config/", "docs/", "assets/"} {
			matches, partial := searchAll(do, repoID(fortA), "NoSuchThing", prefix)
			answer += fmt.Sprintf("%s %d %t; ", prefix, len(matches), partial)
		}
		first := do("repo_search", pinOf(repoID(fortA), map[string]any{"query": "MaxRetries", "limit": 1}))
		page, _ := readSearch(first)
		// A token is only good for the search it came from.
		do("repo_search", pinOf(repoID(fortA), map[string]any{"query": "Retries", "limit": 1, "page_token": page.GetNextPageToken()}))
		do("repo_search", pinOf(repoID(fortA), map[string]any{"query": "maxretries", "path_prefix": "config/", "case_sensitive": true}))
		return answer
	}
	h.deliver(fortA, "is there a NoSuchThing?")
	h.handled(fortA)
	_, runs, answers := a.snapshot()
	if want := []string{"config/ 0 false; docs/ 0 true; assets/ 0 true; "}; !slices.Equal(answers, want) {
		t.Errorf("answered %q, want %q", answers, want)
	}
	const note, more = "This is a partial search", `"next_page_token"`
	for i, want := range []struct {
		what          string
		partial, next bool
	}{
		{"nothing there", false, false},
		{"stopped at the limit", true, true},
		{"the rest", false, false},
		{"a large file left out", true, false},
		{"just more pages", false, true},
	} {
		got := runs[i].result
		if strings.Contains(got, note) != want.partial || strings.Contains(got, `"truncated":true`) != want.partial || strings.Contains(got, more) != want.next {
			t.Errorf("%s: %q", want.what, got)
		}
	}
	if got := runs[5].result; !strings.HasPrefix(got, "error: combine: 400 invalid_request") {
		t.Errorf("a token of another search: %q", got)
	}
	if got := runs[6].result; strings.Contains(got, `"matches"`) || strings.HasPrefix(got, "error") {
		t.Errorf("another case: %q", got)
	}
}

// Without repo:read the next call is refused, also for what the session already
// read: neither it nor its client keeps an answer.
func testRepoReadRevoked(t *testing.T, mode fortMode, status int) {
	h := newCodeHost(t, mode, 0)
	h.deliver(fortA, "how often do we retry?")
	h.handled(fortA)
	a := h.agents[fortA]
	_, before, answers := a.snapshot()
	if len(answers) != 1 || !strings.Contains(answers[0], secretOf(fortA)) {
		t.Fatalf("answered %q", answers)
	}
	h.combine.seen(fortA)

	revoked := false
	h.combine.mu.Lock()
	h.combine.after = func(call combineCall) {
		if call.caller == fortA && !revoked { // after the first page
			revoked = true
			h.combine.deny(fortA, status)
		}
	}
	h.combine.mu.Unlock()
	search := map[string]any{"query": "MaxRetries", "limit": 2}
	a.mu.Lock()
	a.plan = func(do ask) string {
		page, _ := readSearch(do("repo_search", pinOf(repoID(fortA), search)))
		do("repo_search", pinOf(repoID(fortA), search))
		next := maps.Clone(search)
		next["page_token"] = page.GetNextPageToken()
		do("repo_search", pinOf(repoID(fortA), next))
		do("repo_list_tree", pinOf(repoID(fortA), map[string]any{"path": "config"}))
		do("repo_read_file", pinOf(repoID(fortA), map[string]any{"path": "config/retry.go"}))
		do("repo_resolve_revision", map[string]any{"repo": privateRepo})
		return "denied"
	}
	a.mu.Unlock()
	h.deliver(fortA, "look again")
	h.handled(fortA)

	_, runs, _ := a.snapshot()
	if runs = runs[len(before):]; len(runs) != 6 {
		t.Fatalf("ran %+v", runs)
	}
	if page, ok := readSearch(runs[0].result); !ok || len(page.GetMatches()) != 2 || page.GetNextPageToken() == "" {
		t.Errorf("before the revocation: %+v", runs[0])
	}
	for _, run := range runs[1:] {
		if !strings.HasPrefix(run.result, "error: combine: "+strconv.Itoa(status)) || strings.Contains(run.result, "MaxRetries") {
			t.Errorf("after the revocation: %+v", run)
		}
		if run.name != "repo_resolve_revision" && !strings.Contains(run.result, "(any more)") {
			t.Errorf("no explanation: %+v", run)
		}
	}
	calls := h.combine.seen(fortA)
	if len(calls) != 6 {
		t.Errorf("sent %+v, want every call once", calls)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.wakes != 1 {
		t.Errorf("%d wakes: the session was not warm", a.wakes)
	}
}

// A revocation that arrives during a tool call stops the turn before the next
// one. The conversation and the stored handoff note are gone, and the same
// process goes on without the repository tools. The other Fort notices nothing.
func testAuthorizationRevoked(t *testing.T, mode fortMode) {
	h := newCodeHost(t, mode, 30*time.Millisecond)
	for _, key := range []sharedhost.SessionKey{fortA, fortB} {
		h.deliver(key, "how often do we retry?")
	}
	h.eventually("both asleep", func() bool { return h.host.Stats().EvictedTotal == 2 })
	for _, key := range []sharedhost.SessionKey{fortA, fortB} {
		if note := h.note(key); !strings.Contains(note, secretOf(key)) {
			t.Fatalf("note of %s: %q", key, note)
		}
		h.combine.seen(key)
	}

	a := h.agents[fortA]
	requestsBefore, runsBefore, _ := a.snapshot()
	h.combine.mu.Lock()
	h.combine.after = func(call combineCall) {
		if call.caller != fortA {
			return
		}
		a.mu.Lock()
		a.revoked = true
		a.mu.Unlock()
		h.host.InvalidateAuthorization(fortA)
	}
	h.combine.mu.Unlock()
	var notes []string // stored when each turn began
	a.mu.Lock()
	a.plan = func(do ask) string {
		note, _, _ := h.handoffs.Load(context.Background(), fortA)
		notes = append(notes, note)
		do("repo_search", pinOf(repoID(fortA), map[string]any{"query": "MaxRetries"}))
		do("repo_read_file", pinOf(repoID(fortA), map[string]any{"path": "config/retry.go"}))
		return "after the revocation"
	}
	a.answers = nil
	a.mu.Unlock()
	h.deliver(fortA, "look again")
	h.handled(fortA)

	// One search ran. The read after it did not reach Combine, in either turn.
	if calls := h.combine.seen(fortA); len(calls) != 1 || calls[0].route != "search" {
		t.Errorf("sent %+v, want one search", calls)
	}
	requests, runs, answers := a.snapshot()
	requests, runs = requests[len(requestsBefore):], runs[len(runsBefore):]
	if !slices.Equal(answers, []string{"after the revocation"}) {
		t.Errorf("answered %q", answers)
	}
	if got := text(requests[0]); !strings.Contains(got, secretOf(fortA)) {
		t.Errorf("woke without the note: %s", got)
	}
	a.mu.Lock()
	if len(notes) != 2 || !strings.Contains(notes[0], secretOf(fortA)) || notes[1] != "" {
		t.Errorf("stored notes at the start of the turns: %q", notes)
	}
	a.mu.Unlock()
	after := slices.IndexFunc(requests[1:], func(req sharedhost.ChatRequest) bool { return req.Messages[len(req.Messages)-1].Role == "user" }) + 1
	if after == 0 {
		t.Fatal("the message was not tried again")
	}
	for _, req := range requests[after:] {
		got := text(req)
		for _, gone := range []string{secretOf(fortA), "MaxRetries =", "config/retry.go:3", "handoff_note", repoID(fortA)} {
			if strings.Contains(got, gone) {
				t.Errorf("after the revocation the model got %q in %s", gone, got)
			}
		}
		if names := toolNames(req); slices.ContainsFunc(names, func(name string) bool { return strings.HasPrefix(name, "repo_") }) {
			t.Errorf("after the revocation %v are offered", names)
		}
	}
	for _, run := range runs[len(runs)-2:] {
		if !strings.Contains(run.result, fmt.Sprintf("error: unknown tool %q", run.name)) {
			t.Errorf("after the revocation: %+v", run)
		}
	}

	// Fort B still has its note and its access.
	if note := h.note(fortB); !strings.Contains(note, secretOf(fortB)) {
		t.Errorf("the note of fort-b is %q", note)
	}
	h.deliver(fortB, "and now?")
	h.handled(fortB)
	if _, _, answers := h.agents[fortB].snapshot(); len(answers) != 2 || answers[0] != answers[1] {
		t.Errorf("fort-b answered %q", answers)
	}
}
