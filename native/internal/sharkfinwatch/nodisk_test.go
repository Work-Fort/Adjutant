// SPDX-License-Identifier: Apache-2.0

package sharkfinwatch

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	combinev1 "github.com/Work-Fort/Proto/gen/go/workfort/combine/v1"
	nexusv1 "github.com/Work-Fort/Proto/gen/go/workfort/nexus/v1"
	"github.com/Work-Fort/Proto/wire"

	"github.com/Work-Fort/Adjutant/native/internal/combineread"
	"github.com/Work-Fort/Adjutant/native/internal/computesubmit"
	"github.com/Work-Fort/Adjutant/native/internal/hold"
	"github.com/Work-Fort/Adjutant/native/internal/llm"
	"github.com/Work-Fort/Adjutant/native/internal/loop"
	"github.com/Work-Fort/Adjutant/native/internal/sharedhost"
)

// snapshot describes everything below root. A directory's modification time
// also tells of a file that was created and removed again.
func snapshot(t *testing.T, root string) map[string]string {
	t.Helper()
	got := map[string]string{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		got[path] = fmt.Sprintf("%s, %d bytes, changed %s", info.Mode(), info.Size(), info.ModTime().Format(time.RFC3339Nano))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// readOnlyHost leaves the process no directory to write to: the home, state,
// config, cache, temporary and working directories are all read-only. At the
// end of the test nothing in them may have changed. The result is the working
// directory, which holds the file shot.png.
func readOnlyHost(t *testing.T) (workspace string) {
	t.Helper()
	root := t.TempDir() // before TMPDIR changes
	home, workspace := filepath.Join(root, "home"), filepath.Join(root, "workspace")
	for _, dir := range []string{home, workspace} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(workspace, "shot.png"), []byte("\x89PNG\r\n\x1a\nLOCAL-FILE-CANARY"), 0o400); err != nil {
		t.Fatal(err)
	}
	t.Chdir(workspace)
	for _, name := range []string{"HOME", "TMPDIR", "XDG_STATE_HOME", "XDG_CACHE_HOME", "XDG_CONFIG_HOME", "ADJUTANT_STATE_DIR"} {
		t.Setenv(name, home)
	}
	for _, dir := range []string{home, workspace} {
		if err := os.Chmod(dir, 0o555); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(dir, 0o700) }) // so that it can be removed
	}
	// Root may write anywhere, which then only shows in the snapshot.
	if os.Geteuid() != 0 {
		if f, err := os.CreateTemp("", "probe"); err == nil {
			t.Fatalf("%s can be written to", f.Name())
		}
		if err := sharedhost.NewFileCursorStore("cursor").Save(t.Context(), key, 1); err == nil {
			t.Fatal("a File store works in the working directory")
		}
	}
	before := snapshot(t, root)
	t.Cleanup(func() {
		if after := snapshot(t, root); !maps.Equal(before, after) {
			t.Errorf("the local disk was written to:\nbefore %v\nafter  %v", before, after)
		}
	})
	return workspace
}

// A shared host as it runs in the Cloud needs no local disk at all: messages,
// tools, pause, eviction, wake and revocation work where nothing can be
// written. Do not weaken this test to make a change pass; state belongs in the
// injected stores.
func TestCloudModeZeroHostDisk(t *testing.T) {
	const (
		sha    = "0123456789abcdef0123456789abcdef01234567"
		pin    = `"repo":"team/app","repo_id":"repo_1","commit_sha":"` + sha + `"`
		secret = "hello from combine"
	)
	commandTrap(t)
	workspace := readOnlyHost(t)

	var mu sync.Mutex // guards what the servers, the model and the log share
	var logs []string
	logf := func(format string, args ...any) {
		t.Logf(format, args...)
		mu.Lock()
		defer mu.Unlock()
		logs = append(logs, fmt.Sprintf(format, args...))
	}

	// Without a Store, so its state is in memory only.
	gate := hold.New(hold.Options{Logf: logf})
	setPause := func(p hold.HivePause) {
		if rep := gate.SetHivePause(context.Background(), p); len(rep.Failed) > 0 {
			t.Errorf("pause %+v: %v", p, rep.Failed)
		}
	}

	var host *sharedhost.Host
	var routes []string
	revoke, revoked := false, false // at the next file read; until the next refresh
	combine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		route := strings.TrimPrefix(r.URL.Path, "/api/v1/repos/team/app/revisions/")
		mu.Lock()
		routes = append(routes, route)
		revokeNow := revoke && route == sha+"/file"
		if revokeNow {
			revoke, revoked = false, true
		}
		mu.Unlock()
		if revokeNow {
			host.InvalidateAuthorization(key) // Hive pushes the revocation
		}
		switch route {
		case "resolve":
			answer(t, w, 200, &combinev1.ResolveRevisionResponse{RepoId: "repo_1", Repo: "team/app", CommitSha: sha})
		case sha + "/tree":
			answer(t, w, 200, &combinev1.ListRevisionTreeResponse{RepoId: "repo_1", CommitSha: sha, Entries: []*combinev1.RevisionTreeEntry{
				{Path: "README.md", PathBytes: []byte("README.md"), Kind: combinev1.RevisionTreeEntryKind_REVISION_TREE_ENTRY_KIND_FILE},
			}})
		case sha + "/file":
			answer(t, w, 200, &combinev1.ReadRevisionFileResponse{RepoId: "repo_1", CommitSha: sha, Path: "README.md", Content: []byte(secret), TotalSizeBytes: int64(len(secret)), Eof: true})
		default:
			answer(t, w, 404, &combinev1.ApiError{Code: "not_found"})
		}
	}))
	defer combine.Close()
	var jobs []*nexusv1.SubmitJobRequest
	cloud := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		job := &nexusv1.SubmitJobRequest{}
		if err := wire.Unmarshal(data, job); err != nil {
			t.Error(err)
		}
		mu.Lock()
		jobs = append(jobs, job)
		mu.Unlock()
		// Hive pauses all agents while the turn runs, which may finish.
		setPause(hold.HivePause{Paused: true, Mode: hold.PauseAfterTurn, Revision: 1})
		answer(t, w, http.StatusCreated, &nexusv1.Job{Id: job.GetId(), State: "pending"})
	}))
	defer cloud.Close()

	call := func(id, name, args string) llm.ToolCall {
		return llm.ToolCall{ID: id, Type: "function", Function: llm.FunctionCall{Name: name, Arguments: args}}
	}
	readFile := call("3", "repo_read_file", `{`+pin+`,"path":"README.md"}`)
	compute := call("6", "run_compute", `{"profile":"test","target":{"repo":"team/app","ref":"`+sha+`"}}`)
	work := []llm.ToolCall{
		call("1", "repo_resolve_revision", `{"repo":"team/app"}`),
		call("2", "repo_list_tree", `{`+pin+`}`),
		readFile,
		call("4", "bash", `{"command":"touch marker"}`),
		call("5", "view_image", `{"path":"`+filepath.Join(workspace, "shot.png")+`"}`),
		compute,
	}

	pending, handoffs, cursors := sharedhost.NewMemPendingStore(), sharedhost.NewMemHandoffStore(), sharedhost.NewMemCursorStore()
	var results []llm.Message      // of work
	var turns [][]llm.Message      // the request that began each turn
	var notes []string             // the stored note at that time
	var advertised map[string]bool // tools
	summaries := 0
	model := completer(func(req llm.ChatRequest) llm.ChatResponse {
		mu.Lock()
		defer mu.Unlock()
		last := req.Messages[len(req.Messages)-1]
		switch {
		case strings.Contains(last.Content, "record_summary"):
			summaries++
			return reply(fmt.Sprintf("handoff note %d", summaries))
		case last.Role == "tool":
			results = slices.Clone(req.Messages[max(0, len(req.Messages)-len(work)):])
			return reply("done")
		}
		turns = append(turns, slices.Clone(req.Messages))
		note, _, _ := handoffs.Load(context.Background(), key)
		notes = append(notes, note)
		advertised = map[string]bool{}
		for _, tool := range req.Tools {
			advertised[tool.Function.Name] = true
		}
		switch len(turns) {
		case 1:
			return reply("", work...)
		case 4:
			return reply("", readFile, compute)
		}
		return reply("done")
	})

	watcher, err := New(Options{Cursors: cursors, RetryDelay: 5 * time.Millisecond, MaxRetryDelay: 20 * time.Millisecond, Logf: logf})
	if err != nil {
		t.Fatal(err)
	}
	defer watcher.Close()
	wakes := 0
	host, err = sharedhost.NewHost(sharedhost.Options{
		Pending: pending, Handoffs: handoffs, WatcherStats: watcher.Stats, Logf: logf,
		RetryDelay: 5 * time.Millisecond, MaxRetryDelay: 20 * time.Millisecond,
		Gate: func(sharedhost.SessionKey) *hold.Gate { return gate },
		NewSession: func(context.Context, sharedhost.SessionKey) (sharedhost.Session, error) {
			mu.Lock()
			wakes++
			mu.Unlock()
			registry := loop.NewToolRegistry()
			reader, err := combineread.New(combineread.Config{URL: combine.URL})
			if err != nil {
				return sharedhost.Session{}, err
			}
			submitter, err := computesubmit.NewHostedSubmitter(computesubmit.Config{URL: cloud.URL + "/submit"})
			if err != nil {
				return sharedhost.Session{}, err
			}
			if err := combineread.RegisterTools(registry, reader); err != nil {
				return sharedhost.Session{}, err
			}
			if err := computesubmit.RegisterTool(registry, submitter); err != nil {
				return sharedhost.Session{}, err
			}
			cfg := sessionConfig
			cfg.Workspace = workspace
			return sharedhost.Session{
				Client: model, Model: "m", SystemPrompt: "sys", Config: cfg, Tools: registry,
				Authorize: func(context.Context) (loop.Authorization, error) {
					mu.Lock()
					defer mu.Unlock()
					if revoked {
						revoked = false
						return loop.Authorization{SystemPrompt: "new sys", Revoked: true}, nil
					}
					return loop.Authorization{}, nil
				},
				SleepAfter: 30 * time.Millisecond,
			}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer host.Close(context.Background())
	sharkfin := newFakeSharkfin(t)
	if err := watcher.Watch(t.Context(), host, Subscription{Key: key, URL: sharkfin.URL}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "subscribed", func() bool { return sharkfin.open() == 1 && host.Stats().WatcherConnections == 1 })
	pendingIDs := func() (ids []string) {
		events, err := pending.List(t.Context(), key)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range events {
			ids = append(ids, e.ID)
		}
		return ids
	}
	evicted := func(n int64) {
		t.Helper()
		eventually(t, fmt.Sprintf("eviction %d", n), func() bool {
			stats := host.Stats()
			return stats.EvictedTotal == n && stats.ActiveSessions == 0
		})
		if ids := pendingIDs(); len(ids) != 0 {
			t.Fatalf("pending after eviction %d: %v", n, ids)
		}
		wantCursor(t, cursors, sharkfinLast(sharkfin))
	}
	// turn returns the messages that began turn n, as one text, and the note
	// stored at that time.
	turn := func(n int) (text, note string) {
		t.Helper()
		mu.Lock()
		defer mu.Unlock()
		if len(turns) != n {
			t.Fatalf("%d turns, want %d", len(turns), n)
		}
		for _, m := range turns[n-1] {
			text += m.Role + ": " + m.Content + "\n"
		}
		return text, notes[n-1]
	}

	// The tools, and a pause that lets the turn finish.
	sharkfin.post(t, 1, "please test the app")
	eventually(t, "the turn is over and its event committed", func() bool {
		mu.Lock()
		done := len(results) > 0
		mu.Unlock()
		return done && len(pendingIDs()) == 0
	})
	sharkfin.post(t, 2, "are you there?")
	eventually(t, "the event is stored", func() bool { return len(pendingIDs()) == 1 })
	time.Sleep(100 * time.Millisecond) // well over SleepAfter
	if stats := host.Stats(); stats.ActiveSessions != 1 || stats.EvictedTotal != 0 {
		t.Fatalf("stats in the pause: %+v", stats)
	}
	if text, _ := turn(1); !strings.Contains(text, "please test the app") {
		t.Fatalf("turn 1 began with %q", text)
	}
	mu.Lock()
	if advertised["bash"] || advertised["view_image"] || !advertised["repo_read_file"] || !advertised["run_compute"] {
		t.Errorf("advertised tools: %v", advertised)
	}
	if len(results) != len(work) {
		t.Fatalf("%d results, want %d", len(results), len(work))
	}
	for i, want := range []string{sha, "README.md", secret, `error: unknown tool "bash"`, `error: unknown tool "view_image"`, "status: pending"} {
		if got := results[i]; !strings.Contains(got.Content, want) || strings.Contains(got.Content, "CANARY") || len(got.Images) != 0 {
			t.Errorf("result of %s: %+v, want %q", work[i].Function.Name, got, want)
		}
	}
	if want := []string{"resolve", sha + "/tree", sha + "/file"}; !slices.Equal(routes, want) {
		t.Errorf("Combine got %v, want %v", routes, want)
	}
	if len(jobs) != 1 || jobs[0].GetBuild().GetProfile() != "test" || jobs[0].GetBuild().GetRef() != sha {
		t.Errorf("jobs %v", jobs)
	}
	mu.Unlock()

	// The resume, then the eviction with a handoff note.
	setPause(hold.HivePause{Revision: 2})
	evicted(1)
	if text, _ := turn(2); !strings.Contains(text, "are you there?") {
		t.Fatalf("turn 2 began with %q", text)
	}
	if note, _, _ := handoffs.Load(t.Context(), key); note != "handoff note 1" {
		t.Fatalf("handoff note %q", note)
	}

	// The next message wakes a new session, which gets the note.
	sharkfin.post(t, 3, "go on")
	evicted(2)
	if text, _ := turn(3); !strings.Contains(text, "handoff note 1") || !strings.Contains(text, "go on") || strings.Contains(text, secret) {
		t.Fatalf("turn 3 began with %q", text)
	}

	// A revocation in the turn stops it before its next tool. The stored note
	// and the history are gone when the message is tried again.
	mu.Lock()
	revoke = true
	mu.Unlock()
	sharkfin.post(t, 4, "read it again")
	evicted(3)
	text, note := turn(5)
	if note != "" {
		t.Errorf("the note survived the revocation: %q", note)
	}
	if !strings.Contains(text, "system: new sys") || !strings.Contains(text, "read it again") ||
		strings.Contains(text, "handoff note") || strings.Contains(text, secret) {
		t.Errorf("turn 5 began with %q", text)
	}

	watcher.Close()
	if err := host.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if began := turns[3][len(turns[3])-1].Content; !strings.Contains(began, "handoff note 2") {
		t.Errorf("turn 4 began with %q", began)
	}
	if len(jobs) != 1 {
		t.Errorf("%d jobs: a tool ran after the revocation", len(jobs))
	}
	if wakes != 3 {
		t.Errorf("%d wakes, want 3", wakes)
	}
	// A failed write that was only logged counts, too.
	for _, line := range logs {
		if strings.Contains(line, "permission denied") || strings.Contains(line, "read-only file system") {
			t.Errorf("something tried to write: %s", line)
		}
	}
}

// sharkfinLast is the ID of the last message posted to f.
func sharkfinLast(f *fakeSharkfin) (last int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for id := range f.messages {
		last = max(last, id)
	}
	return last
}
