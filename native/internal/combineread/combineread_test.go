// SPDX-License-Identifier: Apache-2.0

package combineread

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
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

	"github.com/Work-Fort/Adjutant/native/internal/clientcert"
	"github.com/Work-Fort/Adjutant/native/internal/config"
	"github.com/Work-Fort/Adjutant/native/internal/llm"
	"github.com/Work-Fort/Adjutant/native/internal/loop"
	"github.com/Work-Fort/Adjutant/native/internal/tlstest"
)

const (
	testRepo = "team/app"
	testID   = "repo_1"
	testSHA  = "0123456789abcdef0123456789abcdef01234567"
	testBlob = "89abcdef0123456789abcdef0123456789abcdef"
	latin1   = "caf\xe9.txt" // not valid UTF-8
)

// fakeCombine serves one repository with one commit, reading requests as
// strictly as revision_read.proto says.
type fakeCombine struct {
	*httptest.Server

	mu       sync.Mutex
	repoID   string            // of the repository that has the name now
	files    map[string]string // by exact path
	requests []*http.Request
}

func newFakeCombine(t *testing.T, files map[string]string) *fakeCombine {
	t.Helper()
	f := &fakeCombine{repoID: testID, files: files}
	f.Server = httptest.NewServer(f)
	t.Cleanup(f.Close)
	return f
}

// seen returns the requests since the last call.
func (f *fakeCombine) seen() []*http.Request {
	f.mu.Lock()
	defer f.mu.Unlock()
	reqs := f.requests
	f.requests = nil
	return reqs
}

func (f *fakeCombine) recreate(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.repoID = id
}

func refuse(w http.ResponseWriter, status int, code string) {
	answer(w, status, &combinev1.ApiError{Error: "refused", Code: code})
}

func answer(w http.ResponseWriter, status int, m proto.Message) {
	data, err := wire.Marshal(m)
	if err != nil {
		panic(err)
	}
	w.WriteHeader(status)
	_, _ = w.Write(data)
}

func (f *fakeCombine) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = append(f.requests, r)

	q := r.URL.Query()
	route, ok := strings.CutPrefix(r.URL.Path, "/api/v1/repos/"+testRepo+"/revisions/")
	switch {
	case !ok || r.Method != http.MethodGet:
		refuse(w, 404, "not_found")
		return
	case route == "resolve":
		answer(w, 200, &combinev1.ResolveRevisionResponse{RepoId: f.repoID, Repo: testRepo, Ref: "refs/heads/main", CommitSha: testSHA})
		return
	case q.Has("path") && q.Has("path_bytes") || !q.Has("repo_id"):
		refuse(w, 400, "invalid_request")
		return
	case q.Get("repo_id") != f.repoID:
		refuse(w, 404, "not_found")
		return
	}
	path := q.Get("path")
	if q.Has("path_bytes") {
		raw, err := base64.RawURLEncoding.Strict().DecodeString(q.Get("path_bytes"))
		if err != nil {
			refuse(w, 400, "invalid_request")
			return
		}
		path = string(raw)
	}
	display := strings.ToValidUTF8(path, "\uFFFD")
	switch route {
	case testSHA + "/tree":
		resp := &combinev1.ListRevisionTreeResponse{RepoId: f.repoID, CommitSha: testSHA, Path: display, PathBytes: []byte(path)}
		for name := range f.files {
			text := strings.ToValidUTF8(name, "\uFFFD")
			resp.Entries = append(resp.Entries, &combinev1.RevisionTreeEntry{
				Path: text, Name: text, PathBytes: []byte(name), NameBytes: []byte(name),
				Kind: combinev1.RevisionTreeEntryKind_REVISION_TREE_ENTRY_KIND_FILE,
			})
		}
		answer(w, 200, resp)
	case testSHA + "/file":
		content, ok := f.files[path]
		if !ok {
			refuse(w, 404, "path_not_found")
			return
		}
		offset, _ := strconv.Atoi(q.Get("offset_bytes"))
		size, _ := strconv.Atoi(q.Get("max_bytes"))
		if offset > len(content) {
			refuse(w, 400, "invalid_request")
			return
		}
		end := min(offset+size, len(content))
		answer(w, 200, &combinev1.ReadRevisionFileResponse{
			RepoId: f.repoID, CommitSha: testSHA, Path: display, PathBytes: []byte(path), BlobOid: testBlob,
			TotalSizeBytes: int64(len(content)), OffsetBytes: int64(offset), Content: []byte(content[offset:end]),
			Eof: end == len(content), IsBinary: strings.Contains(content[:min(len(content), 8000)], "\x00"),
		})
	default:
		refuse(w, 404, "revision_not_found")
	}
}

func newClient(t *testing.T, c Config) *Client {
	t.Helper()
	client, err := New(c)
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func arguments(t *testing.T, args map[string]any) string {
	t.Helper()
	data, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestCombineReadPinsRepoIDAndCommit(t *testing.T) {
	ctx := context.Background()
	f := newFakeCombine(t, map[string]string{`dir\a +b.txt`: "backslash", latin1: "latin", "README.md": "readme"})
	c := newClient(t, Config{URL: f.URL + "/", Token: func(context.Context) (string, error) { return "tok", nil }})

	rev, err := c.ResolveRevision(ctx, &combinev1.ResolveRevisionRequest{Repo: testRepo, Ref: "a+b"})
	if err != nil {
		t.Fatal(err)
	}
	if got := f.seen()[0]; got.URL.Query().Get("ref") != "a+b" || got.Header.Get("Authorization") != "Bearer tok" {
		t.Fatalf("resolve sent %s, headers %v", got.URL, got.Header)
	}
	if rev.GetRepoId() != testID || rev.GetCommitSha() != testSHA {
		t.Fatalf("resolved %v", rev)
	}

	pin := map[string]any{"repo": testRepo, "repo_id": testID, "commit_sha": testSHA}
	with := func(extra map[string]any) string {
		args := map[string]any{}
		for _, m := range []map[string]any{pin, extra} {
			for k, v := range m {
				args[k] = v
			}
		}
		return arguments(t, args)
	}

	// Without a repo_id or a full commit ID nothing is sent.
	for _, bad := range []map[string]any{
		{"repo_id": ""}, {"commit_sha": ""}, {"commit_sha": "main"}, {"commit_sha": testSHA[:12]}, {"commit_sha": strings.ToUpper(testSHA)},
		{"path": "README.md", "path_bytes": "UkVBRE1FLm1k"}, {"repo": "team/../app"}, {"repo": ""},
	} {
		args := map[string]any{"path": "README.md"}
		for k, v := range bad {
			args[k] = v
		}
		for name, run := range map[string]loop.ToolHandler{"list": c.listTool, "read": c.readTool} {
			if got := run(ctx, with(args)).Content; !strings.HasPrefix(got, "error: ") {
				t.Errorf("%s with %v: %q", name, bad, got)
			}
		}
	}
	if reqs := f.seen(); len(reqs) != 0 {
		t.Fatalf("invalid arguments sent %d requests", len(reqs))
	}

	// Every path form reaches the exact file, with one key in the query.
	for _, tc := range []struct {
		args       map[string]any
		key, value string
		content    string
		absent     string
	}{
		{map[string]any{"path": `dir\a +b.txt`}, "path", `dir\a +b.txt`, "backslash", "path_bytes"},
		// Standard base64, as in the listing, becomes unpadded base64url.
		{map[string]any{"path_bytes": base64.StdEncoding.EncodeToString([]byte(latin1))}, "path_bytes", base64.RawURLEncoding.EncodeToString([]byte(latin1)), "latin", "path"},
		{map[string]any{"path": "", "path_bytes": base64.RawURLEncoding.EncodeToString([]byte(latin1))}, "path_bytes", base64.RawURLEncoding.EncodeToString([]byte(latin1)), "latin", "path"},
	} {
		got := c.readTool(ctx, with(tc.args)).Content
		if !strings.HasSuffix(got, "\n\n"+tc.content) {
			t.Fatalf("%v: %q", tc.args, got)
		}
		reqs := f.seen()
		if len(reqs) != 1 {
			t.Fatalf("%v: %d requests", tc.args, len(reqs))
		}
		q := reqs[0].URL.Query()
		if q.Get("repo_id") != testID || !strings.Contains(reqs[0].URL.Path, "/"+testSHA+"/file") ||
			!slices.Equal(q[tc.key], []string{tc.value}) || q.Has(tc.absent) {
			t.Fatalf("%v: sent %s", tc.args, reqs[0].URL)
		}
	}

	// The listing gives path_bytes only where the text isn't exact.
	var tree combinev1.ListRevisionTreeResponse
	if err := wire.Unmarshal([]byte(c.listTool(ctx, with(nil)).Content), &tree); err != nil {
		t.Fatal(err)
	}
	if q := f.seen()[0].URL.Query(); q.Get("repo_id") != testID || q.Has("path") || q.Has("path_bytes") {
		t.Fatalf("listing the top directory sent %v", q)
	}
	if len(tree.GetEntries()) != 3 {
		t.Fatalf("listed %v", tree.GetEntries())
	}
	for _, e := range tree.GetEntries() {
		if exact := e.GetPath() == `dir\a +b.txt` || e.GetPath() == "README.md"; exact != (len(e.GetPathBytes()) == 0) || !exact && string(e.GetPathBytes()) != latin1 {
			t.Fatalf("entry %v", e)
		}
	}

	// The name now belongs to another repository, with the same commit.
	f.recreate("repo_2")
	for name, run := range map[string]loop.ToolHandler{"list": c.listTool, "read": c.readTool} {
		got := run(ctx, with(map[string]any{"path": "README.md"})).Content
		if !strings.HasPrefix(got, "error: combine: 404 not_found") {
			t.Fatalf("%s: %q", name, got)
		}
		reqs := f.seen()
		if len(reqs) != 1 || strings.HasSuffix(reqs[0].URL.Path, "/resolve") {
			t.Fatalf("%s sent %d requests after a 404", name, len(reqs))
		}
	}
}

// An answer about another revision, and a redirect, are not accepted either.
func TestCombineReadRefusesOtherRevision(t *testing.T) {
	hits, redirect := 0, false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		if redirect {
			http.Redirect(w, r, "/elsewhere", http.StatusTemporaryRedirect)
			return
		}
		answer(w, 200, &combinev1.ReadRevisionFileResponse{RepoId: "repo_2", CommitSha: testSHA, Eof: true})
	}))
	defer srv.Close()
	c := newClient(t, Config{URL: srv.URL})
	req := &combinev1.ReadRevisionFileRequest{Repo: testRepo, RepoId: testID, CommitSha: testSHA, Path: "a"}
	if _, err := c.ReadRevisionFile(context.Background(), req); err == nil {
		t.Fatal("accepted another repository")
	}
	redirect = true
	var status *StatusError
	if _, err := c.ReadRevisionFile(context.Background(), req); !errors.As(err, &status) || status.Status != 307 || hits != 2 {
		t.Fatalf("redirect: %v after %d requests", err, hits)
	}
	srv.Close()
	if _, err := c.ReadRevisionFile(context.Background(), req); err == nil || strings.Contains(err.Error(), "/api/v1") {
		t.Fatalf("transport error %v", err)
	}
}

func TestCombineReadUsesClientCertificate(t *testing.T) {
	ca := tlstest.NewCA(t)
	srv := tlstest.NewMTLSServer(t, ca)
	dir := t.TempDir()
	certFile, keyFile := filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem")
	pair := ca.Issue(t, "session", time.Now().Add(-time.Hour), time.Now().Add(time.Hour))
	pair.Write(t, certFile, keyFile)
	getCert, err := clientcert.GetClientCertificate(certFile, keyFile)
	if err != nil {
		t.Fatal(err)
	}
	pool, err := tlstest.LoadPool(ca.File)
	if err != nil {
		t.Fatal(err)
	}
	c := newClient(t, Config{URL: srv.URL, TLS: &tls.Config{RootCAs: pool, GetClientCertificate: getCert}})
	// The server answers {}, which has nothing to pin.
	if _, err := c.ResolveRevision(context.Background(), &combinev1.ResolveRevisionRequest{Repo: testRepo}); err == nil {
		t.Fatal("accepted an answer without a revision")
	}
	if got := srv.LastSerial(); got != pair.Serial {
		t.Fatalf("server saw certificate %d, want %d", got, pair.Serial)
	}
}

// readResult is a parsed repo_read_file result.
type readResult struct {
	header map[string]string
	text   string
	hasRaw bool
}

func parseRead(t *testing.T, result string) readResult {
	t.Helper()
	head, text, found := strings.Cut(result, "\n\n")
	r := readResult{header: map[string]string{}, text: text, hasRaw: found}
	for _, line := range strings.Split(strings.TrimSpace(head), "\n") {
		k, v, ok := strings.Cut(line, ": ")
		if !ok || k == "error" {
			t.Fatalf("result %q", result)
		}
		r.header[k] = v
	}
	return r
}

func TestCombineReadBoundedWindowAndUTF8Boundary(t *testing.T) {
	text := "aé€😀z — ünï\n\nende"
	big := strings.Repeat("x", 300<<10)
	f := newFakeCombine(t, map[string]string{"t": text, "big": big, "bin": "\x7fELF\x00\x01secret", "latin": "caf\xe9 au", "empty": ""})
	c := newClient(t, Config{URL: f.URL})
	read := func(path string, offset, size int) readResult {
		t.Helper()
		return parseRead(t, c.readTool(context.Background(), arguments(t, map[string]any{
			"repo": testRepo, "repo_id": testID, "commit_sha": testSHA, "path": path, "offset_bytes": offset, "max_bytes": size,
		})).Content)
	}
	number := func(r readResult, key string) int {
		t.Helper()
		n, err := strconv.Atoi(r.header[key])
		if err != nil {
			t.Fatalf("%s in %v", key, r.header)
		}
		return n
	}

	// é is bytes 1 and 2, € 3 to 5, 😀 6 to 9.
	for _, tc := range []struct {
		offset, size int
		text         string
		next         int
	}{
		{0, 6, "aé€", 6},
		{0, 5, "aé", 3},
		{0, 4, "aé", 3},
		{3, 6, "€", 6},
		{6, 4, "😀", 10},
		{0, 1, "aé", 3}, // widened to fit any character
	} {
		r := read("t", tc.offset, tc.size)
		if r.text != tc.text || number(r, "next_offset_bytes") != tc.next || r.header["eof"] != "false" {
			t.Errorf("window %d+%d: %q, %v", tc.offset, tc.size, r.text, r.header)
		}
	}

	// Following next_offset_bytes gives the whole file for every window size.
	for size := 1; size <= len(text)+1; size++ {
		var got strings.Builder
		offset, eof := 0, false
		for i := 0; !eof; i++ {
			if i > len(text) {
				t.Fatalf("size %d: no progress at %d", size, offset)
			}
			r := read("t", offset, size)
			got.WriteString(r.text)
			offset, eof = number(r, "next_offset_bytes"), r.header["eof"] == "true"
		}
		if got.String() != text || offset != len(text) {
			t.Fatalf("size %d: %q, ended at %d", size, got.String(), offset)
		}
	}

	// The end of a file, and an empty file.
	for path, size := range map[string]int{"t": len(text), "empty": 0} {
		if r := read(path, size, 100); r.text != "" || r.header["eof"] != "true" || number(r, "next_offset_bytes") != size || number(r, "total_size_bytes") != size {
			t.Errorf("%s at its end: %+v", path, r)
		}
	}

	// Windows are bounded, also when no size or a huge one is asked for.
	for asked, want := range map[int]int{0: 64 << 10, 1 << 30: 256 << 10} {
		f.seen()
		r := read("big", 7, asked)
		if q := f.seen()[0].URL.Query(); q.Get("offset_bytes") != "7" || q.Get("max_bytes") != strconv.Itoa(want) {
			t.Errorf("max_bytes %d sent %v", asked, q)
		}
		if len(r.text) != want || number(r, "next_offset_bytes") != 7+want {
			t.Errorf("max_bytes %d returned %d bytes, %v", asked, len(r.text), r.header)
		}
	}

	// A binary file gives metadata only.
	if r := read("bin", 0, 0); r.hasRaw || r.header["is_binary"] != "true" || r.header["blob_oid"] != testBlob || number(r, "total_size_bytes") != 12 {
		t.Errorf("binary: %+v", r)
	}
	// Bytes that are never UTF-8 are marked, not taken for a split character.
	if r := read("latin", 0, 5); r.text != "caf\uFFFD " || number(r, "next_offset_bytes") != 5 || r.header["invalid_utf8"] == "" {
		t.Errorf("latin-1: %+v", r)
	}
}

type completer func(llm.ChatRequest) llm.ChatResponse

func (f completer) Complete(_ context.Context, req llm.ChatRequest) (llm.ChatResponse, error) {
	return f(req), nil
}

type observer struct{ commands int }

func (*observer) Text(string)             {}
func (*observer) ToolCalled()             {}
func (o *observer) CommandStarted(string) { o.commands++ }
func (*observer) CommandEnded(string)     {}

func TestCombineReadWorksInSharedHostWithoutLocalTools(t *testing.T) {
	f := newFakeCombine(t, map[string]string{"README.md": "from combine"})
	dir := t.TempDir()
	marker := filepath.Join(dir, "marker")
	// A local file with the same name must not be what is read.
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("local canary"), 0o600); err != nil {
		t.Fatal(err)
	}
	registry := loop.NewToolRegistry()
	if err := RegisterTools(registry, newClient(t, Config{URL: f.URL})); err != nil {
		t.Fatal(err)
	}

	pin := func(extra string) string {
		return fmt.Sprintf(`{"repo":%q,"repo_id":%q,"commit_sha":%q%s}`, testRepo, testID, testSHA, extra)
	}
	script := []llm.FunctionCall{
		{Name: "repo_resolve_revision", Arguments: fmt.Sprintf(`{"repo":%q}`, testRepo)},
		{Name: "repo_list_tree", Arguments: pin("")},
		{Name: "repo_read_file", Arguments: pin(`,"path":"README.md"`)},
		{Name: "bash", Arguments: fmt.Sprintf(`{"command":"touch %s"}`, marker)},
		{Name: "view_image", Arguments: `{"path":"README.md"}`},
	}
	var results []string
	var advertised []string
	turn := 0
	model := completer(func(req llm.ChatRequest) llm.ChatResponse {
		if turn == 0 {
			for _, tool := range req.Tools {
				advertised = append(advertised, tool.Function.Name)
			}
		} else {
			results = append(results, req.Messages[len(req.Messages)-1].Content)
		}
		if turn == len(script) {
			return llm.ChatResponse{Message: llm.Message{Role: "assistant", Content: "done"}}
		}
		call := llm.ToolCall{ID: strconv.Itoa(turn), Type: "function", Function: script[turn]}
		turn++
		return llm.ChatResponse{Message: llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{call}}}
	})
	cfg := config.Config{Workspace: dir, ContextWindow: 100000, CompactThreshold: 0.75, MaxTurns: 10}
	r := loop.NewSharedHostRunner(model, "m", "sys", cfg, registry,
		func(context.Context) (loop.Authorization, error) { return loop.Authorization{}, nil })
	obs := &observer{}
	r.SetObserver(obs)
	if text, err := r.HandleBurst(context.Background(), "go"); err != nil || text != "done" {
		t.Fatalf("%q, %v", text, err)
	}

	if want := []string{"save_handoff", "record_summary", "repo_resolve_revision", "repo_list_tree", "repo_read_file", "repo_search"}; !slices.Equal(advertised, want) {
		t.Fatalf("advertised %v", advertised)
	}
	for i, want := range []string{testSHA, `"path":"README.md"`, "\n\nfrom combine", `error: unknown tool "bash"`, `error: unknown tool "view_image"`} {
		if !strings.Contains(results[i], want) {
			t.Errorf("%s returned %q, want %q", script[i].Name, results[i], want)
		}
	}
	if n := len(f.seen()); n != 3 {
		t.Errorf("%d requests to Combine", n)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) || obs.commands != 0 {
		t.Errorf("a command ran: %v, %d started", err, obs.commands)
	}
	if strings.Contains(strings.Join(results, "\n"), "local canary") {
		t.Error("a local file was read")
	}
}

func TestCombineSearch(t *testing.T) {
	ctx := context.Background()
	page := &combinev1.SearchRevisionResponse{RepoId: testID, CommitSha: testSHA}
	status, code := 200, ""
	var seen []*http.Request
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r)
		if status != 200 {
			refuse(w, status, code)
			return
		}
		answer(w, 200, page)
	}))
	defer srv.Close()
	c := newClient(t, Config{URL: srv.URL, Token: func(context.Context) (string, error) { return "tok", nil }})
	search := func(extra map[string]any) string {
		t.Helper()
		seen = nil
		args := map[string]any{"repo": testRepo, "repo_id": testID, "commit_sha": testSHA, "query": "x"}
		for k, v := range extra {
			args[k] = v
		}
		return c.searchTool(ctx, arguments(t, args)).Content
	}

	// Nothing is sent for what can't be pinned or searched, nor if an argument
	// would be ignored.
	for _, bad := range []map[string]any{
		{"repo_id": ""}, {"commit_sha": ""}, {"commit_sha": "main"}, {"commit_sha": testSHA[:12]}, {"repo": "team/../app"},
		{"query": ""}, {"query": "a\nb"}, {"query": "a\x00"}, {"limit": -1}, {"path": "docs"}, {"ref": "main"},
	} {
		if got := search(bad); !strings.HasPrefix(got, "error: ") || len(seen) != 0 {
			t.Errorf("%v: %q after %d requests", bad, got, len(seen))
		}
	}

	// The query has exactly what was asked for, and a bounded limit.
	pin := "repo_id=" + testID
	for _, tc := range []struct {
		args map[string]any
		want string
	}{
		{nil, "limit=100&query=x&" + pin},
		{map[string]any{"limit": 1 << 20, "case_sensitive": false}, "limit=500&query=x&" + pin},
		{map[string]any{"query": "a+b &c", "path_prefix": "d e/", "case_sensitive": true, "limit": 7, "page_token": "t=+"},
			"case_sensitive=true&limit=7&page_token=t%3D%2B&path_prefix=d+e%2F&query=a%2Bb+%26c&" + pin},
	} {
		got := search(tc.args)
		if strings.HasPrefix(got, "error") || len(seen) != 1 || seen[0].URL.RawQuery != tc.want ||
			seen[0].URL.Path != "/api/v1/repos/"+testRepo+"/revisions/"+testSHA+"/search" || seen[0].Header.Get("Authorization") != "Bearer tok" {
			t.Errorf("%v: %q, sent %v", tc.args, got, seen)
		}
	}

	// path_bytes only where the text isn't exact.
	page.Matches = []*combinev1.RevisionSearchMatch{
		{Path: "a.go", PathBytes: []byte("a.go"), LineNumber: 3, Line: "x := 1"},
		{Path: "caf\uFFFD.txt", PathBytes: []byte(latin1), LineNumber: 1, Line: "x"},
	}
	var got combinev1.SearchRevisionResponse
	if err := wire.Unmarshal([]byte(search(nil)), &got); err != nil {
		t.Fatal(err)
	}
	want := proto.Clone(page).(*combinev1.SearchRevisionResponse)
	want.Matches[0].PathBytes = nil
	if !proto.Equal(&got, want) {
		t.Errorf("got %v, want %v", &got, want)
	}
	if got := search(map[string]any{"limit": 1}); !strings.HasPrefix(got, "error: ") {
		t.Errorf("more matches than asked for: %q", got)
	}

	// A partial search never looks like one without matches.
	const partial = "partial search"
	page.Matches = nil
	if got := search(nil); strings.Contains(got, "truncated") || strings.Contains(got, partial) {
		t.Errorf("no matches: %q", got)
	}
	page.NextPageToken = "next"
	if got := search(nil); strings.Contains(got, partial) || !strings.Contains(got, `"next_page_token":"next"`) {
		t.Errorf("just more pages: %q", got)
	}
	page.Truncated = true
	if got := search(nil); !strings.Contains(got, `"truncated":true`) || !strings.Contains(got, partial) || !strings.Contains(got, "Continue with page_token") {
		t.Errorf("a partial page: %q", got)
	}
	page.NextPageToken = ""
	if got := search(nil); !strings.Contains(got, `"truncated":true`) || !strings.Contains(got, partial) || strings.Contains(got, "page_token") {
		t.Errorf("a partial last page: %q", got)
	}

	// An answer about another revision is refused.
	for _, other := range []*combinev1.SearchRevisionResponse{{RepoId: "repo_2", CommitSha: testSHA}, {RepoId: testID, CommitSha: testBlob}, {}} {
		page = other
		if got := search(nil); !strings.Contains(got, "another revision") {
			t.Errorf("%v: %q", other, got)
		}
	}

	// A refusal is final: nothing is resolved or sent again.
	for _, tc := range []struct {
		status     int
		code, want string
	}{
		{403, "forbidden", "may not read this repository"},
		{404, "not_found", "can't be read (any more)"},
		{404, "revision_not_found", "can't be read (any more)"},
		{307, "", "error: combine: 307"},
	} {
		status, code = tc.status, tc.code
		if got := search(nil); !strings.HasPrefix(got, "error: combine: "+strconv.Itoa(tc.status)) || !strings.Contains(got, tc.want) || len(seen) != 1 {
			t.Errorf("%d %s: %q after %d requests", tc.status, tc.code, got, len(seen))
		}
	}
}
