// SPDX-License-Identifier: Apache-2.0

package login

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"

	"github.com/Work-Fort/Adjutant/acp/internal/spawn"
)

// maxRunOutput is the most output of a program that Run keeps.
const maxRunOutput = 256 << 10

// ErrOutputTooLong: the program printed more than Run keeps.
var ErrOutputTooLong = errors.New("the program printed too much")

// Run starts program with args in home, with the same environment as a login
// program (HOME and the XDG folders inside home, no session bus), and returns
// what it printed on standard output. Standard error is discarded: it may
// hold sign-in data. The error never holds program output. The program and
// its children are stopped when ctx ends. env is added to the environment.
func Run(ctx context.Context, program string, args []string, home string, env ...string) ([]byte, error) {
	for _, d := range []string{"run", "tmp", ".config", ".cache", ".local/share", ".local/state"} {
		if err := os.MkdirAll(filepath.Join(home, d), 0o700); err != nil {
			return nil, fmt.Errorf("the home cannot be prepared")
		}
	}
	cmd := spawn.Tool(ctx, program, args, spawn.Options{Dir: home, Environ: append(buildEnv(home, os.Environ()), env...)})
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) // the whole group
	}
	cmd.WaitDelay = 5 * time.Second
	var out limitedBuffer
	cmd.Stdout, cmd.Stderr = &out, io.Discard
	err := cmd.Run()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return nil, fmt.Errorf("the program ended with exit code %d", exit.ExitCode())
		}
		return nil, fmt.Errorf("the program could not be run")
	}
	if out.over {
		return nil, ErrOutputTooLong
	}
	return out.Bytes(), nil
}

// limitedBuffer keeps the first maxRunOutput bytes and notes the rest.
type limitedBuffer struct {
	bytes.Buffer
	over bool
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if room := maxRunOutput - b.Len(); room < len(p) {
		b.over = true
		if room > 0 {
			b.Buffer.Write(p[:room])
		}
		return len(p), nil
	}
	return b.Buffer.Write(p)
}
