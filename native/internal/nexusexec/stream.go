// SPDX-License-Identifier: Apache-2.0

package nexusexec

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	nexusv1 "github.com/Work-Fort/Proto/gen/go/workfort/nexus/v1"
	"github.com/coder/websocket"
	"google.golang.org/protobuf/proto"
)

const (
	stdinChunk         = 32 << 10
	maxErrorMessageLen = 1 << 10
)

// sender writes the caller's messages, one at a time and none after a cancel.
type sender struct {
	conn      *websocket.Conn
	lock      chan struct{} // holds one value while taken
	cancelled bool
}

func (s *sender) send(ctx context.Context, m *nexusv1.ExecStreamClientMessage) error {
	b, err := proto.Marshal(m)
	if err != nil {
		return err
	}
	select {
	case s.lock <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-s.lock }()
	if s.cancelled {
		return ErrCancelled
	}
	s.cancelled = m.GetCancel()
	return s.conn.Write(ctx, websocket.MessageBinary, b)
}

// run is Run for an admitted call; start is its encoded first message.
func (c *Client) run(parent context.Context, ep Endpoint, cmd Command, start []byte) (res *Result, err error) {
	res = &Result{}
	// ctx ends when the call is cancelled, also by a failing reader or writer.
	ctx, abort := context.WithCancelCause(parent)
	defer abort(nil)
	defer func() {
		// The cancel wins over everything Nexus sent.
		if ctx.Err() != nil {
			res.broken = true
			err = fmt.Errorf("%w: %w", ErrCancelled, context.Cause(ctx))
		}
	}()
	if token := ep.secret(); token != "" && carries(cmd, token) {
		return res, fmt.Errorf("%w: the command contains the exec token", ErrSecretEnv)
	}
	conn, err := c.dial(ctx, ep)
	if err != nil {
		return res, err
	}
	defer conn.CloseNow()
	// The connection outlives ctx, for the cancel and Nexus's answer to it.
	connCtx, stop := context.WithCancel(context.WithoutCancel(ctx))
	defer stop()
	s := &sender{conn: conn, lock: make(chan struct{}, 1)}
	s.lock <- struct{}{} // until start is sent, so that a cancel comes after it
	defer context.AfterFunc(ctx, func() {
		grace := time.NewTimer(c.grace)
		defer grace.Stop()
		writeCtx, end := context.WithTimeout(connCtx, cancelWriteTimeout)
		defer end()
		if s.send(writeCtx, &nexusv1.ExecStreamClientMessage{Payload: &nexusv1.ExecStreamClientMessage_Cancel{Cancel: true}}) == nil {
			select {
			case <-connCtx.Done():
				return
			case <-grace.C:
			}
		}
		_ = conn.CloseNow()
	})()
	err = conn.Write(connCtx, websocket.MessageBinary, start)
	<-s.lock
	if err != nil {
		return res, fmt.Errorf("%w: %w", ErrNoTerminal, err)
	}
	if cmd.Stdin != nil {
		go func() {
			if err := sendStdin(ctx, connCtx, s, cmd.Stdin); err != nil {
				// Without this, the command would take a part for the whole.
				abort(fmt.Errorf("read stdin: %w", err))
			}
		}()
	}

	var stdout, stderr bytes.Buffer
	outw, errw := cmd.Stdout, cmd.Stderr
	if outw == nil {
		outw = &stdout
	}
	if errw == nil {
		errw = &stderr
	}
	err = receive(ctx, connCtx, conn, res, outw, errw, abort)
	res.Stdout, res.Stderr = stdout.Bytes(), stderr.Bytes()
	var se *StreamError
	if errors.As(err, &se) {
		se.Message = strings.ReplaceAll(se.Message, ep.secret(), "[redacted]")
		se.Message = strings.ToValidUTF8(se.Message[:min(len(se.Message), maxErrorMessageLen)], "")
	}
	if err != nil {
		res.broken = true
		return res, err
	}
	if !res.Complete() {
		return res, &ExitError{ExitCode: res.ExitCode, TimedOut: res.TimedOut, Truncated: res.Truncated}
	}
	return res, nil
}

// sendStdin sends r and its EOF. It returns only r's error: a failed write means
// that the stream is over, which the receiving side reports.
func sendStdin(ctx, connCtx context.Context, s *sender, r io.Reader) error {
	buf := make([]byte, stdinChunk)
	for {
		n, err := r.Read(buf)
		if ctx.Err() != nil {
			return nil
		}
		if n > 0 {
			if s.send(connCtx, &nexusv1.ExecStreamClientMessage{Payload: &nexusv1.ExecStreamClientMessage_Stdin{Stdin: buf[:n]}}) != nil {
				return nil
			}
		}
		if err == io.EOF {
			_ = s.send(connCtx, &nexusv1.ExecStreamClientMessage{Payload: &nexusv1.ExecStreamClientMessage_StdinEof{StdinEof: true}})
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// receive reads the stream up to its end. It returns nil once a valid exit is in
// res, whatever that says.
func receive(ctx, connCtx context.Context, conn *websocket.Conn, res *Result, stdout, stderr io.Writer, abort context.CancelCauseFunc) error {
	write := func(w io.Writer, name string, b []byte) {
		if ctx.Err() != nil {
			return // only the terminal message is awaited still
		}
		if _, err := w.Write(b); err != nil {
			abort(fmt.Errorf("write %s: %w", name, err))
		}
	}
	for {
		m, err := read(connCtx, conn)
		if err != nil {
			return err
		}
		switch p := m.GetPayload().(type) {
		case *nexusv1.ExecStreamServerMessage_Stdout:
			write(stdout, "stdout", p.Stdout)
		case *nexusv1.ExecStreamServerMessage_Stderr:
			write(stderr, "stderr", p.Stderr)
		case *nexusv1.ExecStreamServerMessage_Exit:
			res.Exited = true
			res.ExitCode, res.TimedOut, res.Truncated = p.Exit.GetExitCode(), p.Exit.GetTimedOut(), p.Exit.GetTruncated()
			if ctx.Err() != nil {
				return nil // cancelled: never a success, so no need to check the end
			}
			// Nothing may follow it.
			closeCtx, end := context.WithTimeout(connCtx, closeGrace)
			defer end()
			if _, _, err := conn.Read(closeCtx); err == nil {
				return fmt.Errorf("%w: a message after the exit", ErrProtocol)
			}
			return nil
		case *nexusv1.ExecStreamServerMessage_Error:
			code := p.Error.GetCode()
			if !slices.Contains(streamErrorCodes, code) {
				code = "internal"
			}
			return &StreamError{Code: code, Message: p.Error.GetMessage()}
		default:
			return fmt.Errorf("%w: a message without a known payload", ErrProtocol)
		}
	}
}

func read(ctx context.Context, conn *websocket.Conn) (*nexusv1.ExecStreamServerMessage, error) {
	kind, b, err := conn.Read(ctx)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrNoTerminal, err)
	}
	if kind != websocket.MessageBinary {
		return nil, fmt.Errorf("%w: a text message", ErrProtocol)
	}
	m := &nexusv1.ExecStreamServerMessage{}
	if proto.Unmarshal(b, m) != nil {
		return nil, fmt.Errorf("%w: a message does not decode", ErrProtocol)
	}
	return m, nil
}
