// SPDX-License-Identifier: Apache-2.0

package computesubmit

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	commonv1 "github.com/Work-Fort/Proto/gen/go/workfort/common/v1"
	nexusv1 "github.com/Work-Fort/Proto/gen/go/workfort/nexus/v1"
	"github.com/Work-Fort/Proto/wire"
	"google.golang.org/protobuf/proto"

	"github.com/Work-Fort/Adjutant/native/internal/config"
	"github.com/Work-Fort/Adjutant/native/internal/llm"
	"github.com/Work-Fort/Adjutant/native/internal/loop"
)

type submission struct {
	path, auth, keyHeader string
	job                   *nexusv1.SubmitJobRequest
}

// fakeService records submissions and answers with handle.
type fakeService struct {
	*httptest.Server
	mu   sync.Mutex
	jobs []submission
}

func newFakeService(t *testing.T, handle func(n int, w http.ResponseWriter, job *nexusv1.SubmitJobRequest)) *fakeService {
	t.Helper()
	f := &fakeService{}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		job := &nexusv1.SubmitJobRequest{}
		if err := wire.Unmarshal(data, job); err != nil || r.Method != http.MethodPost {
			t.Errorf("%s with body %q: %v", r.Method, data, err)
		}
		f.mu.Lock()
		f.jobs = append(f.jobs, submission{r.URL.Path, r.Header.Get("Authorization"), r.Header.Get("Idempotency-Key"), job})
		n := len(f.jobs)
		f.mu.Unlock()
		handle(n, w, job)
	}))
	t.Cleanup(f.Close)
	return f
}

func (f *fakeService) submissions() []submission {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]submission(nil), f.jobs...)
}

func answer(w http.ResponseWriter, status int, m proto.Message) {
	data, err := wire.Marshal(m)
	if err != nil {
		panic(err)
	}
	w.WriteHeader(status)
	_, _ = w.Write(data)
}

func accept(_ int, w http.ResponseWriter, job *nexusv1.SubmitJobRequest) {
	answer(w, http.StatusCreated, &nexusv1.Job{Id: job.GetId(), State: "pending", Attempt: 1})
}

// newNexus is a reachable Nexus that the environment names, as a fallback
// would find it. No hosted submission may reach it.
func newNexus(t *testing.T) *fakeService {
	nexus := newFakeService(t, accept)
	t.Setenv("NEXUS_URL", nexus.URL)
	return nexus
}

func token(context.Context) (string, error) { return "session", nil }

func must(s Submitter, err error) Submitter {
	if err != nil {
		panic(err)
	}
	return s
}

type completer func(llm.ChatRequest) llm.ChatResponse

func (f completer) Complete(_ context.Context, req llm.ChatRequest) (llm.ChatResponse, error) {
	return f(req), nil
}

// runTool has a shared-host session call run_compute once, and returns the
// result.
func runTool(t *testing.T, s Submitter, arguments string) string {
	t.Helper()
	registry := loop.NewToolRegistry()
	if err := RegisterTool(registry, s); err != nil {
		t.Fatal(err)
	}
	result, called := "", false
	model := completer(func(req llm.ChatRequest) llm.ChatResponse {
		if called {
			result = req.Messages[len(req.Messages)-1].Content
			return llm.ChatResponse{Message: llm.Message{Role: "assistant", Content: "done"}}
		}
		called = true
		return llm.ChatResponse{Message: llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{
			{ID: "1", Type: "function", Function: llm.FunctionCall{Name: "run_compute", Arguments: arguments}},
		}}}
	})
	r := loop.NewSharedHostRunner(model, "m", "sys", config.Config{ContextWindow: 100000, CompactThreshold: 0.75, MaxTurns: 5}, registry,
		func(context.Context) (loop.Authorization, error) { return loop.Authorization{}, nil })
	if _, err := r.HandleBurst(context.Background(), "go"); err != nil {
		t.Fatal(err)
	}
	return result
}

const profileArgs = `{"profile":"test","target":{"repo":"team/app","ref":"main"},"inputs":{"suite":"unit"}}`

func TestHostedComputeSubmitDeniedPerformsZeroDirectSubmit(t *testing.T) {
	for _, status := range []int{402, 403, 400, 409, 429} {
		nexus := newNexus(t)
		hosted := newFakeService(t, func(_ int, w http.ResponseWriter, _ *nexusv1.SubmitJobRequest) {
			w.Header().Set("Retry-After", "0")
			answer(w, status, &commonv1.Problem{Status: int32(status), Detail: "not allowed here"})
		})
		s := must(NewHostedSubmitter(Config{URL: hosted.URL + "/submit", Token: token}))

		_, err := s.Submit(context.Background(), Request{IdempotencyKey: "k1", Command: []string{"tool"}})
		var refused *RefusedError
		if !errors.As(err, &refused) || refused.Status != status || refused.IdempotencyKey != "k1" || refused.Reason != "not allowed here" {
			t.Fatalf("%d: %v", status, err)
		}
		if n := len(hosted.submissions()); n != 1 {
			t.Fatalf("%d: %d hosted requests", status, n)
		}

		result := runTool(t, s, profileArgs)
		got := hosted.submissions()
		if len(got) != 2 {
			t.Fatalf("%d: the tool sent %d hosted requests", status, len(got)-1)
		}
		if last := got[1]; last.path != "/submit" || last.auth != "Bearer session" || last.job.GetId() == "" || last.keyHeader != last.job.GetId() {
			t.Fatalf("%d: sent %+v", status, last)
		}
		if !strings.HasPrefix(result, "error: ") || !strings.Contains(result, "status: refused") || !strings.Contains(result, "not allowed here") {
			t.Fatalf("%d: %q", status, result)
		}
		if n := len(nexus.submissions()); n != 0 {
			t.Fatalf("%d: %d direct submissions", status, n)
		}
	}
}

func TestHostedComputeSubmitLostResponseNoDuplicateSubmit(t *testing.T) {
	drop := func(w http.ResponseWriter) {
		conn, _, err := w.(http.Hijacker).Hijack()
		if err == nil {
			conn.Close()
		}
	}
	for name, lose := range map[string]func(w http.ResponseWriter){
		"connection closed": drop,
		"timeout":           nil, // no answer until the test ends
		"server error":      func(w http.ResponseWriter) { w.WriteHeader(http.StatusBadGateway) },
		"unreadable answer": func(w http.ResponseWriter) { _, _ = io.WriteString(w, "<html>") },
		"redirect": func(w http.ResponseWriter) {
			w.Header().Set("Location", "/again")
			w.WriteHeader(http.StatusFound)
		},
	} {
		t.Run(name, func(t *testing.T) {
			nexus := newNexus(t)
			release := make(chan struct{})
			// The first submission succeeds, so that the lost one uses a
			// kept-alive connection: there net/http may retry by itself.
			hosted := newFakeService(t, func(n int, w http.ResponseWriter, job *nexusv1.SubmitJobRequest) {
				if n == 1 {
					accept(n, w, job)
					return
				}
				if lose == nil {
					<-release
					return
				}
				lose(w)
			})
			t.Cleanup(func() { close(release) }) // before the server closes
			s := must(NewHostedSubmitter(Config{URL: hosted.URL, Timeout: 300 * time.Millisecond}))
			if _, err := s.Submit(context.Background(), Request{IdempotencyKey: "first", Command: []string{"tool"}}); err != nil {
				t.Fatal(err)
			}

			result := runTool(t, s, profileArgs)
			got := hosted.submissions()
			if len(got) != 2 {
				t.Fatalf("%d attempts", len(got)-1)
			}
			key := got[1].job.GetId()
			if key == "" || !strings.Contains(result, "status: unknown\nidempotency_key: "+key+"\n") {
				t.Fatalf("key %q, result %q", key, result)
			}
			if strings.Contains(result, hosted.URL) {
				t.Fatalf("the result names the host: %q", result)
			}

			// A given key is sent and reported as it is.
			_, err := s.Submit(context.Background(), Request{IdempotencyKey: "mine", Command: []string{"tool"}})
			var uncertain *UncertainError
			if !errors.As(err, &uncertain) || uncertain.IdempotencyKey != "mine" {
				t.Fatalf("err %v", err)
			}
			if got := hosted.submissions(); len(got) != 3 || got[2].job.GetId() != "mine" {
				t.Fatalf("submissions %+v", got)
			}
			if n := len(nexus.submissions()); n != 0 {
				t.Fatalf("%d direct submissions", n)
			}
		})
	}
}

func TestSelfHostedComputeSubmitDirectUnchanged(t *testing.T) {
	nexus := newFakeService(t, accept)
	s := must(NewDirectSubmitter(Config{URL: nexus.URL + "/", Token: token}))

	receipt, err := s.Submit(context.Background(), Request{IdempotencyKey: "mine-1", Command: []string{"bench", "--n", "3"}})
	if err != nil || receipt != (Receipt{IdempotencyKey: "mine-1", SubmissionID: "mine-1", AttemptID: "1", Status: "pending"}) {
		t.Fatalf("%+v, %v", receipt, err)
	}
	result := runTool(t, s, strings.Replace(profileArgs, "{", `{"idempotency_key":"mine-2",`, 1))
	if result != "status: pending\nsubmission_id: mine-2\nattempt_id: 1\nidempotency_key: mine-2" {
		t.Fatalf("result %q", result)
	}

	got := nexus.submissions()
	if len(got) != 2 {
		t.Fatalf("%d submissions", len(got))
	}
	for i, want := range []*nexusv1.SubmitJobRequest{
		{Id: "mine-1", Steps: []*nexusv1.JobStep{{Tool: "bench", Args: []string{"--n", "3"}}}},
		{Id: "mine-2", Build: &nexusv1.JobBuild{Profile: "test", Repo: "team/app", Ref: "main", Params: map[string]string{"suite": "unit"}}},
	} {
		if g := got[i]; g.path != "/v1/jobs" || g.auth != "Bearer session" || g.keyHeader != "" || !proto.Equal(g.job, want) {
			t.Errorf("submission %d: %+v, want %v", i, g, want)
		}
	}
}

func TestInvalidRequestsAreNotSent(t *testing.T) {
	nexus := newFakeService(t, accept)
	s := must(NewDirectSubmitter(Config{URL: nexus.URL}))
	for _, args := range []string{
		`{}`, `not json`, `{"command":[]}`, `{"command":[""]}`, `{"profile":"p"}`,
		`{"profile":"p","target":{"repo":"r"},"command":["t"]}`,
		`{"command":["t"],"inputs":{"a":"b"}}`,
		`{"command":["t"],"idempotency_key":"has space"}`,
		`{"command":["t"],"timeout":5}`,
	} {
		if got := runTool(t, s, args); !strings.HasPrefix(got, "error: ") {
			t.Errorf("%s: %q", args, got)
		}
	}
	failing := must(NewDirectSubmitter(Config{URL: nexus.URL, Token: func(context.Context) (string, error) { return "", errors.New("expired") }}))
	if got := runTool(t, failing, `{"command":["t"]}`); !strings.HasPrefix(got, "error: nothing was submitted") {
		t.Errorf("without credentials: %q", got)
	}
	if n := len(nexus.submissions()); n != 0 {
		t.Fatalf("%d submissions", n)
	}
	if a, b := NewIdempotencyKey(), NewIdempotencyKey(); a == b || !validKey.MatchString(a) {
		t.Fatalf("keys %q and %q", a, b)
	}
}
