// SPDX-License-Identifier: Apache-2.0

package watch

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Work-Fort/Adjutant/native/internal/toolsock"
)

// MaxHandInHolds is how often a worker's hand-in is held for Sharkfin
// messages at most. After that it goes ahead, and the messages that still wait
// reach the agent after its turn.
const MaxHandInHolds = 3

// HandInSocketEnv names the unix socket of the runner's HandInGate, for a
// guard that runs in a process of its own (the PreToolUse hook of Claude Code).
const HandInSocketEnv = "ADJUTANT_HANDIN_SOCKET"

// HandInSocketFile is the file name of the socket under the state directory, or
// the tool directory in a split-UID run.
const HandInSocketFile = "handin.sock"

// Timeouts of a question to the socket of a HandInGate.
const (
	handInDialTimeout = 2 * time.Second
	// The runner can post the hand-in report (at most 10 s) before it answers.
	handInTimeout = 15 * time.Second
)

// HandInGate holds a worker's hand-in while Sharkfin messages wait for it, so
// that the agent answers them before Flow stops the worker, at most
// MaxHandInHolds times. A nil HandInGate never holds.
type HandInGate struct {
	follower *Follower
	refuse   func() string
	logf     func(string, ...any)
	// allowed, if set, runs before a hand-in is let through (it posts the
	// hand-in report). It must be bounded.
	allowed func()
	mu      sync.Mutex
	holds   int
}

// NewLatchedHandInGate is NewReportingHandInGate with refuse asked first: while it
// returns a reason, every hand-in is refused with it, without counting a hold
// (a Flow hold that closed admission). It is never nil when refuse is set,
// even without a follower.
func NewLatchedHandInGate(follower *Follower, refuse func() string, logf func(string, ...any), allowed func()) *HandInGate {
	if refuse == nil {
		return NewReportingHandInGate(follower, logf, allowed)
	}
	if logf == nil {
		logf = func(string, ...any) {}
	}
	return &HandInGate{follower: follower, refuse: refuse, logf: logf, allowed: allowed}
}

// refusal is the reason of refuse, or "".
func (g *HandInGate) refusal() string {
	if g.refuse == nil {
		return ""
	}
	if why := g.refuse(); why != "" {
		g.logf("refusing the hand-in: %s", why)
		return why
	}
	return ""
}

// NewHandInGate returns the gate of follower's messages, nil without a
// follower.
func NewHandInGate(follower *Follower, logf func(string, ...any)) *HandInGate {
	if follower == nil {
		return nil
	}
	if logf == nil {
		logf = func(string, ...any) {}
	}
	return &HandInGate{follower: follower, logf: logf}
}

// NewReportingHandInGate is NewHandInGate that also calls allowed before it
// lets a hand-in through. It works without a follower too.
func NewReportingHandInGate(follower *Follower, logf func(string, ...any), allowed func()) *HandInGate {
	if follower == nil && allowed == nil {
		return nil
	}
	if logf == nil {
		logf = func(string, ...any) {}
	}
	return &HandInGate{follower: follower, logf: logf, allowed: allowed}
}

// allow runs allowed for a hand-in that goes ahead. Called with g.mu held.
func (g *HandInGate) allow() {
	if g.allowed != nil {
		g.allowed()
	}
}

// Hold is called for a command that hands the work item in. With messages
// waiting, it takes them and returns why the command is refused, with the
// messages; it returns "" to let the hand-in go ahead.
func (g *HandInGate) Hold() string {
	if g == nil {
		return ""
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if why := g.refusal(); why != "" {
		return "The runner refused this hand-in and did not run the command: " + why
	}
	if !g.hold() {
		g.allow()
		return ""
	}
	msgs, dropped := g.follower.Take()
	return HandInRefusal(g.follower.Identity(), g.follower.WorkItemID(), msgs, dropped)
}

// HoldQueued is Hold for a guard that can only refuse the command, not tell
// why: the messages stay queued and reach the agent after its turn. It tells
// whether the hand-in is held.
func (g *HandInGate) HoldQueued() bool {
	if g == nil {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.refusal() != "" {
		return true
	}
	if g.hold() {
		return true
	}
	g.allow()
	return false
}

// hold counts and logs a hold, if messages wait and holds are left.
func (g *HandInGate) hold() bool {
	if g.follower == nil {
		return false
	}
	n := g.follower.Pending()
	if n == 0 {
		g.logf("checked the hand-in: no Sharkfin messages wait")
		return false
	}
	if g.holds >= MaxHandInHolds {
		g.logf("allowing the hand-in after %d holds; %d Sharkfin message(s) still wait and go to the agent after its turn", g.holds, n)
		return false
	}
	g.holds++
	g.logf("holding the hand-in: %d Sharkfin message(s) to answer first (%d/%d)", n, g.holds, MaxHandInHolds)
	return true
}

// HandInRefusal tells the agent that its hand-in is held for msgs.
// workItemID is the worker's work item, as for FormatMessages.
func HandInRefusal(identity, workItemID string, msgs []Message, dropped int) string {
	text := FormatMessages(identity, workItemID, msgs, dropped, false)
	if text == "" {
		return ""
	}
	return "The runner held this hand-in and did not run the command: Sharkfin messages wait for you.\n\n" + text +
		"\nAnswer each in its channel with sharkfin send, then run the hand-in command again."
}

// HandInPeer is who may ask on the hand-in socket.
type HandInPeer struct {
	UID  int         // the only user that is answered
	Mode os.FileMode // of the socket
}

// OwnHandInPeer lets only this user ask (runner and tools share a user).
func OwnHandInPeer() HandInPeer { return HandInPeer{UID: os.Geteuid(), Mode: 0o600} }

// ToolHandInPeer lets only the tool user uid ask. The socket's folder must give
// it the tool group (setgid), so that the group can connect.
func ToolHandInPeer(uid int) HandInPeer { return HandInPeer{UID: uid, Mode: 0o660} }

// ServeHandInGate answers the questions of AskHandInGate on the unix socket
// path, which only peer can use, until ctx ends or the returned stop is called.
func ServeHandInGate(ctx context.Context, path string, g *HandInGate, peer HandInPeer) (stop func(), err error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	_ = os.Remove(path) // left by an earlier run
	ln, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, peer.Mode); err != nil {
		_ = ln.Close()
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		<-ctx.Done()
		_ = ln.Close()
	}()
	go func() {
		defer close(done)
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			// Checked before a byte is read.
			if uid, err := toolsock.PeerUID(conn); err != nil || uid != peer.UID {
				if g != nil && g.logf != nil {
					g.logf("refused a hand-in question from uid %d", uid)
				}
				_ = conn.Close()
				continue
			}
			answerHandIn(conn, g)
		}
	}()
	return func() {
		cancel()
		<-done
		_ = os.Remove(path)
	}, nil
}

func answerHandIn(conn net.Conn, g *HandInGate) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(handInTimeout))
	line, err := bufio.NewReader(io.LimitReader(conn, 64)).ReadString('\n')
	if err != nil || strings.TrimSpace(line) != "hold" {
		return
	}
	_, _ = io.WriteString(conn, g.Hold())
}

// AskHandInGate asks the HandInGate on the unix socket path whether a hand-in
// is held: it returns why ("" to go ahead).
func AskHandInGate(path string) (string, error) {
	if strings.TrimSpace(path) == "" {
		return "", errors.New("no hand-in socket")
	}
	conn, err := net.DialTimeout("unix", path, handInDialTimeout)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(handInTimeout))
	if _, err := io.WriteString(conn, "hold\n"); err != nil {
		return "", err
	}
	data, err := io.ReadAll(io.LimitReader(conn, 1<<20))
	if err != nil {
		return "", fmt.Errorf("read hand-in answer: %w", err)
	}
	return string(data), nil
}
