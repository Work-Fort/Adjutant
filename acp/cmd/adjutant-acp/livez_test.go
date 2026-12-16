// SPDX-License-Identifier: Apache-2.0

package main

import (
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Work-Fort/Adjutant/acp/internal/config"
	"github.com/Work-Fort/Adjutant/acp/internal/drain"
)

// livezAddr returns a free address for ADJUTANT_HEALTH_ADDR.
func livezAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().String()
}

// getLivez returns the body of /livez on the runner's address, or "" without an
// answer. It fails if the status code does not fit.
func getLivez(t *testing.T) string {
	t.Helper()
	client := http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	resp, err := client.Get("http://" + os.Getenv("ADJUTANT_HEALTH_ADDR") + "/livez")
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if (resp.StatusCode == http.StatusOK) != (string(body) == "ok") {
		t.Fatalf("%d %q", resp.StatusCode, body)
	}
	return string(body)
}

func requireLivez(t *testing.T, want string) {
	t.Helper()
	if got := getLivez(t); got != want {
		t.Fatalf("livez %q, want %q", got, want)
	}
}

// setStuckAfter replaces the limit. Call it before newDaemon, whose cleanup
// stops the runner first.
func setStuckAfter(t *testing.T, d time.Duration) {
	saved := stuckAfter
	stuckAfter = func(config.Config) time.Duration { return d }
	t.Cleanup(func() { stuckAfter = saved })
}

// burnCPU keeps every CPU busy until the test ends.
func burnCPU(t *testing.T) {
	var stop atomic.Bool
	var wg sync.WaitGroup
	for range 4 * runtime.GOMAXPROCS(0) {
		wg.Go(func() {
			for !stop.Load() {
			}
		})
	}
	t.Cleanup(func() { stop.Store(true); wg.Wait() })
}

func TestLivezDuringLongTurnUnderLoad(t *testing.T) {
	// The checks below are slow on a busy machine: the idle timeout must not end the turn first.
	h := startDaemon(t, map[string]string{"ADJUTANT_HEALTH_ADDR": livezAddr(t), "ADJUTANT_IDLE_TURN_TIMEOUT": "5m"})
	requireLivez(t, "ok")
	h.hold()
	h.deliver("1.msg", "[#x#1] a (agent): build")
	h.waitPrompts(1)
	burnCPU(t)
	for range 20 {
		requireLivez(t, "ok")
		time.Sleep(50 * time.Millisecond)
	}
	if h.turnsDone() != 0 {
		t.Fatal("the turn ended early")
	}
}

func TestLivezStuckLoop(t *testing.T) {
	setStuckAfter(t, time.Second)
	h := startDaemon(t, map[string]string{"ADJUTANT_HEALTH_ADDR": livezAddr(t)})
	h.work()
	h.waitFor("the end of the turn", func() bool { return getLivez(t) == "ok" })
	time.Sleep(1500 * time.Millisecond)
	requireLivez(t, "ok") // waiting for a message

	h.hold()
	h.deliver("1.msg", "[#x#1] a (agent): hang")
	h.waitFor("stuck", func() bool { return getLivez(t) == "stuck" })
	h.release()
	h.waitFor("ok", func() bool { return getLivez(t) == "ok" })

	h.requireDrainStarted()
	h.waitStatus("drained")
	time.Sleep(1500 * time.Millisecond)
	requireLivez(t, "ok")
}

// The endpoint answers before the runner has its configuration from Hive.
func TestLivezWhileWaitingForHive(t *testing.T) {
	asked, answer := make(chan struct{}, 100), make(chan struct{})
	hive := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		asked <- struct{}{}
		<-answer
		http.NotFound(w, nil)
	}))
	defer hive.Close()
	defer close(answer)
	h := newDaemon(t, map[string]string{
		"HIVE_URL": hive.URL, "HIVE_TOKEN": "", "ADJUTANT_HIVE_RETRY_INTERVAL": "10ms", "ADJUTANT_HEALTH_ADDR": livezAddr(t),
	})
	h.launch()
	<-asked
	requireLivez(t, "ok")
}

func TestLivezAddressInUse(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	h := startDaemon(t, map[string]string{"ADJUTANT_HEALTH_ADDR": ln.Addr().String()})
	h.work()
	h.sigterm(5 * time.Second)
}

func TestLivezWhileWaitingForSignIn(t *testing.T) {
	sentinel := filepath.Join(t.TempDir(), "login")
	h := newDaemon(t, map[string]string{
		"ADJUTANT_AUTH_SENTINEL": sentinel, "ADJUTANT_AUTH_POLL_INTERVAL": "10ms", "ADJUTANT_HEALTH_ADDR": livezAddr(t),
	})
	h.launch()
	h.waitFor("an answer", func() bool { return getLivez(t) == "ok" })
	h.waitFor("the sign-in wait", func() bool { _, out, _ := drainCLI("--status", "--json"); return strings.Contains(out, `"sign_in"`) })
	requireLivez(t, "ok")
	if err := os.WriteFile(sentinel, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	h.waitHealth("")
	requireLivez(t, "ok")
}

func TestProfileWithoutSignInFileIsAwaitingSignIn(t *testing.T) {
	share := t.TempDir()
	for _, tc := range []struct {
		name  string
		setup func() error
		want  bool
	}{
		{"not mounted", func() error { return nil }, false},
		{"no file", func() error { return os.Mkdir(filepath.Join(share, "claude"), 0o700) }, true},
		{"empty file", func() error {
			return os.WriteFile(filepath.Join(share, "claude", ".credentials.json"), nil, 0o600)
		}, true},
	} {
		if err := tc.setup(); err != nil {
			t.Fatal(err)
		}
		cfg := config.Config{AuthShareDir: share}
		err := cfg.ApplyProfile(&config.Profile{Harness: config.HarnessClaude, CredentialRef: "claude"})
		if err == nil || errors.Is(err, drain.ErrNoSignIn) != tc.want {
			t.Errorf("%s: %v, want awaiting sign-in %t", tc.name, err, tc.want)
		}
	}
}

func TestLivezNotServedByWorkers(t *testing.T) {
	addr := livezAddr(t)
	h := newWorkerHarness(t, "slow", map[string]string{"ADJUTANT_HEALTH_ADDR": addr})
	exit := make(chan int, 1)
	go func() { exit <- runWithArgs(t, "--work-item", "wi_e2e") }()
	for readLog(t, h.promptLog) == "" {
		time.Sleep(10 * time.Millisecond)
	}
	requireLivez(t, "") // during a turn
	<-exit
}

func TestStuckAfter(t *testing.T) {
	for _, tc := range []struct {
		cfg  config.Config
		want time.Duration
	}{
		{config.Config{PromptTimeout: 15 * time.Minute, HandoffTimeout: 2 * time.Minute}, 45 * time.Minute},
		{config.Config{PromptTimeout: 3 * time.Hour}, 210 * time.Minute},
		{config.Config{PromptTimeout: time.Minute, HandoffTimeout: time.Hour}, 90 * time.Minute},
	} {
		if got := stuckAfter(tc.cfg); got != tc.want {
			t.Errorf("%s, want %s", got, tc.want)
		}
	}
}
