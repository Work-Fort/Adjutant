// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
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
)

const (
	handoffMarker = "HANDOFF-PLEASE" // in the shutdown prompt; the fake agent looks for it
	noteContent   = "NOTE-CONTENT-7"
	resumeMarker  = "You were restarted"
)

// handoffHive serves provisioning and the handoff endpoints.
type handoffHive struct {
	*httptest.Server

	mu           sync.Mutex
	agentID      string // the agent's ID in the provisioning
	content      string
	version      int
	ops          []string // PUT and DELETE, in order
	prompt       string   // shutdown_handoff_prompt
	legacy       bool     // no handoff fields or endpoints
	refuseDelete bool
	sticky       string     // provisioning keeps returning this note
	wakeable     bool       // provisioning says "wakeable": true
	pause        *fakePause // nil: a Hive without agent pauses
	teamMemory   []map[string]string
	memoryOff    bool   // provisioning says "memory_disabled": true
	provStatus   int    // provisioning answers with this HTTP status if not 0
	onProvision  func() // if set, runs (with the lock held) before each provisioning answer
}

func newHandoffHive(t *testing.T, runtime string) *handoffHive {
	f := &handoffHive{prompt: handoffMarker, agentID: "a"}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/agents/me/provisioning", func(w http.ResponseWriter, _ *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.onProvision != nil {
			f.onProvision()
		}
		if f.provStatus != 0 {
			http.Error(w, "refused", f.provStatus)
			return
		}
		out := map[string]any{"agent": map[string]string{"id": f.agentID, "name": "tester", "runtime": runtime}}
		if f.teamMemory != nil {
			out["team_memory"] = f.teamMemory
		}
		if f.memoryOff {
			out["memory_disabled"] = true
		}
		if f.wakeable {
			out["wakeable"] = true
		}
		if f.pause != nil {
			out["agent_pause"] = f.pause.body()
		}
		if !f.legacy {
			out["shutdown_handoff_prompt"] = f.prompt
			out["handoff_context_ref"] = handoffProof
			if f.content != "" {
				out["handoff"] = f.noteLocked()
			} else if f.sticky != "" {
				out["handoff"] = map[string]string{"content": f.sticky, "updated_at": "sticky", "note_version": "nv-sticky"}
			}
		}
		_ = json.NewEncoder(w).Encode(out)
	})
	// The fallback of a provisioning 403/404: refused alike while provStatus
	// is set, else 404 (a Hive without it).
	mux.HandleFunc("GET /v1/agents/me", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		status := f.provStatus
		f.mu.Unlock()
		if status == 0 {
			status = http.StatusNotFound
		}
		http.Error(w, "refused", status)
	})
	mux.HandleFunc("GET /v1/agents/me/pause/watch", f.watchPause)
	mux.HandleFunc("/v1/agents/me/handoff", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.legacy {
			http.NotFound(w, r)
			return
		}
		switch r.Method {
		case http.MethodGet:
			if f.content == "" {
				http.NotFound(w, r)
				return
			}
		case http.MethodPut:
			var in struct {
				Content    string `json:"content"`
				ContextRef string `json:"context_ref"`
			}
			if json.NewDecoder(r.Body).Decode(&in) != nil || in.Content == "" {
				http.Error(w, "bad content", http.StatusBadRequest)
				return
			}
			if in.ContextRef != handoffProof {
				http.Error(w, "stale proof", http.StatusConflict)
				return
			}
			f.putLocked(in.Content)
		case http.MethodDelete:
			f.ops = append(f.ops, "DELETE")
			if f.refuseDelete {
				http.Error(w, "no", http.StatusForbidden)
				return
			}
			if f.content != "" && r.Header.Get("If-Match") != `"`+f.noteVersion()+`"` {
				http.Error(w, "other version", http.StatusPreconditionFailed)
				return
			}
			f.content = ""
			w.WriteHeader(http.StatusNoContent)
			return
		}
		_ = json.NewEncoder(w).Encode(f.noteLocked())
	})
	f.Server = httptest.NewServer(mux)
	t.Cleanup(f.Close)
	return f
}

func (f *handoffHive) putLocked(content string) {
	f.version++
	f.content = content
	f.ops = append(f.ops, "PUT")
}

func (f *handoffHive) noteLocked() map[string]string {
	return map[string]string{"agent_id": "a", "content": f.content, "updated_at": f.updatedAt(), "note_version": f.noteVersion()}
}

func (f *handoffHive) noteVersion() string { return fmt.Sprintf("nv-%d", f.version) }

// handoffProof is the fake Hive's writer proof for the session.
const handoffProof = "proof-of-this-session"

func (f *handoffHive) updatedAt() string { return fmt.Sprintf("2026-12-15T06:00:%02dZ", f.version) }

// set runs fn with the lock held.
func (f *handoffHive) set(fn func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn()
}

func (f *handoffHive) put(content string) { f.set(func() { f.putLocked(content) }) }

func (f *handoffHive) note() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.content
}

func (f *handoffHive) calls() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return strings.Join(f.ops, " ")
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// handoffDaemon returns an unstarted runner connected to a fake Hive. Every
// test also checks that the note content never reaches the log.
func handoffDaemon(t *testing.T, env map[string]string) (*daemonHarness, *handoffHive, *syncBuffer) {
	t.Helper()
	logs := &syncBuffer{}
	log.SetOutput(logs)
	t.Cleanup(func() { // runs after the runner was stopped
		log.SetOutput(os.Stderr)
		if strings.Contains(logs.String(), noteContent) {
			t.Error("note content was logged")
		}
		if t.Failed() {
			t.Logf("runner log:\n%s", logs.String())
		}
	})
	hive := newHandoffHive(t, handoffRuntime)
	all := map[string]string{
		"HIVE_URL":                     hive.URL,
		"HIVE_TOKEN":                   "",
		"ADJUTANT_EXPECTED_RUNTIME":    handoffRuntime,
		"ADJUTANT_HIVE_RETRY_INTERVAL": "10ms",
		"ADJUTANT_HANDOFF_TIMEOUT":     "",
	}
	for k, v := range env {
		all[k] = v
	}
	return newDaemon(t, all), hive, logs
}

// work runs one normal turn, so that there is something to hand over.
func (h *daemonHarness) work() {
	h.t.Helper()
	n := h.turnsDone()
	h.deliver(fmt.Sprintf("work%d.msg", n), "some-work")
	h.waitFor("work turn", func() bool { return h.turnsDone() == n+1 })
}

func (h *daemonHarness) drained() {
	h.t.Helper()
	h.requireDrainStarted()
	h.waitStatus("drained")
}

func (h *daemonHarness) requireSent(i int, want ...string) {
	h.t.Helper()
	h.waitPrompts(i + 1)
	for _, w := range want {
		if !strings.Contains(h.sent(i), w) {
			h.t.Errorf("prompt %d lacks %q:\n%s", i, w, h.sent(i))
		}
	}
}

func (h *daemonHarness) requireNotSent(i int, not ...string) {
	h.t.Helper()
	h.waitPrompts(i + 1)
	for _, w := range not {
		if strings.Contains(h.sent(i), w) {
			h.t.Errorf("prompt %d contains %q:\n%s", i, w, h.sent(i))
		}
	}
}

func TestHandoffAcrossRestart(t *testing.T) {
	h, hive, _ := handoffDaemon(t, nil)
	h.agentSaves(noteContent)
	h.start()
	h.work()
	// The prompt is editable while the runner is up.
	hive.set(func() { hive.prompt = "edited live " + handoffMarker })
	h.drained()
	h.requireSent(1, "edited live")
	if got := readFile(t, h.hookLog); got != "prompt_done ok\nprompt_done ok\n" {
		t.Fatalf("prompt_done must run for the handoff turn before drained; got %q", got)
	}
	if hive.note() != noteContent || len(h.prompts()) != 2 {
		t.Fatalf("note %q after %d prompts", hive.note(), len(h.prompts()))
	}
	h.deliverFrom("q.msg", "x", 2, "a", "agent", "queued-message")
	h.waitSaved("queued-message")
	h.sigterm(5 * time.Second)
	if hive.note() != noteContent {
		t.Fatal("a stop must keep the note")
	}

	// The resume turn starts by itself; the saved message follows.
	h.start()
	h.waitPrompts(4)
	h.requireSent(2, resumeMarker, "## Handoff Note", hive.updatedAt(), noteContent)
	h.requireNotSent(2, "queued-message")
	h.requireSent(3, "queued-message")
	h.requireNotSent(3, resumeMarker)
	if got := hive.calls(); got != "PUT DELETE" {
		t.Fatalf("hive calls %q", got)
	}
	h.sigterm(5 * time.Second)

	// Nothing to resume now.
	h.start()
	h.work()
	h.requireNotSent(4, resumeMarker, noteContent)
	h.sigterm(5 * time.Second)
}

func TestHandoffFallback(t *testing.T) {
	h, hive, _ := handoffDaemon(t, nil)
	h.fallsBackTo("FALLBACK-NOTE")
	h.start()
	h.work()
	h.drained()
	if hive.note() != "FALLBACK-NOTE" {
		t.Fatalf("stored %q", hive.note())
	}
	h.sigterm(5 * time.Second)
}

func TestHandoffWithoutUsableFallbackStoresNothing(t *testing.T) {
	h, hive, _ := handoffDaemon(t, nil)
	h.fallsBackTo("")
	h.start()
	h.work()
	h.drained()
	if got := hive.calls(); got != "" {
		t.Fatalf("hive calls %q", got)
	}
	h.sigterm(5 * time.Second)
}

func TestHandoffFailuresDoNotBlockDrained(t *testing.T) {
	t.Run("turn fails", func(t *testing.T) {
		h, hive, _ := handoffDaemon(t, nil)
		h.start()
		h.work()
		h.failTurns(true)
		h.drained()
		if hive.note() != "" {
			t.Fatalf("stored %q", hive.note())
		}
		h.sigterm(5 * time.Second)
	})
	t.Run("turn hangs", func(t *testing.T) {
		h, hive, _ := handoffDaemon(t, map[string]string{"ADJUTANT_HANDOFF_TIMEOUT": "300ms"})
		h.start()
		h.work()
		h.hold()
		h.drained()
		if hive.note() != "" {
			t.Fatalf("stored %q", hive.note())
		}
		h.release()
		h.sigterm(5 * time.Second)
	})
	t.Run("hive down", func(t *testing.T) {
		h, hive, _ := handoffDaemon(t, nil)
		h.start()
		h.work()
		hive.Close()
		h.drained()
		h.sigterm(5 * time.Second)
	})
}

func TestNoHandoffTurn(t *testing.T) {
	t.Run("no turns since boot", func(t *testing.T) {
		h, hive, _ := handoffDaemon(t, nil)
		h.start()
		h.drained()
		if len(h.prompts()) != 0 || hive.calls() != "" {
			t.Fatalf("%d prompts, hive calls %q", len(h.prompts()), hive.calls())
		}
		h.sigterm(5 * time.Second)
	})
	t.Run("disabled", func(t *testing.T) {
		h, hive, _ := handoffDaemon(t, map[string]string{"ADJUTANT_HANDOFF_TIMEOUT": "0s"})
		h.start()
		h.work()
		h.drained()
		if len(h.prompts()) != 1 || hive.calls() != "" {
			t.Fatalf("%d prompts, hive calls %q", len(h.prompts()), hive.calls())
		}
		h.sigterm(5 * time.Second)
	})
	t.Run("old hive", func(t *testing.T) {
		h, hive, logs := handoffDaemon(t, nil)
		hive.legacy = true
		h.start()
		h.work()
		for range 2 {
			h.drained()
			h.requireDrain("running", "--cancel")
		}
		h.work()
		if len(h.prompts()) != 2 {
			t.Fatalf("%d prompts", len(h.prompts()))
		}
		h.requireNotSent(1, "cancelled")
		if n := strings.Count(logs.String(), "does not bind handoff notes"); n != 1 {
			t.Fatalf("logged %d times, want once", n)
		}
		h.sigterm(5 * time.Second)
	})
}

func TestNoteIsClearedWhenWorkResumes(t *testing.T) {
	t.Run("cancel", func(t *testing.T) {
		h, hive, _ := handoffDaemon(t, nil)
		h.agentSaves(noteContent)
		h.start()
		h.work()
		h.drained()
		h.requireDrain("running", "--cancel")
		// The agent saved it with the save_handoff tool: the runner's Put
		// receipt names it, so it is removed.
		h.waitFor("note removal", func() bool { return hive.note() == "" })
		h.work()
		h.requireSent(2, "restart announced earlier was cancelled", "some-work")
		// The next drain writes a new note.
		h.drained()
		if hive.note() != noteContent {
			t.Fatal("no note from the second drain")
		}
		h.sigterm(5 * time.Second)
	})
	t.Run("auto-resume", func(t *testing.T) {
		h, hive, _ := handoffDaemon(t, map[string]string{"ADJUTANT_DRAIN_IDLE_TIMEOUT": "500ms"})
		h.agentSaves(noteContent)
		h.start()
		h.work()
		h.drained()
		h.waitStatus("running")
		h.waitFor("note removal", func() bool { return hive.note() == "" })
		h.sigterm(5 * time.Second)
	})
	t.Run("cancel mid-turn", func(t *testing.T) {
		h, hive, _ := handoffDaemon(t, nil)
		h.agentSaves(noteContent)
		h.start()
		h.work()
		h.hold() // after the agent saved its note, before its turn ends
		h.requireDrainStarted()
		h.waitFor("note", func() bool { return hive.note() != "" })
		h.requireDrain("running", "--cancel")
		// The save_handoff tool's Put receipt names the note: it is
		// removed by that exact version although the turn is still running.
		h.waitFor("note removal", func() bool { return hive.note() == "" })
		h.release()
		h.work()
		h.sigterm(5 * time.Second)
	})
}

func TestFailedResumeKeepsNoteAndIsBounded(t *testing.T) {
	h, hive, _ := handoffDaemon(t, nil)
	hive.put(noteContent)
	h.failTurns(true)
	for boot := 1; boot <= 3; boot++ {
		h.start()
		h.waitFor("failed resume turn", func() bool { return h.turnsDone() == boot })
		h.requireSent(boot-1, resumeMarker, noteContent)
		h.sigterm(5 * time.Second)
	}
	h.failTurns(false)
	h.start()
	h.work()
	h.requireNotSent(3, resumeMarker, noteContent)
	if hive.calls() != "PUT" || hive.note() != noteContent {
		t.Fatalf("a note that was never resumed must be kept; hive calls %q", hive.calls())
	}
	h.sigterm(5 * time.Second)
}

func TestNextTurnRetriesFailedResume(t *testing.T) {
	h, hive, _ := handoffDaemon(t, nil)
	hive.put(noteContent)
	h.failTurns(true)
	h.start()
	h.waitFor("failed resume turn", func() bool { return h.turnsDone() == 1 })
	h.drained() // keeps the note and starts no turn
	h.requireDrain("running", "--cancel")
	if hive.note() != noteContent || len(h.prompts()) != 1 {
		t.Fatalf("note %q, %d prompts", hive.note(), len(h.prompts()))
	}
	h.failTurns(false)
	h.work()
	h.requireSent(1, resumeMarker, noteContent, "some-work")
	h.waitFor("note removal", func() bool { return hive.note() == "" })
	h.sigterm(5 * time.Second)
}

// The used note is removed by its version before the new handoff turn writes one.
func TestDrainDuringResumeTurn(t *testing.T) {
	h, hive, _ := handoffDaemon(t, nil)
	hive.put("old note")
	h.agentSaves(noteContent)
	h.hold()
	h.start()
	h.waitPrompts(1)
	h.requireDrainStarted()
	h.release()
	h.waitStatus("drained")
	if got := hive.calls(); got != "PUT DELETE PUT" || hive.note() != noteContent {
		t.Fatalf("hive calls %q, note %q", got, hive.note())
	}
	h.sigterm(5 * time.Second)
}

func TestUsedNoteIsNotResumedWhenDeleteFails(t *testing.T) {
	h, hive, _ := handoffDaemon(t, nil)
	hive.put(noteContent)
	hive.set(func() { hive.refuseDelete = true })
	h.start()
	h.waitFor("resume turn", func() bool { return h.turnsDone() == 1 })
	h.waitFor("delete attempt", func() bool { return hive.calls() == "PUT DELETE" })
	h.sigterm(5 * time.Second)
	h.start()
	h.work()
	h.requireNotSent(1, resumeMarker, noteContent)
	h.sigterm(5 * time.Second)
}

// Provisioning refreshes after the resume must not bring the note back.
func TestRefreshDoesNotBringNoteBack(t *testing.T) {
	h, hive, _ := handoffDaemon(t, refreshEnv)
	hive.put(noteContent)
	hive.set(func() { hive.sticky = noteContent })
	h.start()
	h.waitFor("resume turn", func() bool { return h.turnsDone() == 1 })
	h.waitFor("note removal", func() bool { return hive.note() == "" })
	i := h.forceRefresh()
	h.requireNotSent(i, "## Handoff Note", noteContent)
	h.sigterm(5 * time.Second)
}

func TestWorkerIgnoresHandoffNote(t *testing.T) {
	h, hive, _ := handoffDaemon(t, nil)
	hive.put(noteContent)
	h.runWorkerTurn()
	h.requireNotSent(0, resumeMarker, noteContent)
	if hive.calls() != "PUT" {
		t.Fatalf("hive calls %q", hive.calls())
	}
	if _, err := os.Stat(filepath.Join(h.state, "handoff-resume.json")); err == nil {
		t.Fatal("worker wrote resume state")
	}
}

func (h *daemonHarness) waitDiscardMarker() {
	h.t.Helper()
	h.waitFor("discard marker", func() bool {
		data, _ := os.ReadFile(filepath.Join(h.state, "handoff-resume.json"))
		return strings.Contains(string(data), `"discard_pending":true`)
	})
}

// bashEnvValue returns the value of key in the bash tool's saved environment.
func (h *daemonHarness) bashEnvValue(key string) (string, bool) {
	h.t.Helper()
	data, err := os.ReadFile(filepath.Join(h.state, "bash.env"))
	if err != nil {
		h.t.Fatalf("no bash environment saved: %v", err)
	}
	for _, line := range strings.Split(string(data), "\n") {
		if v, ok := strings.CutPrefix(line, key+"="); ok {
			return v, true
		}
	}
	return "", false
}

func (h *daemonHarness) envTurn() {
	h.t.Helper()
	_ = os.Remove(filepath.Join(h.state, "bash.env"))
	n := h.turnsDone()
	h.deliver(fmt.Sprintf("env%d.msg", n), "ENV-TOOL")
	h.waitFor("env turn", func() bool { return h.turnsDone() == n+1 })
}

// The writer proof stays runner-side: no bash command sees it, not in an
// ordinary turn, not during an authorized handoff turn, not inherited from the
// runner's own environment and not after a revocation.
func TestHandoffProofOnlyInTheHandoffTurn(t *testing.T) {
	const inherited = "inherited-sentinel-proof"
	t.Setenv("HIVE_HANDOFF_CONTEXT_REF", inherited)
	h, hive, _ := handoffDaemon(t, refreshEnv)
	hive.set(func() { hive.prompt = handoffMarker + " ENV-TOOL" })
	h.fallsBackTo("compacted")
	h.start()

	h.envTurn()
	if v, ok := h.bashEnvValue("HIVE_HANDOFF_CONTEXT_REF"); ok {
		t.Fatalf("ordinary turn got a proof %q", v)
	}

	_ = os.Remove(filepath.Join(h.state, "bash.env"))
	h.drained()
	if v, ok := h.bashEnvValue("HIVE_HANDOFF_CONTEXT_REF"); ok {
		t.Fatalf("bash during the authorized handoff turn got a proof %q", v)
	}
	h.requireDrain("running", "--cancel")

	h.envTurn()
	if v, ok := h.bashEnvValue("HIVE_HANDOFF_CONTEXT_REF"); ok {
		t.Fatalf("turn after the handoff turn got a proof %q", v)
	}

	hive.set(func() { forbidAgent(hive) })
	h.forceRefresh()
	hive.set(func() { hive.provStatus = 0 })
	h.envTurn()
	if v, ok := h.bashEnvValue("HIVE_HANDOFF_CONTEXT_REF"); ok {
		t.Fatalf("turn after the revocation got a proof %q", v)
	}
	h.sigterm(5 * time.Second)
}

// A revocation turns handoff writes off for the rest of the boot: once Hive
// grants access again, a later drain writes no note, neither the agent's
// (save_handoff) nor a fallback.
func TestRevocationDisablesHandoffWritesForTheBoot(t *testing.T) {
	h, hive, _ := handoffDaemon(t, refreshEnv)
	h.agentSaves(noteContent)
	h.fallsBackTo("FALLBACK-NOTE")
	h.start()
	h.work()

	hive.set(func() { forbidAgent(hive) })
	h.forceRefresh()
	hive.set(func() { hive.provStatus = 0 }) // access restored
	h.forceRefresh()

	h.drained()
	if got := hive.calls(); strings.Contains(got, "PUT") {
		t.Fatalf("hive calls %q after a revocation, want no PUT", got)
	}
	if got := hive.note(); got != "" {
		t.Fatalf("note %q written after a revocation", got)
	}
	h.sigterm(5 * time.Second)
}
