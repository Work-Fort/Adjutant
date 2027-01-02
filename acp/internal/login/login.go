// SPDX-License-Identifier: Apache-2.0

// Package login runs a provider's own, unmodified login program for the
// keeper: in a private temporary home, on pipes, in its own process group.
// It finds the sign-in link, writes the user's answer once and returns the
// sign-in file the program leaves.
//
// Errors carry fixed texts only. Program output, the link, the answer and the
// file content never appear in an error.
package login

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Work-Fort/Adjutant/acp/internal/spawn"
)

// HomePrefix starts the name of every temporary home; CleanUp only touches
// folders with it.
const HomePrefix = "adjutant-login-"

const (
	defaultLinkTimeout = time.Minute
	defaultTimeout     = 10 * time.Minute
	exitGrace          = 500 * time.Millisecond
)

// termGrace is how long Close waits after TERM before KILL.
var termGrace = 2 * time.Second

// Options configures Start.
type Options struct {
	Kind        Kind
	Program     string        // path of the login program (claude, agy)
	TempParent  string        // folder for temporary homes
	LinkTimeout time.Duration // wait for the link (default 1 minute)
	Timeout     time.Duration // whole login (default 10 minutes)
}

// Session is one running login program.
type Session struct {
	spec  spec
	home  string
	cmd   *exec.Cmd
	stdin interface {
		Write([]byte) (int, error)
		Close() error
	}
	rd      *os.File
	linkTO  time.Duration
	timeout time.Duration
	started time.Time

	mu       sync.Mutex
	buf      []byte
	changed  chan struct{}
	exited   bool
	exitCode int
	closed   bool
	link     string
	code     string
	answered bool

	readerDone chan struct{}
	exitedCh   chan struct{}
	closeOnce  sync.Once
	closeDone  chan struct{}
}

// Start creates a private home and starts the login program in it. The
// session ends (like Close) when ctx ends.
func Start(ctx context.Context, o Options) (*Session, error) {
	sp, ok := kinds[o.Kind]
	if !ok {
		return nil, ErrProgramMissing
	}
	if err := ctx.Err(); err != nil {
		return nil, ctxErr(err)
	}
	prog, err := filepath.Abs(o.Program)
	if st, serr := os.Stat(prog); o.Program == "" || err != nil || serr != nil || st.IsDir() || st.Mode()&0o111 == 0 {
		return nil, ErrProgramMissing
	}
	if o.TempParent == "" || os.MkdirAll(o.TempParent, 0o700) != nil {
		return nil, ErrProgramFailed
	}
	home, err := os.MkdirTemp(o.TempParent, HomePrefix)
	if err != nil {
		return nil, ErrProgramFailed
	}
	if home, err = filepath.Abs(home); err != nil {
		return nil, ErrProgramFailed
	}
	fail := func() (*Session, error) { _ = os.RemoveAll(home); return nil, ErrProgramFailed }
	for _, d := range []string{"run", "tmp", ".config", ".cache", ".local/share", ".local/state", ".claude"} {
		if os.MkdirAll(filepath.Join(home, d), 0o700) != nil {
			return fail()
		}
	}
	if sp.prepare != nil && sp.prepare(home) != nil {
		return fail()
	}

	rd, wr, err := os.Pipe()
	if err != nil {
		return fail()
	}
	cmd := spawn.Tool(context.Background(), prog, sp.args, spawn.Options{Dir: home, Environ: append(buildEnv(home, os.Environ()), sp.env...)})
	cmd.Stdout, cmd.Stderr = wr, wr
	in, err := cmd.StdinPipe()
	if err != nil {
		rd.Close()
		wr.Close()
		return fail()
	}
	if cmd.Start() != nil {
		rd.Close()
		wr.Close()
		return fail()
	}
	wr.Close()

	s := &Session{
		spec: sp, home: home, cmd: cmd, stdin: in, rd: rd,
		linkTO: orDefault(o.LinkTimeout, defaultLinkTimeout), timeout: orDefault(o.Timeout, defaultTimeout),
		started: time.Now(), changed: make(chan struct{}),
		readerDone: make(chan struct{}), exitedCh: make(chan struct{}), closeDone: make(chan struct{}),
	}
	go s.read()
	go s.wait()
	go func() {
		select {
		case <-ctx.Done():
			s.Close()
		case <-s.closeDone:
		}
	}()
	return s, nil
}

func orDefault(d, def time.Duration) time.Duration {
	if d <= 0 {
		return def
	}
	return d
}

// allowed environment variables of the parent.
var envAllow = []string{
	"PATH", "LANG", "LANGUAGE", "LC_ALL", "LC_CTYPE", "TZ",
	"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "ALL_PROXY",
	"http_proxy", "https_proxy", "no_proxy", "all_proxy",
	"SSL_CERT_FILE", "SSL_CERT_DIR", "NODE_EXTRA_CA_CERTS", "REQUESTS_CA_BUNDLE", "CURL_CA_BUNDLE",
}

func buildEnv(home string, parent []string) []string {
	var env []string
	for _, kv := range parent {
		k, _, _ := strings.Cut(kv, "=")
		for _, a := range envAllow {
			if k == a {
				env = append(env, kv)
				break
			}
		}
	}
	return append(env,
		"HOME="+home,
		"TERM=dumb",
		"TMPDIR="+filepath.Join(home, "tmp"), // deleted with the home
		"XDG_CONFIG_HOME="+filepath.Join(home, ".config"),
		"XDG_CACHE_HOME="+filepath.Join(home, ".cache"),
		"XDG_DATA_HOME="+filepath.Join(home, ".local/share"),
		"XDG_STATE_HOME="+filepath.Join(home, ".local/state"),
		"XDG_RUNTIME_DIR="+filepath.Join(home, "run"),
		"CLAUDE_CONFIG_DIR="+claudeConfigDir(home),
		"DBUS_SESSION_BUS_ADDRESS=unix:path=/nonexistent",
	)
}

func (s *Session) broadcastLocked() {
	close(s.changed)
	s.changed = make(chan struct{})
}

// read keeps the first 64 KiB of output and discards the rest (still draining
// the pipe so the program never blocks).
func (s *Session) read() {
	defer close(s.readerDone)
	tmp := make([]byte, 4096)
	for {
		n, err := s.rd.Read(tmp)
		if n > 0 {
			s.mu.Lock()
			if room := maxOutput - len(s.buf); room > 0 {
				s.buf = append(s.buf, tmp[:min(n, room)]...)
			}
			s.broadcastLocked()
			s.mu.Unlock()
		}
		if err != nil {
			return
		}
	}
}

func (s *Session) wait() {
	_ = s.cmd.Wait()
	s.mu.Lock()
	s.exited = true
	s.exitCode = s.cmd.ProcessState.ExitCode()
	s.broadcastLocked()
	s.mu.Unlock()
	close(s.exitedCh)
}

func ctxErr(err error) error {
	if errors.Is(err, context.DeadlineExceeded) {
		return ErrTimedOut
	}
	return ErrCancelled
}

// Link waits for the sign-in link and returns it.
func (s *Session) Link(ctx context.Context) (string, error) {
	timer := time.NewTimer(s.linkTO)
	defer timer.Stop()
	final := false
	for {
		s.mu.Lock()
		if s.link != "" {
			l := s.link
			s.mu.Unlock()
			return l, nil
		}
		closed, exited := s.closed, s.exited
		text := stripANSI(s.buf)
		link, found := findLink(text)
		ch := s.changed
		s.mu.Unlock()

		if found && !validLink(link, s.spec.hosts) {
			return "", ErrLinkRefused
		}
		code, codeOK := "", true
		if found && s.spec.codeRE != nil {
			code, codeOK = findCode(text, s.spec.codeRE)
		}
		if found && codeOK {
			s.mu.Lock()
			s.link, s.code = link, code
			s.mu.Unlock()
			return link, nil
		}
		if closed {
			return "", ErrCancelled
		}
		if exited {
			if final {
				return "", ErrEndedEarly
			}
			// Let the last output arrive, then look once more.
			select {
			case <-s.readerDone:
			case <-time.After(exitGrace):
			}
			final = true
			continue
		}
		select {
		case <-ch:
		case <-timer.C:
			return "", ErrNoLink
		case <-ctx.Done():
			return "", ctxErr(ctx.Err())
		}
	}
}

// UserCode is the one-time code that the user types on the link's page,
// once Link has returned; empty for a kind without one.
func (s *Session) UserCode() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.code
}

// NeedsAnswer tells whether the program waits for the user's answer.
func (s *Session) NeedsAnswer() bool { return s.spec.needsAnswer }

// Answer writes the user's answer (one line) to the program. Only once.
func (s *Session) Answer(answer string) error {
	a, ok := cleanAnswer(answer)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ErrCancelled
	}
	if !ok || s.answered || !s.spec.needsAnswer {
		return ErrAnswerRefused
	}
	s.answered = true
	if _, err := s.stdin.Write([]byte(a + "\n")); err != nil {
		return ErrEndedEarly
	}
	return nil
}

// Result waits for the program to end and returns the checked sign-in file.
func (s *Session) Result(ctx context.Context) ([]byte, error) {
	timer := time.NewTimer(max(0, s.timeout-time.Since(s.started)))
	defer timer.Stop()
	for {
		s.mu.Lock()
		closed, exited, code, ch := s.closed, s.exited, s.exitCode, s.changed
		s.mu.Unlock()
		if closed {
			return nil, ErrCancelled
		}
		if exited {
			if code != 0 {
				return nil, ErrProgramFailed
			}
			return s.readResult()
		}
		select {
		case <-ch:
		case <-timer.C:
			return nil, ErrTimedOut
		case <-ctx.Done():
			return nil, ctxErr(ctx.Err())
		}
	}
}

func (s *Session) readResult() ([]byte, error) {
	path := s.spec.resultPath(s.home)
	st, err := os.Lstat(path)
	if err != nil || !st.Mode().IsRegular() || st.Size() > maxResult {
		return nil, ErrNoSignIn
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, ErrNoSignIn
	}
	if s.spec.extract != nil {
		var ok bool
		if b, ok = s.spec.extract(b); !ok {
			return nil, ErrNoSignIn
		}
	}
	if !s.spec.check(b, time.Now()) {
		return nil, ErrNoSignIn
	}
	return b, nil
}

// Close ends the whole process group (TERM, then KILL) and deletes the
// temporary home. Safe to call twice and concurrently.
func (s *Session) Close() {
	s.closeOnce.Do(func() {
		defer close(s.closeDone)
		s.mu.Lock()
		s.closed = true
		s.broadcastLocked()
		s.mu.Unlock()

		pid := s.cmd.Process.Pid
		_ = syscall.Kill(-pid, syscall.SIGTERM)
		select {
		case <-s.exitedCh:
		case <-time.After(termGrace):
		}
		// Also children that outlive the leader or ignore TERM.
		_ = syscall.Kill(-pid, syscall.SIGKILL)
		<-s.exitedCh
		_ = s.stdin.Close()
		_ = s.rd.Close()
		<-s.readerDone
		_ = os.RemoveAll(s.home)
	})
	<-s.closeDone
}

// CleanUp deletes homes a killed keeper left in parent. It only touches
// folders named with HomePrefix and never follows symbolic links. It returns
// how many it removed.
func CleanUp(parent string) int {
	entries, err := os.ReadDir(parent)
	if err != nil {
		return 0
	}
	n := 0
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), HomePrefix) {
			continue
		}
		p := filepath.Join(parent, e.Name())
		if st, err := os.Lstat(p); err != nil || !st.IsDir() {
			continue
		}
		if os.RemoveAll(p) == nil {
			n++
		}
	}
	return n
}
