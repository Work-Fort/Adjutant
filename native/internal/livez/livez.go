// SPDX-License-Identifier: Apache-2.0

// Package livez serves GET /livez, which fails only when a restart of the
// runner could help. There is no authentication, so an answer is one word.
package livez

import (
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/Work-Fort/Adjutant/native/internal/drain"
)

const (
	// AddrEnv names the listen address variable; unset means no endpoint.
	AddrEnv = "ADJUTANT_HEALTH_ADDR"

	// StartFailedLimit is how long starting the agent must keep failing. The
	// runner's own retries come first.
	StartFailedLimit = 5 * time.Minute
	// StuckMargin is added to the longest time limit of one step of the main
	// loop. It covers the work between those limits on an overloaded VM.
	StuckMargin = 30 * time.Minute

	// Answers.
	bodyOK          = "ok"
	bodyStartFailed = string(drain.ReasonStartFailed)
	bodyStuck       = "stuck"

	ioTimeout      = 5 * time.Second
	maxHeaderBytes = 4 << 10
)

// Monitor knows whether a restart could help. Its methods are safe for
// concurrent use and never block: a check must not wait for a busy runner.
// The zero value reports ok.
type Monitor struct {
	ctl        atomic.Pointer[drain.Controller]
	stuckAfter atomic.Int64
	progress   atomic.Pointer[time.Time] // nil while the main loop may wait
}

// SetController sets the source of start failures.
func (m *Monitor) SetController(ctl *drain.Controller) { m.ctl.Store(ctl) }

// SetStuckAfter sets how long the main loop may go without Progress. Call it
// before the first Progress.
func (m *Monitor) SetStuckAfter(d time.Duration) { m.stuckAfter.Store(int64(d)) }

// Progress records that the main loop begins another step.
func (m *Monitor) Progress() {
	now := time.Now()
	m.progress.Store(&now)
}

// Idle records that the main loop waits for something that can take any time,
// such as a message. It ends with the next Progress.
func (m *Monitor) Idle() { m.progress.Store(nil) }

// check returns the status code and body for now.
func (m *Monitor) check() (int, string) {
	if p := m.progress.Load(); p != nil && time.Since(*p) >= time.Duration(m.stuckAfter.Load()) {
		return http.StatusServiceUnavailable, bodyStuck
	}
	if ctl := m.ctl.Load(); ctl != nil {
		if since, failing := ctl.StartFailingSince(); failing && time.Since(since) >= StartFailedLimit {
			return http.StatusServiceUnavailable, bodyStartFailed
		}
	}
	return http.StatusOK, bodyOK
}

func (m *Monitor) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /livez", func(w http.ResponseWriter, _ *http.Request) { // also HEAD
		code, body := m.check()
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(code)
		_, _ = io.WriteString(w, body)
	})
	return mux
}

// Server serves a Monitor.
type Server struct {
	http *http.Server
}

// Serve listens on addr, for example ":17990" for all interfaces. It returns
// nil if addr is empty or cannot be used: the runner works without it.
func Serve(addr string, m *Monitor, logf func(string, ...any)) *Server {
	if addr == "" {
		return nil
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		logf("health endpoint unavailable (%s=%q): %v", AddrEnv, addr, err)
		return nil
	}
	s := &Server{http: &http.Server{
		Handler:                      m.handler(),
		ReadTimeout:                  ioTimeout,
		WriteTimeout:                 ioTimeout,
		IdleTimeout:                  ioTimeout,
		MaxHeaderBytes:               maxHeaderBytes,
		DisableGeneralOptionsHandler: true,
		ErrorLog:                     log.New(io.Discard, "", 0), // clients must not fill the log
	}}
	go func() {
		if err := s.http.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
			logf("health endpoint stopped: %v", err)
		}
	}()
	logf("health endpoint listening on %s", ln.Addr())
	return s
}

// Close stops the server. It is safe on a nil Server.
func (s *Server) Close() {
	if s != nil {
		_ = s.http.Close()
	}
}
