// SPDX-License-Identifier: Apache-2.0

package livez

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Work-Fort/Adjutant/openai/internal/drain"
)

func get(m *Monitor, method, path string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	m.handler().ServeHTTP(w, httptest.NewRequest(method, path, nil))
	return w
}

// require checks the answer; want is "ok" or the reason of a 503.
func require(t *testing.T, m *Monitor, want string) {
	t.Helper()
	code := http.StatusServiceUnavailable
	if want == "ok" {
		code = http.StatusOK
	}
	if w := get(m, http.MethodGet, "/livez"); w.Code != code || w.Body.String() != want {
		t.Fatalf("%d %q, want %d %q", w.Code, w.Body.String(), code, want)
	}
}

func newMonitor() (*Monitor, *drain.Controller) {
	m, ctl := &Monitor{}, drain.NewController(drain.Options{})
	m.SetController(ctl)
	m.SetStuckAfter(time.Hour)
	return m, ctl
}

func TestMethodsAndPaths(t *testing.T) {
	m := &Monitor{}
	for _, tc := range []struct {
		method, path string
		code         int
	}{
		{http.MethodGet, "/livez", 200},
		{http.MethodHead, "/livez", 200},
		{http.MethodPost, "/livez", 405},
		{http.MethodDelete, "/livez", 405},
		{http.MethodOptions, "/livez", 405},
		{http.MethodGet, "/", 404},
		{http.MethodGet, "/livez/x", 404},
	} {
		if w := get(m, tc.method, tc.path); w.Code != tc.code {
			t.Errorf("%s %s: %d, want %d", tc.method, tc.path, w.Code, tc.code)
		}
	}
}

func TestStartFailedLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, ctl := newMonitor()
		time.Sleep(24 * time.Hour)
		require(t, m, "ok") // starting

		fail := func() { ctl.SetBoot(drain.Boot{Error: "secret detail"}) }
		fail()
		for range 9 { // the runner's own retries do not restart the time
			time.Sleep(30 * time.Second)
			fail()
		}
		time.Sleep(30*time.Second - 1)
		require(t, m, "ok")
		time.Sleep(1)
		require(t, m, "start_failed")
		ctl.SetBoot(drain.Boot{Ready: true})
		require(t, m, "ok")

		// A later session: the time before it, unhealthy for another reason,
		// does not count.
		for range 3 {
			ctl.PromptFailed(drain.ReasonPromptFailed, "e")
		}
		time.Sleep(time.Hour)
		require(t, m, "ok")
		ctl.StartFailed(drain.ReasonStartFailed, "e")
		time.Sleep(StartFailedLimit - 1)
		require(t, m, "ok")
		time.Sleep(1)
		require(t, m, "start_failed")

		// A session that starts is a break, although no turn completed yet.
		ctl.SetBoot(drain.Boot{Ready: true})
		time.Sleep(time.Hour)
		require(t, m, "ok")

		// So is another reason.
		ctl.StartFailed(drain.ReasonStartFailed, "e")
		time.Sleep(4 * time.Minute)
		ctl.StartFailed(drain.ReasonSignIn, "e")
		ctl.StartFailed(drain.ReasonStartFailed, "e")
		time.Sleep(4 * time.Minute)
		require(t, m, "ok")
	})
}

func TestOtherReasonsAreOK(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, reason := range []drain.Reason{drain.ReasonSignIn, drain.ReasonProviderLimit, drain.ReasonPromptFailed} {
			m, ctl := newMonitor()
			ctl.SetBoot(drain.Boot{Ready: true})
			for range 3 {
				ctl.PromptFailed(reason, "e")
			}
			if _, h := ctl.Report(); h.Healthy {
				t.Fatalf("%s: healthy", reason)
			}
			time.Sleep(time.Hour)
			require(t, m, "ok")

			m, ctl = newMonitor()
			ctl.SetBoot(drain.Boot{Error: "e", Reason: reason})
			time.Sleep(time.Hour)
			require(t, m, "ok")
		}

		m, ctl := newMonitor()
		ctl.SetBoot(drain.Boot{Error: "e", AwaitingSignIn: true})
		time.Sleep(time.Hour)
		require(t, m, "ok")
	})
}

// A drain pauses the attempts to start the agent.
func TestDrainWhileStartFails(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, ctl := newMonitor()
		ctl.SetBoot(drain.Boot{Error: "e"})
		time.Sleep(time.Hour)
		require(t, m, "start_failed")

		ctl.Request()
		require(t, m, "ok")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go ctl.Hold(ctx, func() error { return nil })
		synctest.Wait()
		if s, _ := ctl.Status(); s != drain.Drained {
			t.Fatalf("state %s", s)
		}
		time.Sleep(time.Hour)
		require(t, m, "ok")

		ctl.Cancel()
		time.Sleep(StartFailedLimit - 1)
		require(t, m, "ok")
		time.Sleep(1)
		require(t, m, "start_failed")
	})
}

func TestStuck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, ctl := newMonitor()
		ctl.SetBoot(drain.Boot{Ready: true})
		time.Sleep(24 * time.Hour)
		require(t, m, "ok") // the main loop has not begun

		for range 10 { // a long turn of many steps
			m.Progress()
			time.Sleep(time.Hour - 1)
			require(t, m, "ok")
		}
		time.Sleep(1)
		require(t, m, "stuck")
		ctl.Request() // a drain waits for the stuck turn for ever
		require(t, m, "stuck")
		m.Progress()
		require(t, m, "ok")
		m.Idle()
		time.Sleep(24 * time.Hour)
		require(t, m, "ok")
	})
}

func TestServe(t *testing.T) {
	var logs []string
	logf := func(format string, args ...any) { logs = append(logs, fmt.Sprintf(format, args...)) }
	if s := Serve("", &Monitor{}, logf); s != nil || len(logs) != 0 {
		t.Fatalf("no address: server %v, logs %q", s, logs)
	}

	ln, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	for _, addr := range []string{":" + port, port, "nonsense"} {
		logs = nil
		s := Serve(addr, &Monitor{}, logf)
		s.Close() // safe on nil
		if s != nil || len(logs) != 1 || !strings.Contains(logs[0], "unavailable") {
			t.Fatalf("%s: server %v, logs %q", addr, s, logs)
		}
	}
	ln.Close()

	s := Serve(":"+port, &Monitor{}, func(string, ...any) {})
	if s == nil {
		t.Fatal("no server")
	}
	defer s.Close()
	resp, err := http.Get("http://127.0.0.1:" + port + "/livez")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if body, _ := io.ReadAll(resp.Body); resp.StatusCode != 200 || string(body) != "ok" {
		t.Fatalf("%d %q", resp.StatusCode, body)
	}

	// Not only loopback.
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range addrs {
		ipNet, ok := a.(*net.IPNet)
		if !ok || ipNet.IP.IsLoopback() || ipNet.IP.To4() == nil {
			continue
		}
		conn, err := net.DialTimeout("tcp", net.JoinHostPort(ipNet.IP.String(), port), 5*time.Second)
		if err != nil {
			t.Fatal(errors.Join(errors.New("not reachable on the network address"), err))
		}
		conn.Close()
	}
}
