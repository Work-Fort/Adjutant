// SPDX-License-Identifier: Apache-2.0

// Package toolfs is how the runner works on files that belong to the tool user:
// the config folders of the provider CLIs (/state/claude, /state/gemini,
// /state/copilot) and the shared sign-ins (wi_fb723ad1, design wi_b3fc4cb1).
//
// Once the runner has dropped to its own user (999:999), it can neither read nor
// write them, and must not try: a tool could plant a symlink there and make the
// runner copy one of its own files out. Each Op is a whole operation that then
// runs in a helper process with the tool identity (spawn.Tool: 1000:1000, no
// groups, no capabilities, an allowlisted environment). The request goes to its
// stdin, never to its arguments; the answer is one JSON value of bounded size,
// which the runner treats as untrusted, because other tool processes share the
// helper's user.
//
// Without the drop, an Op is a plain function call.
package toolfs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"sync/atomic"
	"time"
)

// HelperArg is argv[1] of the runner binary when it runs as the helper:
// `<exe> __adjutant-toolfs <op>`.
const HelperArg = "__adjutant-toolfs"

const (
	// maxMessage bounds a request and an answer.
	maxMessage = 4 << 20
	// callTimeout bounds one operation.
	callTimeout = 20 * time.Second
)

// Starter builds a command that runs the runner binary as the tool identity
// with args (spawn.Tool).
type Starter func(ctx context.Context, args ...string) *exec.Cmd

var starter atomic.Pointer[Starter]

// Use makes every later Op run in a helper started by start. nil goes back to
// plain calls.
func Use(start Starter) {
	if start == nil {
		starter.Store(nil)
		return
	}
	starter.Store(&start)
}

// Split reports whether operations run in the helper.
func Split() bool { return starter.Load() != nil }

// ops are the operations the helper knows, by name.
var ops = map[string]func(json.RawMessage) (any, error){}

// Op is an operation on files of the tool user.
type Op[Req, Resp any] struct {
	name string
	fn   func(Req) (Resp, error)
}

// NewOp registers fn as name. Call it only to initialize a package variable:
// the helper is another process and knows only what is registered at its start.
func NewOp[Req, Resp any](name string, fn func(Req) (Resp, error)) Op[Req, Resp] {
	if _, dup := ops[name]; dup {
		panic("toolfs: operation registered twice: " + name)
	}
	ops[name] = func(raw json.RawMessage) (any, error) {
		var req Req
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber() // numbers in settings stay as they are
		if err := dec.Decode(&req); err != nil {
			return nil, errors.New("bad request")
		}
		return fn(req)
	}
	return Op[Req, Resp]{name: name, fn: fn}
}

// Do runs the operation: in the helper after the drop, else in this process.
func (o Op[Req, Resp]) Do(req Req) (Resp, error) {
	start := starter.Load()
	if start == nil {
		return o.fn(req)
	}
	var resp Resp
	err := call(*start, o.name, req, &resp)
	return resp, err
}

// sentinels are the errors that errors.Is still finds after the helper.
var sentinels = map[string]error{
	"not_exist":  fs.ErrNotExist,
	"permission": fs.ErrPermission,
}

// RegisterError makes errors.Is find err after the helper, too. Like NewOp, for
// package initialization only.
func RegisterError(code string, err error) struct{} {
	sentinels[code] = err
	return struct{}{}
}

// remoteError is an error of the helper.
type remoteError struct {
	msg string
	is  []error
}

func (e *remoteError) Error() string   { return e.msg }
func (e *remoteError) Unwrap() []error { return e.is }

type answer struct {
	Result json.RawMessage `json:"result,omitempty"`
	Error  string          `json:"error,omitempty"`
	Codes  []string        `json:"codes,omitempty"`
}

func call(start Starter, name string, req, resp any) error {
	in, err := json.Marshal(req)
	if err != nil {
		return fmt.Errorf("tool file helper %s: %w", name, err)
	}
	if len(in) > maxMessage {
		return fmt.Errorf("tool file helper %s: request too large", name)
	}
	ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
	defer cancel()
	cmd := start(ctx, HelperArg, name)
	out := &limitedBuffer{left: maxMessage}
	cmd.Stdin = bytes.NewReader(in)
	cmd.Stdout = out
	cmd.Stderr = io.Discard
	cmd.WaitDelay = time.Second
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("tool file helper %s: %w", name, err)
	}
	var a answer
	if out.over || json.Unmarshal(out.buf.Bytes(), &a) != nil {
		return fmt.Errorf("tool file helper %s: unusable answer", name)
	}
	if a.Result != nil {
		if err := json.Unmarshal(a.Result, resp); err != nil {
			return fmt.Errorf("tool file helper %s: unusable answer", name)
		}
	}
	if a.Error != "" {
		e := &remoteError{msg: a.Error}
		for _, c := range a.Codes {
			if s := sentinels[c]; s != nil {
				e.is = append(e.is, s)
			}
		}
		return e
	}
	return nil
}

// limitedBuffer keeps at most left bytes and notes that there were more.
type limitedBuffer struct {
	buf  bytes.Buffer
	left int
	over bool
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	n := min(len(p), b.left)
	b.buf.Write(p[:n])
	b.left -= n
	b.over = b.over || n < len(p)
	return len(p), nil
}

// RunHelper runs one operation and exits when args[1] (os.Args) names the
// helper; otherwise it returns at once. main calls it before anything else.
func RunHelper(args []string) {
	if len(args) < 2 || args[1] != HelperArg {
		return
	}
	if len(args) != 3 || os.Geteuid() == 0 {
		fmt.Fprintln(os.Stderr, "usage: "+HelperArg+" <operation>, as the tool user")
		os.Exit(2)
	}
	inHelper = true
	os.Exit(serve(args[2], os.Stdin, os.Stdout))
}

// inHelper is set in the helper process.
var inHelper bool

func serve(name string, stdin io.Reader, stdout io.Writer) int {
	op := ops[name]
	if op == nil {
		return 2
	}
	raw, err := io.ReadAll(io.LimitReader(stdin, maxMessage+1))
	if err != nil || len(raw) > maxMessage {
		return 2
	}
	result, opErr := op(raw)
	var a answer
	if result != nil {
		if a.Result, err = json.Marshal(result); err != nil {
			return 1
		}
	}
	if opErr != nil {
		a.Error = opErr.Error()
		if a.Error == "" {
			a.Error = "unknown error"
		}
		for code, s := range sentinels {
			if errors.Is(opErr, s) {
				a.Codes = append(a.Codes, code)
			}
		}
	}
	if err := json.NewEncoder(stdout).Encode(a); err != nil {
		return 1
	}
	return 0
}
