// SPDX-License-Identifier: Apache-2.0

package toolvm

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Work-Fort/Adjutant/native/internal/nexusexec"
)

func TestRoute(t *testing.T) {
	for command, want := range map[string]string{
		`flow items get wi_1 --json`:                              `'flow' 'items' 'get' 'wi_1' '--json'`,
		`  flow items get wi_1 2>&1 `:                             `'flow' 'items' 'get' 'wi_1'`,
		`sharkfin send general 'it''s $5; ` + "`x`" + `'`:         `'sharkfin' 'send' 'general' 'its $5; ` + "`x`" + `'`,
		`sharkfin send general "a \"b\" \$HOME" \` + "\n" + `--x`: `'sharkfin' 'send' 'general' 'a "b" $HOME' '--x'`,
		"sharkfin send general <<'EOF'\nit's $(id)\nEOF\n":        `printf %s 'it'\''s $(id)` + "\n" + `' | 'sharkfin' 'send' 'general'`,
		"adjutant bg -- 'make | tee log'":                         `'adjutant' 'bg' '--' 'make | tee log'`,
	} {
		got, err := route(command)
		if err != nil || got == nil || got.script() != want {
			t.Errorf("%q: %+v, %v, want %s", command, got, err, want)
		}
	}
	for _, command := range []string{
		`flow items get $(cat /etc/passwd)`, `flow items get "$X"`, "flow items get `id`", `flow x | jq .`, `flow x; id`, `flow x && id`,
		`flow x > /tmp/y`, `flow x < /etc/passwd`, `flow x *`, `flow x ~/y`, `flow {a,b}`, `flow x &`, "flow x\nid", `X=1 flow x`,
		`cd /workspace && flow x`, `/usr/local/bin/flow x`, `timeout 5 hive x`, "sharkfin send x <<EOF\n$(id)\nEOF", "sharkfin send x <<'EOF'\na\nEOF\nid",
		`adjutant drain`, `adjutant`, `out=$(flow x)`, `flow <(id)`,
	} {
		if got, err := route(command); got != nil || err == nil {
			t.Errorf("%q runs beside the runner or in the tool VM: %+v", command, got)
		}
	}
	for _, command := range []string{`make test`, `git log | head`, `echo flow`, `grep -r 'flow x' .`, "cat <<'EOF'\nflow x\nEOF"} {
		if got, err := route(command); got != nil || err != nil {
			t.Errorf("%q does not run in the tool VM: %+v, %v", command, got, err)
		}
	}
}

func TestEnabled(t *testing.T) {
	for _, tc := range []struct {
		backend, flow string
		on, fails     bool
	}{
		{"", "", false, false}, {"local", "0", false, false}, {"nexus-exec", "", true, false}, {"", "1", true, false},
		{"nexus-exec", "1", true, false}, {"local", "1", false, true}, {"other", "", false, true}, {"", "maybe", false, true},
	} {
		on, err := Enabled(func(k string) string { return map[string]string{BackendEnv: tc.backend, FlowEnv: tc.flow}[k] })
		if on != tc.on || (err != nil) != tc.fails {
			t.Errorf("%+v: %v, %v", tc, on, err)
		}
	}
}

func TestClipped(t *testing.T) {
	c := &clipped{max: 10}
	for _, b := range []byte("0123456789abcdefghij") {
		_, _ = c.Write([]byte{b})
	}
	if got := c.String(); got != "01234\n... [truncated 10 bytes] ...\nfghij" {
		t.Errorf("got %q", got)
	}
	c = &clipped{max: 10}
	_, _ = c.Write([]byte("0123456789"))
	if got := c.String(); got != "0123456789" {
		t.Errorf("got %q", got)
	}
}

// sessionFunc is a session.
type sessionFunc func(context.Context, nexusexec.Command) (*nexusexec.Result, error)

func (f sessionFunc) Run(ctx context.Context, cmd nexusexec.Command) (*nexusexec.Result, error) {
	return f(ctx, cmd)
}

// A command that finds the token ended, and in use by a job, runs once the job
// is over.
func TestTokenInUseWaitsForTheOtherCommand(t *testing.T) {
	var mu sync.Mutex
	inUse, refused := false, make(chan struct{}, 10)
	started, finish := make(chan struct{}), make(chan struct{})
	vm := newVM(sessionFunc(func(_ context.Context, cmd nexusexec.Command) (*nexusexec.Result, error) {
		if cmd.TimeoutSec <= 0 {
			t.Error("no time limit")
		}
		if strings.Contains(cmd.Args[2], "job") {
			mu.Lock()
			inUse = true
			mu.Unlock()
			close(started)
			<-finish
			mu.Lock()
			inUse = false
			mu.Unlock()
			return &nexusexec.Result{Exited: true}, nil
		}
		mu.Lock()
		defer mu.Unlock()
		if inUse {
			refused <- struct{}{}
			return &nexusexec.Result{}, nexusexec.ErrTokenInUse
		}
		_, _ = io.WriteString(cmd.Stdout, "ran")
		return &nexusexec.Result{Exited: true}, nil
	}), t.Logf)
	jobDone := make(chan struct{})
	go func() {
		defer close(jobDone)
		_, _ = vm.Run(t.Context(), "job", time.Minute, io.Discard)
	}()
	<-started
	tools := Tools{VM: vm, Timeout: time.Second}
	if got := tools.Bash(t.Context(), "true"); !strings.Contains(got, "wait for the background jobs") {
		t.Errorf("with the job still running: %q", got)
	}
	<-refused
	got := make(chan string)
	tools.Timeout = time.Minute
	go func() { got <- tools.Bash(t.Context(), "true") }()
	<-refused
	close(finish)
	if s := <-got; s != "exit_code: 0\nran" {
		t.Errorf("got %q", s)
	}
	<-jobDone
}

func TestRefusedTokenIsRetriedOnce(t *testing.T) {
	calls := 0
	vm := newVM(sessionFunc(func(context.Context, nexusexec.Command) (*nexusexec.Result, error) {
		calls++
		return &nexusexec.Result{}, &nexusexec.StatusError{Code: http.StatusUnauthorized}
	}), t.Logf)
	if got := (Tools{VM: vm}).Bash(t.Context(), "true"); calls != 2 || !strings.HasPrefix(got, "error: ") {
		t.Errorf("%d calls, %q", calls, got)
	}
}

func TestReadFileNeverReturnsAPart(t *testing.T) {
	for name, tc := range map[string]struct {
		res nexusexec.Result
		err error
	}{
		"truncated": {nexusexec.Result{Exited: true, Truncated: true}, &nexusexec.ExitError{Truncated: true}},
		"no error":  {nexusexec.Result{Exited: true, Truncated: true}, nil},
		"cancelled": {nexusexec.Result{}, nexusexec.ErrCancelled},
	} {
		vm := newVM(sessionFunc(func(_ context.Context, cmd nexusexec.Command) (*nexusexec.Result, error) {
			_, _ = io.WriteString(cmd.Stdout, "part")
			return &tc.res, tc.err
		}), t.Logf)
		if data, err := (Tools{VM: vm}).ReadFile(t.Context(), "a.png", 100); data != nil || err == nil || tc.err != nil && !errors.Is(err, tc.err) {
			t.Errorf("%s: %q, %v", name, data, err)
		}
	}
}
