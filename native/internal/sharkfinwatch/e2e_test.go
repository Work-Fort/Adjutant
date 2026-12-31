// SPDX-License-Identifier: Apache-2.0

package sharkfinwatch

import (
	"context"
	"io"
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
	"google.golang.org/protobuf/proto"

	"github.com/Work-Fort/Adjutant/native/internal/combineread"
	"github.com/Work-Fort/Adjutant/native/internal/computesubmit"
	"github.com/Work-Fort/Adjutant/native/internal/llm"
	"github.com/Work-Fort/Adjutant/native/internal/loop"
	"github.com/Work-Fort/Adjutant/native/internal/sharedhost"
)

func answer(t *testing.T, w http.ResponseWriter, status int, m proto.Message) {
	data, err := wire.Marshal(m)
	if err != nil {
		t.Error(err)
	}
	w.WriteHeader(status)
	_, _ = w.Write(data)
}

// The whole stack of a shared host in one process: a message over the direct
// WebSocket wakes the agent, which uses the typed tools and sleeps again.
func TestSharedHostEndToEndZeroSubprocessWatchCombineComputeAndEvict(t *testing.T) {
	const (
		sha   = "0123456789abcdef0123456789abcdef01234567"
		pin   = `"repo":"team/app","repo_id":"repo_1","commit_sha":"` + sha + `"`
		local = "LOCAL-FILE-CANARY"
	)
	commandTrap(t)
	dir := t.TempDir()
	image, marker := filepath.Join(dir, "shot.png"), filepath.Join(dir, "marker")
	if err := os.WriteFile(image, []byte("\x89PNG\r\n\x1a\n"+local), 0o600); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var routes []string
	var jobs []*nexusv1.SubmitJobRequest
	var host *sharedhost.Host
	authorizedAfterPush := 0
	combine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		route := strings.TrimPrefix(r.URL.Path, "/api/v1/repos/team/app/revisions/")
		mu.Lock()
		routes = append(routes, route)
		mu.Unlock()
		switch route {
		case "resolve":
			answer(t, w, 200, &combinev1.ResolveRevisionResponse{RepoId: "repo_1", Repo: "team/app", CommitSha: sha})
		case sha + "/tree":
			// Hive pushes an invalidation while the turn runs.
			host.InvalidateAuthorization(key)
			answer(t, w, 200, &combinev1.ListRevisionTreeResponse{RepoId: "repo_1", CommitSha: sha, Entries: []*combinev1.RevisionTreeEntry{
				{Path: "README.md", PathBytes: []byte("README.md"), Kind: combinev1.RevisionTreeEntryKind_REVISION_TREE_ENTRY_KIND_FILE},
			}})
		case sha + "/file":
			answer(t, w, 200, &combinev1.ReadRevisionFileResponse{RepoId: "repo_1", CommitSha: sha, Path: "README.md", Content: []byte("hello from combine"), TotalSizeBytes: 18, Eof: true})
		default:
			answer(t, w, 404, &combinev1.ApiError{Code: "not_found"})
		}
	}))
	defer combine.Close()
	cloud := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		job := &nexusv1.SubmitJobRequest{}
		if err := wire.Unmarshal(data, job); err != nil {
			t.Error(err)
		}
		mu.Lock()
		jobs = append(jobs, job)
		mu.Unlock()
		answer(t, w, http.StatusCreated, &nexusv1.Job{Id: job.GetId(), State: "pending"})
	}))
	defer cloud.Close()

	call := func(id, name, args string) llm.ToolCall {
		return llm.ToolCall{ID: id, Type: "function", Function: llm.FunctionCall{Name: name, Arguments: args}}
	}
	calls := []llm.ToolCall{
		call("1", "repo_resolve_revision", `{"repo":"team/app"}`),
		call("2", "repo_list_tree", `{`+pin+`}`),
		call("3", "repo_read_file", `{`+pin+`,"path":"README.md"}`),
		call("4", "bash", `{"command":"touch `+marker+`"}`),
		call("5", "view_image", `{"path":"`+image+`"}`),
		call("6", "run_compute", `{"profile":"test","target":{"repo":"team/app","ref":"`+sha+`"}}`),
	}
	var prompt string
	var advertised []string
	var results []llm.Message
	model := completer(func(req llm.ChatRequest) llm.ChatResponse {
		mu.Lock()
		defer mu.Unlock()
		last := req.Messages[len(req.Messages)-1]
		switch {
		case strings.Contains(last.Content, "record_summary"):
			return reply("handoff note")
		case last.Role == "tool":
			results = slices.Clone(req.Messages[len(req.Messages)-len(calls):])
			return reply("done")
		}
		prompt = last.Content
		for _, tool := range req.Tools {
			advertised = append(advertised, tool.Function.Name)
		}
		return reply("", calls...)
	})

	pending := sharedhost.NewFilePendingStore(filepath.Join(dir, "pending"))
	handoffs := sharedhost.NewFileHandoffStore(filepath.Join(dir, "handoff"))
	sharkfin := newFakeSharkfin(t)
	watcher := newWatcher(t, sharedhost.NewFileCursorStore(filepath.Join(dir, "cursor")))
	var err error
	host, err = sharedhost.NewHost(sharedhost.Options{
		Pending: pending, Handoffs: handoffs, WatcherStats: watcher.Stats, Logf: t.Logf,
		NewSession: func(context.Context, sharedhost.SessionKey) (sharedhost.Session, error) {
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
			cfg.Workspace = dir
			return sharedhost.Session{
				Client: model, Model: "m", SystemPrompt: "sys", Config: cfg, Tools: registry,
				Authorize: func(context.Context) (loop.Authorization, error) {
					mu.Lock()
					defer mu.Unlock()
					if len(routes) == 2 { // before the tool after the push
						authorizedAfterPush++
					}
					return loop.Authorization{}, nil
				},
				SleepAfter: 50 * time.Millisecond,
			}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer host.Close(context.Background())
	if err := watcher.Watch(t.Context(), host, Subscription{Key: key, URL: sharkfin.URL}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "subscribed", func() bool { return sharkfin.open() == 1 && host.Stats().WatcherConnections == 1 })
	if got, want := host.Stats(), (sharedhost.HostStats{WatcherConnections: 1}); got != want {
		t.Fatalf("stats before the message: %+v, want %+v", got, want)
	}

	sharkfin.post(t, 1, "please test the app")
	eventually(t, "the agent worked and was evicted", func() bool { return host.Stats().EvictedTotal == 1 })
	if got, want := host.Stats(), (sharedhost.HostStats{EvictedTotal: 1, WatcherConnections: 1}); got != want {
		t.Fatalf("stats after the eviction: %+v, want %+v", got, want)
	}
	if events, err := pending.List(t.Context(), key); err != nil || len(events) != 0 {
		t.Fatalf("pending: %v, %v", events, err)
	}
	if note, _, err := handoffs.Load(t.Context(), key); err != nil || note != "handoff note" {
		t.Fatalf("handoff note %q, %v", note, err)
	}

	mu.Lock()
	defer mu.Unlock()
	if prompt != "[#dev#101] kim (user): please test the app" {
		t.Fatalf("prompt %q", prompt)
	}
	if slices.Contains(advertised, "bash") || slices.Contains(advertised, "view_image") {
		t.Fatalf("local tools were advertised: %v", advertised)
	}
	if len(results) != len(calls) {
		t.Fatalf("%d results", len(results))
	}
	for i, want := range []string{sha, "README.md", "hello from combine", `error: unknown tool "bash"`, `error: unknown tool "view_image"`, "status: pending"} {
		if got := results[i]; !strings.Contains(got.Content, want) || strings.Contains(got.Content, local) || len(got.Images) != 0 {
			t.Errorf("result of %s: %+v, want %q", calls[i].Function.Name, got, want)
		}
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Errorf("the command ran: %v", err)
	}
	if want := []string{"resolve", sha + "/tree", sha + "/file"}; !slices.Equal(routes, want) {
		t.Errorf("Combine got %v, want %v", routes, want)
	}
	if authorizedAfterPush != 1 {
		t.Errorf("%d refreshes between the push and the next tool, want 1", authorizedAfterPush)
	}
	if len(jobs) != 1 || jobs[0].GetBuild().GetProfile() != "test" || jobs[0].GetBuild().GetRef() != sha {
		t.Errorf("jobs %v", jobs)
	}
}
