// SPDX-License-Identifier: Apache-2.0

package main

import (
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Work-Fort/Adjutant/native/internal/config"
	"github.com/Work-Fort/Adjutant/native/internal/drain"
)

// newLivezDaemon binds the mock provider first so it cannot reuse the
// health port when we release it for the runner.
func newLivezDaemon(t *testing.T, extraEnv map[string]string) *daemonHarness {
	t.Helper()
	h := newDaemon(t, extraEnv)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	t.Setenv("ADJUTANT_HEALTH_ADDR", ln.Addr().String())
	return h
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
	h := newLivezDaemon(t, nil)
	h.start()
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
	h := newLivezDaemon(t, nil)
	h.start()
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
	h := newLivezDaemon(t, map[string]string{
		"HIVE_URL": hive.URL, "HIVE_TOKEN": "", "ADJUTANT_HIVE_RETRY_INTERVAL": "10ms",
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

func TestProfileWithoutSecretIsAwaitingSignIn(t *testing.T) {
	secrets := t.TempDir()
	for ref, want := range map[string]bool{"missing": true, "../bad": false} {
		cfg := config.Config{SecretsDir: secrets}
		err := cfg.ApplyProfile(&config.Profile{Provider: "openai-compatible", CredentialRef: ref})
		if err == nil || errors.Is(err, drain.ErrNoSignIn) != want {
			t.Errorf("%s: %v, want awaiting sign-in %t", ref, err, want)
		}
	}
}

func TestLivezNotServedByWorkersAndOneShotRuns(t *testing.T) {
	h := newLivezDaemon(t, nil)
	h.becomeWorker()
	h.hold()
	h.start()
	h.waitPrompts(1)
	requireLivez(t, "")
	h.sigterm(5 * time.Second)
	h.release()

	t.Setenv("FLOW_WORK_ITEM_ID", "")
	h.hold()
	exit := make(chan int, 1)
	go func() { exit <- run([]string{"--prompt-file", "-"}, strings.NewReader("hello"), io.Discard) }()
	h.waitPrompts(2)
	requireLivez(t, "")
	h.release()
	if code := <-exit; code != 0 {
		t.Fatalf("exit code %d", code)
	}
}

func TestStuckAfter(t *testing.T) {
	for _, tc := range []struct {
		cfg  config.Config
		want time.Duration
	}{
		{config.Config{LLMMaxRetries: 4, LLMRetryMaxDelay: time.Minute, BashTimeout: 2 * time.Minute}, 85 * time.Minute},
		{config.Config{LLMMaxRetries: 0}, 41 * time.Minute},
		{config.Config{BashTimeout: 2 * time.Hour}, 150 * time.Minute},
	} {
		if got := stuckAfter(tc.cfg); got != tc.want {
			t.Errorf("%s, want %s", got, tc.want)
		}
	}
}
