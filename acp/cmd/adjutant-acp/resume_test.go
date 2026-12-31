// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Work-Fort/Adjutant/acp/internal/config"
)

// resumableACP makes the fake agent script able to load sessions unless
// $FAKE_DIR/no-load exists. session/new gives the IDs sess-1, sess-2, ...;
// session/load is logged to $FAKE_DIR/loads and replays output, an open tool
// call, a turn and another model before it answers, or answers with the error in
// $FAKE_DIR/load-error, or exits if $FAKE_DIR/load-exit exists.
func resumableACP(t *testing.T, script string) string {
	t.Helper()
	const load = `    *'"method":"session/load"'*)
      printf '%s\n' "$line" >> "$FAKE_DIR/loads"
      [ ! -e "$FAKE_DIR/load-exit" ] || kill -9 0 # with the loop above
      if err=$(cat "$FAKE_DIR/load-error" 2>/dev/null); then printf '{"jsonrpc":"2.0","id":%s,"error":%s}\n' "$id" "$err"; continue; fi
      sid=$(printf '%s' "$line" | sed -n 's/.*"sessionId":"\([^"]*\)".*/\1/p')
      for u in '"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"REPLAYED"}' \
        '"sessionUpdate":"tool_call","toolCallId":"t1","status":"pending"' \
        '"sessionUpdate":"async_task_spawned","asyncTaskId":"a1","taskType":"turn"' \
        '"sessionUpdate":"config_option_update","configOptions":[{"id":"model","currentValue":"replayed-model"}]'; do
        printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%s","update":{%s}}}\n' "$sid" "$u"
      done
      printf '{"jsonrpc":"2.0","id":%s,"result":{"configOptions":[{"id":"model","category":"model","currentValue":"loaded-model","options":[{"value":"loaded-model","name":"L"}]}]}}\n' "$id" ;;
`
	replace := func(old, new string) {
		if strings.Count(script, old) != 1 {
			t.Fatalf("the fake agent has not one %q", old)
		}
		script = strings.Replace(script, old, new, 1)
	}
	replace("while IFS= read -r line; do\n", "caps='\"agentCapabilities\":{\"loadSession\":true},'; [ ! -e \"$FAKE_DIR/no-load\" ] || caps='\"agentCapabilities\":{\"loadSession\":false},'\nwhile IFS= read -r line; do\n")
	replace(`"result":{"protocolVersion":1`, `"result":{'"$caps"'"protocolVersion":1`)
	replace("    *'\"method\":\"session/new\"'*)\n", load+"    *'\"method\":\"session/new\"'*)\n      echo new >> \"$FAKE_DIR/news\"; sid=\"sess-$(wc -l < \"$FAKE_DIR/news\" | tr -d ' ')\"\n")
	replace(`"sessionId":"s"`, `"sessionId":"'"$sid"'"`)
	return script
}

// shortDir returns a temporary folder whose path is short enough for a socket,
// however long the name of the test is.
func shortDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "adj")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func (h *daemonHarness) resumable(script string) {
	h.t.Helper()
	h.t.Setenv("ADJUTANT_DRAIN_SOCKET", filepath.Join(shortDir(h.t), "drain.sock"))
	if err := os.WriteFile(filepath.Join(h.root, "fake-acp"), []byte(resumableACP(h.t, script)), 0o755); err != nil {
		h.t.Fatal(err)
	}
}

func (h *daemonHarness) lines(name string) []string {
	return strings.Split(readLog(h.t, filepath.Join(h.root, name)), "\n")[:strings.Count(readLog(h.t, filepath.Join(h.root, name)), "\n")]
}

func (h *daemonHarness) requireSessions(news, loads int) {
	h.t.Helper()
	if n, l := len(h.lines("news")), len(h.lines("loads")); n != news || l != loads {
		h.t.Fatalf("%d session/new and %d session/load, want %d and %d", n, l, news, loads)
	}
}

func (h *daemonHarness) sessionFile() string { return filepath.Join(h.state, sessionStateFile) }

// savedSession is the session on disk, the zero value if there is none.
func (h *daemonHarness) savedSession() (st sessionState) {
	h.t.Helper()
	data, err := os.ReadFile(h.sessionFile())
	if os.IsNotExist(err) {
		return st
	}
	if err == nil {
		err = json.Unmarshal(data, &st)
	}
	if err != nil {
		h.t.Fatal(err)
	}
	return st
}

func (h *daemonHarness) requireSaved(id string) {
	h.t.Helper()
	h.waitFor("saved session "+id, func() bool { st := h.savedSession(); return st.SessionID == id && st.Bootstrapped })
}

// bootstrapOf returns the start of the bootstrap in prompt i.
func (h *daemonHarness) bootstrapOf(i int) string {
	h.t.Helper()
	head, _, ok := strings.Cut(h.sent(i), "\n")
	if !ok || len(head) < 10 {
		h.t.Fatalf("prompt %d has no bootstrap: %q", i, h.sent(i))
	}
	return head
}

func TestACPRestartResumesSessionViaLoadSession(t *testing.T) {
	h, hive, logs := handoffDaemon(t, nil)
	h.resumable(fakeDaemonACP)
	h.agentSaves(noteContent)
	h.start()
	if st := h.savedSession(); st.SessionID != "sess-1" || st.Bootstrapped {
		t.Fatalf("saved before the first turn: %+v", st)
	}
	h.work()
	bootstrap := h.bootstrapOf(0)
	h.requireSaved("sess-1")
	if info, err := os.Stat(h.sessionFile()); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("session file: %v %v", info, err)
	}
	if st := h.savedSession(); st.Harness == "" || st.Workspace == "" || st.UpdatedAt.IsZero() {
		t.Fatalf("saved %+v", st)
	}
	h.drained()
	if hive.note() != noteContent {
		t.Fatal("a drain must still save the handoff note")
	}
	h.sigterm(5 * time.Second)
	h.requireSaved("sess-1")
	turns, prompts := h.turnsDone(), len(h.prompts())

	h.start()
	h.requireSessions(1, 1)
	if l := h.lines("loads")[0]; !strings.Contains(l, `"sessionId":"sess-1"`) || !strings.Contains(l, `"mcpServers":[]`) || !strings.Contains(l, `"cwd":"`+h.savedSession().Workspace+`"`) {
		t.Errorf("session/load: %s", l)
	}
	h.waitFor("the end of the note", func() bool { return hive.note() == "" })
	time.Sleep(200 * time.Millisecond)
	if h.turnsDone() != turns || len(h.prompts()) != prompts {
		t.Errorf("the replay or the note started a turn: %d turns, %d prompts", h.turnsDone(), len(h.prompts()))
	}
	h.work()
	h.requireSent(prompts, "some-work", "this conversation was resumed")
	h.requireNotSent(prompts, bootstrap, noteContent, "## Handoff Note")
	if strings.Contains(logs.String(), "started a turn by itself") || !strings.Contains(logs.String(), "resumed ACP session sess-1") {
		t.Error("the replay started a turn, or the resume was not logged")
	}
	if got := readLog(t, h.stateLog+".metadata"); strings.Contains(got, "replayed-model") || !strings.Contains(got, "loaded-model") {
		t.Errorf("published models: %s", got)
	}

	// A plain stop keeps it, too; there was no note, so there is no notice.
	h.sigterm(5 * time.Second)
	h.start()
	h.requireSessions(1, 2)
	h.work()
	h.requireSent(prompts+1, "some-work")
	h.requireNotSent(prompts+1, bootstrap, "this conversation was resumed")

	// A session reset after a failed turn is not continued.
	h.writeFake("fail", json.RawMessage(`{"code":1,"message":"failed"}`))
	h.work()
	h.failTurns(false)
	h.work()
	h.requireSessions(2, 2)
	h.requireSaved("sess-2")
	h.sigterm(5 * time.Second)
}

// A session that never completed a turn may not know its bootstrap.
func TestACPRestartBootstrapsResumedSessionWithoutTurn(t *testing.T) {
	h, _, _ := handoffDaemon(t, nil)
	h.resumable(fakeDaemonACP)
	h.start()
	h.sigterm(5 * time.Second)
	h.start()
	h.requireSessions(1, 1)
	h.work()
	h.requireSent(0, "some-work", "\n\n---")
	h.sigterm(5 * time.Second)
}

func TestACPRestartFallsBackToNewSessionWhenLoadUnsupportedOrFails(t *testing.T) {
	for _, c := range []struct {
		name, file, body string
		loads            int
	}{
		{"unsupported", "no-load", "", 0},
		{"refused", "load-error", `{"code":-32002,"message":"Resource not found"}`, 1},
		{"sign-in", "load-error", `{"code":-32000,"message":"Authentication required"}`, 1},
		{"agent exits", "load-exit", "", 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			h, hive, _ := handoffDaemon(t, nil)
			h.resumable(fakeDaemonACP)
			h.agentSaves(noteContent)
			h.start()
			h.work()
			bootstrap := h.bootstrapOf(0)
			h.drained()
			h.sigterm(5 * time.Second)
			prompts := len(h.prompts())

			if err := os.WriteFile(filepath.Join(h.root, c.file), []byte(c.body), 0o600); err != nil {
				t.Fatal(err)
			}
			h.start()
			h.requireSent(prompts, bootstrap, resumeMarker, noteContent)
			h.requireSessions(2, c.loads)
			h.requireSaved("sess-2")
			h.waitFor("the end of the note", func() bool { return hive.note() == "" })
			h.sigterm(5 * time.Second)
		})
	}
}

// While neither the old nor a new session can start for the sign-in, the old
// one is kept.
func TestACPRestartKeepsSessionWithoutSignIn(t *testing.T) {
	h, _, _ := handoffDaemon(t, nil)
	h.resumable(fakeDaemonACP)
	h.start()
	h.work()
	h.sigterm(5 * time.Second)
	refused := json.RawMessage(`{"code":-32000,"message":"Authentication required"}`)
	h.writeFake("load-error", refused)
	h.writeFake("broken", refused)
	h.start()
	h.sigterm(5 * time.Second)
	h.requireSaved("sess-1")
}

func TestACPRestartClearsSessionOnHarnessAccountOrRevocationChange(t *testing.T) {
	t.Run("record", func(t *testing.T) {
		cfg := config.Config{ACPMode: "claude", Account: "a", Workspace: "/w", ClaudeContextWindow: 5, StateDir: t.TempDir()}
		for name, change := range map[string]func(*config.Config){
			"same":           func(*config.Config) {},
			"harness":        func(c *config.Config) { c.ACPMode = "agy" },
			"account":        func(c *config.Config) { c.Account = "b" },
			"workspace":      func(c *config.Config) { c.Workspace = "/x" },
			"context_window": func(c *config.Config) { c.ClaudeContextWindow = 6 },
		} {
			s := newSessionStore(cfg, t.Logf)
			s.save(cfg, "id", true)
			next := cfg
			change(&next)
			st, ok := s.load(next)
			if _, err := os.Stat(s.path); ok != (name == "same") || os.IsNotExist(err) == ok || ok && st.SessionID != "id" {
				t.Errorf("%s: %+v %v, file %v", name, st, ok, err)
			}
		}
		s := newSessionStore(cfg, t.Logf)
		if err := os.WriteFile(s.path, []byte("{"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, ok := s.load(cfg); ok {
			t.Error("a broken record was used")
		}
	})

	// run is a persistent agent with one completed turn in sess-1.
	run := func(t *testing.T) *profileDaemon {
		d := newProfileDaemon(t, claudeProfile("opus-y", "claude", 4), map[string]string{"ADJUTANT_ACP_MODE": "claude"})
		d.resumable(fakeProfileACP)
		d.hive.serve(0, "MEM-OLD")
		d.start()
		d.waitReady(4)
		d.turn("first")
		d.requireSaved("sess-1")
		return d
	}
	t.Run("same profile after a restart", func(t *testing.T) {
		d := run(t)
		d.sigterm(5 * time.Second)
		d.start()
		d.waitReady(4)
		d.requireSessions(1, 1)
		if got := d.file("fake-acp.models"); got != "opus-y\nopus-y\n" {
			t.Errorf("the model was not set again: %q", got)
		}
	})
	t.Run("account after a restart", func(t *testing.T) {
		d := run(t)
		d.sigterm(5 * time.Second)
		d.hive.set(strings.Replace(claudeProfile("opus-y", "claude", 5), "claude-personal", "claude-other", 1))
		d.start()
		d.waitReady(5)
		d.requireSessions(2, 0)
		if st := d.savedSession(); st.SessionID != "sess-2" || st.Account != "claude-other" {
			t.Errorf("saved %+v", st)
		}
	})
	t.Run("live profile reload", func(t *testing.T) {
		d := run(t)
		d.hive.set(strings.Replace(claudeProfile("opus-y", "claude", 5), `"settings":{}`, `"settings":{"context_window":400000}`, 1))
		d.deliverFrom("second.msg", "x", 2, "a", "agent", "second")
		d.waitPrompts(2)
		d.requireSessions(2, 0)
		if p := d.prompts()[1]; !strings.Contains(p, "MEM-OLD") {
			t.Errorf("the new session has no bootstrap: %q", p)
		}
	})
	t.Run("rejected at boot", func(t *testing.T) {
		d := run(t)
		d.sigterm(5 * time.Second)
		d.hive.serve(http.StatusUnauthorized, "")
		d.launch()
		if code := <-d.exit; code == 0 {
			t.Error("the runner started without authorization")
		}
		d.exit = nil
		if st := d.savedSession(); st.SessionID != "" || d.starts() != 1 {
			t.Errorf("saved %+v, %d starts", st, d.starts())
		}
		d.hive.serve(0, "MEM-NEW")
		d.start()
		d.waitReady(4)
		d.requireSessions(2, 0)
	})
	t.Run("rejected while running", func(t *testing.T) {
		d := run(t)
		d.hive.serve(http.StatusForbidden, "")
		d.deliverFrom("second.msg", "x", 2, "a", "agent", "second")
		d.waitFor("the refused restart", func() bool {
			return strings.Contains(d.logs.String(), "not restarting the agent session")
		})
		if st := d.savedSession(); st.SessionID != "" {
			t.Errorf("saved %+v", st)
		}
		d.hive.serve(0, "MEM-NEW")
		d.deliverFrom("third.msg", "x", 3, "a", "agent", "third")
		d.waitPrompts(2)
		d.requireSessions(2, 0)
		if p := d.prompts()[1]; !strings.Contains(p, "MEM-NEW") {
			t.Errorf("the new session has no fresh bootstrap: %q", p)
		}
	})
}

func TestACPWorkerNeverPersistsOrResumesSession(t *testing.T) {
	for _, before := range []string{"", `{"session_id":"sess-9","harness":"x"}`} {
		h, _, _ := handoffDaemon(t, nil)
		h.resumable(fakeDaemonACP)
		if before != "" {
			if err := os.MkdirAll(h.state, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(h.sessionFile(), []byte(before), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		h.runWorkerTurn()
		h.requireSessions(1, 0)
		if got, _ := os.ReadFile(h.sessionFile()); string(got) != before {
			t.Errorf("session file %q, was %q", got, before)
		}
	}
}
