// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	combinev1 "github.com/Work-Fort/Proto/gen/go/workfort/combine/v1"
	commonv1 "github.com/Work-Fort/Proto/gen/go/workfort/common/v1"
	"github.com/Work-Fort/Proto/wire"
	"github.com/coder/websocket"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/Work-Fort/Adjutant/native/pkg/sharedhost"
)

const sha = "0123456789abcdef0123456789abcdef01234567"

// services serves Sharkfin, Combine and the model at one address. Agents are
// told apart by their token and their model.
type services struct {
	*httptest.Server
	t *testing.T

	mu       sync.Mutex
	conns    map[string]*websocket.Conn  // by token
	requests map[string][]string         // bodies by model
	onModel  map[string]func(int) string // tool to call at the nth request, by model
	reads    int
}

func newServices(t *testing.T) *services {
	s := &services{t: t, conns: map[string]*websocket.Conn{}, requests: map[string][]string{}, onModel: map[string]func(int) string{}}
	s.Server = httptest.NewServer(s)
	t.Cleanup(s.Close)
	return s
}

func (s *services) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.URL.Path == "/notifications/subscribe":
		s.subscribe(w, r)
	case strings.HasSuffix(r.URL.Path, "/chat/completions"):
		s.complete(w, r)
	case strings.HasSuffix(r.URL.Path, "/revisions/resolve"):
		s.mu.Lock()
		s.reads++
		s.mu.Unlock()
		data, _ := wire.Marshal(&combinev1.ResolveRevisionResponse{RepoId: "repo_1", Repo: "app", CommitSha: sha})
		_, _ = w.Write(data)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (s *services) subscribe(w http.ResponseWriter, r *http.Request) {
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer conn.CloseNow()
	token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	s.mu.Lock()
	s.conns[token] = conn
	s.mu.Unlock()
	<-conn.CloseRead(context.Background()).Done()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.conns[token] == conn {
		delete(s.conns, token)
	}
}

func (s *services) complete(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Model    string `json:"model"`
		Messages []struct {
			Content string `json:"content"`
		} `json:"messages"`
	}
	body, err := io.ReadAll(r.Body)
	if err = errors.Join(err, json.Unmarshal(body, &req)); err != nil {
		s.t.Error(err)
		return
	}
	s.mu.Lock()
	s.requests[req.Model] = append(s.requests[req.Model], string(body))
	n, script := len(s.requests[req.Model]), s.onModel[req.Model]
	s.mu.Unlock()
	message := map[string]any{"role": "assistant", "content": "done"}
	if strings.Contains(req.Messages[len(req.Messages)-1].Content, "record_summary") {
		message["content"] = "the note"
	} else if script != nil {
		if tool := script(n); tool != "" {
			message["tool_calls"] = []any{map[string]any{"id": fmt.Sprint(n), "type": "function", "function": map[string]any{"name": tool, "arguments": `{"repo":"app"}`}}}
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"index": 0, "finish_reason": "stop", "message": message}}})
}

func (s *services) connected(token string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.conns[token] != nil
}

func (s *services) post(token string, id int64, body string) {
	s.t.Helper()
	frame, err := wire.Marshal(&commonv1.Notification{
		Id: strconv.FormatInt(id, 10), Channel: "dev", ChannelType: "channel", From: "kim", FromType: "user",
		Body: body, SentAt: timestamppb.New(time.Unix(id, 0)),
	})
	if err != nil {
		s.t.Fatal(err)
	}
	s.mu.Lock()
	conn := s.conns[token]
	s.mu.Unlock()
	if conn == nil {
		s.t.Fatalf("%s is not connected", token)
	}
	if err := conn.Write(s.t.Context(), websocket.MessageText, frame); err != nil {
		s.t.Fatal(err)
	}
}

func (s *services) sent(model string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.requests[model])
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(15 * time.Second); !ok(); time.Sleep(2 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out: %s", what)
		}
	}
}

// files is a configuration directory with an agent per name, whose Fort, token
// and model are all called like it.
type files struct {
	t    *testing.T
	dir  string
	url  string
	conf fileConfig
}

func newFiles(t *testing.T, url string, names ...string) *files {
	f := &files{t: t, dir: t.TempDir(), url: url}
	f.conf.Settings = map[string]string{"ADJUTANT_NATIVE_BASE_URL": url + "/v1", "ADJUTANT_HARNESS": "openai-loop"}
	for _, name := range names {
		if err := os.WriteFile(f.token(name), []byte(name+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		f.conf.Agents = append(f.conf.Agents, agentConfig{
			FortID: name, AgentID: "agent", SystemPrompt: "prompt of " + name,
			Settings: map[string]string{"ADJUTANT_NATIVE_MODEL": name},
			Sharkfin: &endpoint{URL: url, TokenFile: f.token(name)},
			Combine:  &endpoint{URL: url, TokenFile: f.token(name)},
		})
	}
	f.write()
	return f
}

func (f *files) token(name string) string { return filepath.Join(f.dir, name+".token") }
func (f *files) path() string             { return filepath.Join(f.dir, "config.json") }

func (f *files) write() {
	f.t.Helper()
	raw, err := json.Marshal(f.conf)
	if err == nil {
		err = os.WriteFile(f.path(), raw, 0o600)
	}
	if err != nil {
		f.t.Fatal(err)
	}
}

// process is a running daemon.
type process struct {
	t      *testing.T
	reload chan os.Signal
	stop   func()

	mu   sync.Mutex
	logs []string
}

func start(t *testing.T, args ...string) *process {
	t.Helper()
	p := &process{t: t, reload: make(chan os.Signal)}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, args, t.Output(), p.reload, func(format string, args ...any) {
			p.mu.Lock()
			defer p.mu.Unlock()
			p.logs = append(p.logs, fmt.Sprintf(format, args...))
		})
	}()
	p.stop = sync.OnceFunc(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
		p.mu.Lock()
		defer p.mu.Unlock()
		t.Logf("log:\n%s", strings.Join(p.logs, "\n"))
	})
	t.Cleanup(p.stop)
	return p
}

func (p *process) logged(line string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := 0
	for _, l := range p.logs {
		if strings.Contains(l, line) {
			n++
		}
	}
	return n
}

// reconfigure writes the configuration and waits until the daemon uses it.
func (p *process) reconfigure(f *files) {
	p.t.Helper()
	f.write()
	n := p.logged("configuration reloaded")
	p.reload <- syscall.SIGHUP
	eventually(p.t, "the reload", func() bool { return p.logged("configuration reloaded") > n })
}

// The daemon as it runs with a read-only root file system: no directory can be
// written to and no command is there to start.
func TestDaemonWithoutDiskAndShell(t *testing.T) {
	s := newServices(t)
	f := newFiles(t, s.URL, "a", "b")
	disk := filepath.Join(t.TempDir(), "disk")
	if err := os.Mkdir(disk, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Chdir(disk)
	for _, name := range []string{"HOME", "TMPDIR", "PATH", "XDG_STATE_HOME", "XDG_CACHE_HOME", "XDG_CONFIG_HOME", "ADJUTANT_STATE_DIR"} {
		t.Setenv(name, disk)
	}
	t.Setenv("ADJUTANT_SHAREDHOST_STATE_DIR", "")
	t.Cleanup(func() {
		if entries, err := os.ReadDir(disk); err != nil || len(entries) != 0 {
			t.Errorf("written to disk: %v, %v", entries, err)
		}
	})

	// A turn of a loses its access to Combine, by a reload, between two calls.
	var p *process
	s.onModel["a"] = func(n int) string {
		switch n {
		case 1:
			return "bash"
		case 2, 4:
			return "repo_resolve_revision"
		case 3:
			f.conf.Agents[0].Combine = nil
			p.reconfigure(f)
			return "repo_resolve_revision"
		}
		return ""
	}
	p = start(t, "-config", f.path())
	eventually(t, "both connected", func() bool { return s.connected("a") && s.connected("b") })
	s.post("a", 1, "please look")
	s.post("b", 2, "hello b")
	eventually(t, "the turn of b", func() bool { return len(s.sent("b")) == 1 })
	eventually(t, "the turns of a", func() bool { return len(s.sent("a")) == 5 })
	sent := s.sent("a")
	if strings.Contains(sent[0], `"bash"`) || !strings.Contains(sent[0], `"repo_read_file"`) {
		t.Errorf("wrong tools in %s", sent[0])
	}
	if !strings.Contains(sent[1], `unknown tool \"bash\"`) || !strings.Contains(sent[2], sha) {
		t.Errorf("wrong results in %s", sent[2])
	}
	// The retry has the message, but neither the tools nor what they returned.
	if strings.Contains(sent[3], sha) || strings.Contains(sent[3], "repo_read_file") || !strings.Contains(sent[3], "please look") {
		t.Errorf("after the grant was gone: %s", sent[3])
	}
	if !strings.Contains(sent[4], `unknown tool \"repo_resolve_revision\"`) || s.reads != 1 {
		t.Errorf("%d reads, %s", s.reads, sent[4])
	}

	// A pause of one Fort.
	f.conf.Paused = map[string]sharedhost.PauseMode{"b": sharedhost.PauseAfterTurn}
	p.reconfigure(f)
	s.post("b", 3, "are you there")
	s.post("a", 4, "and you")
	eventually(t, "the next turn of a", func() bool { return len(s.sent("a")) == 6 })
	time.Sleep(50 * time.Millisecond)
	if n := len(s.sent("b")); n != 1 {
		t.Errorf("b sent %d requests in the pause", n)
	}
	f.conf.Paused = nil
	p.reconfigure(f)
	eventually(t, "the next turn of b", func() bool { return len(s.sent("b")) == 2 })

	// A broken file changes nothing, and a removed agent is disconnected.
	if err := os.WriteFile(f.path(), []byte(`{"agents":[`), 0o600); err != nil {
		t.Fatal(err)
	}
	p.reload <- syscall.SIGHUP
	eventually(t, "the refusal", func() bool { return p.logged("keeping the old configuration") == 1 })
	if !s.connected("a") || !s.connected("b") {
		t.Error("a broken configuration disconnected an agent")
	}
	f.conf.Agents = f.conf.Agents[1:]
	p.reconfigure(f)
	eventually(t, "a disconnected", func() bool { return !s.connected("a") })
	s.post("b", 5, "still there")
	eventually(t, "the last turn of b", func() bool { return len(s.sent("b")) == 3 })
	p.stop()
	for _, problem := range []string{"permission denied", "read-only file system", "executable file"} {
		if p.logged(problem) > 0 {
			t.Errorf("the log has %q", problem)
		}
	}
}

// With a state directory a restart keeps the note, but not if the grant that it
// was written under is gone.
func TestDaemonKeepsNotesOfTheSameGrant(t *testing.T) {
	s := newServices(t)
	f := newFiles(t, s.URL, "a", "b")
	for i := range f.conf.Agents {
		f.conf.Agents[i].SleepAfter = "20ms"
	}
	f.write()
	state := filepath.Join(t.TempDir(), "state")
	p := start(t, "-config", f.path(), "-state-dir", state)
	eventually(t, "both connected", func() bool { return s.connected("a") && s.connected("b") })
	s.post("a", 1, "first")
	s.post("b", 2, "first")
	eventually(t, "both asleep", func() bool { return p.logged("evicted") == 2 })
	p.stop()
	eventually(t, "both disconnected", func() bool { return !s.connected("a") && !s.connected("b") })

	f.conf.Agents[0].Combine = nil
	f.write()
	p = start(t, "-config", f.path(), "-state-dir", state)
	eventually(t, "both connected again", func() bool { return s.connected("a") && s.connected("b") })
	na, nb := len(s.sent("a")), len(s.sent("b"))
	s.post("a", 3, "second")
	s.post("b", 4, "second")
	eventually(t, "both answered", func() bool { return len(s.sent("a")) > na && len(s.sent("b")) > nb })
	if got := s.sent("a")[na]; strings.Contains(got, "the note") {
		t.Errorf("a got the note of its old grant: %s", got)
	}
	if got := s.sent("b")[nb]; !strings.Contains(got, "the note") {
		t.Errorf("b lost its note: %s", got)
	}
}

// An agent that is not in the configuration any more sends nothing, and starts
// anew when it comes back.
func TestAuthorizerOfARemovedAgent(t *testing.T) {
	d, err := newDaemon("", t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	defer d.close(context.Background())
	a := agentConfig{FortID: "f", AgentID: "a", SystemPrompt: "one"}
	set := func(agents ...agentConfig) {
		d.agents = map[sharedhost.SessionKey]agentConfig{}
		for _, a := range agents {
			d.agents[a.key()] = a
		}
	}
	set(a)
	authorize := d.authorizer(a)
	check := func(what string, wantErr, wantRevoked, wantTools bool) {
		t.Helper()
		auth, err := authorize(t.Context())
		if (err != nil) != wantErr || auth.Revoked != wantRevoked || (auth.Tools != nil) != wantTools {
			t.Errorf("%s: %+v, %v", what, auth, err)
		}
	}
	check("unchanged", false, false, false)
	set()
	check("removed", true, false, false)
	set(a)
	check("back", false, true, false)
	check("later", false, false, false)
	a.Combine = &endpoint{URL: "http://combine.test"}
	set(a)
	check("granted", false, false, true)
	a.Compute = &computeEndpoint{endpoint: endpoint{URL: "http://nexus.test"}}
	set(a)
	check("compute granted", false, false, true)
	a.Compute = nil
	set(a)
	check("compute withdrawn", false, false, true)
	a.Combine = &endpoint{URL: "http://other.test"}
	set(a)
	check("another Combine", false, true, true)
	a.Combine = nil
	set(a)
	check("Combine withdrawn", false, true, true)
}

func TestConfigErrors(t *testing.T) {
	agent := `{"fort_id":"f","agent_id":"a","system_prompt":"p","sharkfin":{"url":"http://s.test"},"settings":{"ADJUTANT_NATIVE_BASE_URL":"http://m.test","ADJUTANT_NATIVE_MODEL":"m"}`
	path := filepath.Join(t.TempDir(), "config.json")
	for _, c := range []struct{ name, conf, want string }{
		{"valid", `{"agents":[` + agent + `}]}`, ""},
		{"valid grants", `{"agents":[` + agent + `,"combine":{"url":"http://c.test"},"compute":{"url":"http://n.test","hosted":true},"sleep_after":"0s"}]}`, ""},
		{"no agents", `{}`, "no agents"},
		{"misspelled", `{"agents":[` + agent + `,"tool":1}]}`, "unknown field"},
		{"trailing", `{"agents":[` + agent + `}]} {}`, "more than one"},
		{"twice", `{"agents":[` + agent + `},` + agent + `}]}`, "listed twice"},
		{"no Fort", `{"agents":[{"agent_id":"a"}]}`, "fort_id"},
		{"no prompt", `{"agents":[{"fort_id":"f","agent_id":"a"}]}`, "system_prompt"},
		{"no Sharkfin", `{"agents":[{"fort_id":"f","agent_id":"a","system_prompt":"p"}]}`, "sharkfin.url"},
		{"no model", `{"settings":{"HIVE_URL":"http://h.test"},"agents":[` + strings.Replace(agent, `"m"`, `""`, 1) + `}]}`, "MODEL"},
		{"bad grant", `{"agents":[` + agent + `,"combine":{"url":"c.test"}}]}`, "invalid URL"},
		{"missing key", `{"agents":[` + agent + `,"combine":{"url":"http://c.test","cert_file":"x"}}]}`, "combine: "},
		{"bad sleep", `{"agents":[` + agent + `,"sleep_after":"soon"}]}`, "sleep_after"},
		{"bad pause", `{"paused":{"f":"now"},"agents":[` + agent + `}]}`, "unknown mode"},
	} {
		if err := os.WriteFile(path, []byte(c.conf), 0o600); err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		err := run(t.Context(), []string{"-config", path, "-check"}, &out, nil, t.Logf)
		if c.want == "" {
			if err != nil || !strings.Contains(out.String(), "1 agent") {
				t.Errorf("%s: %v, %q", c.name, err, out.String())
			}
		} else if err == nil || !strings.Contains(err.Error(), c.want) || !errors.As(err, new(usageError)) {
			t.Errorf("%s: %v, want %q", c.name, err, c.want)
		}
	}
	if err := run(t.Context(), []string{"-config", path + "x"}, nil, nil, t.Logf); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("missing file: %v", err)
	}
}
