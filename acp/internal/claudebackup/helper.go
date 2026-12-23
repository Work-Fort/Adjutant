// SPDX-License-Identifier: Apache-2.0

package claudebackup

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"time"
)

// HelperArg is argv[1] of the runner binary when it runs as the source
// reader: `<exe> __adjutant-claude-backup-read <root>`. The known files come
// as JSON on stdin; the changed files go to stdout as frames.
const HelperArg = "__adjutant-claude-backup-read"

// Frame limits. The stream comes from a process of the tool identity, so the
// runner treats it as untrusted.
const (
	maxHeaderBytes = 64 << 10
	chunkBytes     = 256 << 10
	maxKnownBytes  = 128 << 20
)

// RunHelper runs the source reader and exits when args[1] (os.Args) names it;
// otherwise it returns at once. main calls it first.
func RunHelper(args []string) {
	if len(args) < 2 || args[1] != HelperArg {
		return
	}
	if len(args) != 3 {
		fmt.Fprintln(os.Stderr, "usage: "+HelperArg+" <root>")
		os.Exit(2)
	}
	os.Exit(serve(args[2], os.Stdin, os.Stdout, os.Stderr))
}

// serve walks root and writes every changed file as frames: a header (u32
// length, JSON FileInfo), then chunks (u32 length, bytes) ended by an empty
// chunk. An empty header ends the stream.
func serve(root string, stdin io.Reader, stdout, stderr io.Writer) int {
	known := map[string]FileInfo{}
	if err := json.NewDecoder(io.LimitReader(stdin, maxKnownBytes)).Decode(&known); err != nil {
		fmt.Fprintln(stderr, "bad known files")
		return 2
	}
	w := bufio.NewWriterSize(stdout, chunkBytes+4)
	src := DirSource{Root: root, Logf: func(f string, a ...any) { fmt.Fprintf(stderr, f+"\n", a...) }}
	buf := make([]byte, chunkBytes)
	err := src.Changed(context.Background(), known, func(fi FileInfo, r io.Reader) error {
		hdr, _ := json.Marshal(fi)
		if err := writeFrame(w, hdr); err != nil {
			return err
		}
		for {
			n, err := io.ReadFull(r, buf)
			if n > 0 {
				if werr := writeFrame(w, buf[:n]); werr != nil {
					return werr
				}
			}
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				break
			}
			if err != nil {
				// A read error ends the file early; the runner sees the
				// short length and stores what came.
				fmt.Fprintf(stderr, "read %q: %v\n", fi.Path, err)
				break
			}
		}
		return writeFrame(w, nil)
	})
	if err != nil {
		fmt.Fprintf(stderr, "walk: %v\n", err)
		return 1
	}
	if err := writeFrame(w, nil); err != nil {
		return 1
	}
	if err := w.Flush(); err != nil {
		return 1
	}
	return 0
}

func writeFrame(w io.Writer, b []byte) error {
	var n [4]byte
	binary.BigEndian.PutUint32(n[:], uint32(len(b)))
	if _, err := w.Write(n[:]); err != nil {
		return err
	}
	_, err := w.Write(b)
	return err
}

// readFrameLen reads one frame length and checks it against max.
func readFrameLen(r io.Reader, max uint32) (uint32, error) {
	var n [4]byte
	if _, err := io.ReadFull(r, n[:]); err != nil {
		return 0, err
	}
	l := binary.BigEndian.Uint32(n[:])
	if l > max {
		return 0, fmt.Errorf("frame of %d bytes is too large", l)
	}
	return l, nil
}

// Starter builds a command that runs the runner binary as the tool identity
// with args (spawn.Tool).
type Starter func(ctx context.Context, args ...string) *exec.Cmd

// HelperSource reads Root through the source reader started by Start, so the
// runner never opens a file in the tool identity's folder itself.
type HelperSource struct {
	Root  string
	Start Starter
	// Timeout bounds one pass (default 10 minutes).
	Timeout time.Duration
}

// Changed implements Source.
func (s HelperSource) Changed(ctx context.Context, known map[string]FileInfo, fn func(FileInfo, io.Reader) error) error {
	timeout := s.Timeout
	if timeout <= 0 {
		timeout = 10 * time.Minute
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	knownJSON, err := json.Marshal(known)
	if err != nil {
		return err
	}
	cmd := s.Start(ctx, HelperArg, s.Root)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	cmd.Stderr = io.Discard
	cmd.WaitDelay = time.Second
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() {
		_, _ = stdin.Write(knownJSON)
		_ = stdin.Close()
	}()
	readErr := readStream(bufio.NewReaderSize(stdout, chunkBytes+4), fn)
	if readErr != nil {
		cancel() // stop the helper; its output is no longer read
	}
	_, _ = io.Copy(io.Discard, stdout)
	waitErr := cmd.Wait()
	if readErr != nil {
		return readErr
	}
	if waitErr != nil {
		return fmt.Errorf("source reader: %w", waitErr)
	}
	return nil
}

// readStream decodes the helper's frames and hands each file to fn.
func readStream(r io.Reader, fn func(FileInfo, io.Reader) error) error {
	for {
		l, err := readFrameLen(r, maxHeaderBytes)
		if err != nil {
			return fmt.Errorf("source reader stream: %w", err)
		}
		if l == 0 {
			return nil
		}
		hdr := make([]byte, l)
		if _, err := io.ReadFull(r, hdr); err != nil {
			return fmt.Errorf("source reader stream: %w", err)
		}
		var fi FileInfo
		if err := json.Unmarshal(hdr, &fi); err != nil {
			return fmt.Errorf("source reader stream: bad header")
		}
		if !Included(fi.Path) || fi.Size < 0 || fi.Size > MaxFileBytes {
			return fmt.Errorf("source reader stream: refused file")
		}
		cr := &chunkReader{r: r, left: fi.Size}
		if err := fn(fi, cr); err != nil {
			return err
		}
		if !cr.done {
			return fmt.Errorf("source reader stream: file not read to its end")
		}
	}
}

// chunkReader reads the chunks of one file, at most left bytes in total (the
// size of its header).
type chunkReader struct {
	r    io.Reader
	cur  uint32 // bytes left in the current chunk
	left int64
	done bool
	err  error
}

func (c *chunkReader) Read(p []byte) (int, error) {
	if c.err != nil {
		return 0, c.err
	}
	if c.done {
		return 0, io.EOF
	}
	for c.cur == 0 {
		l, err := readFrameLen(c.r, chunkBytes)
		if err != nil {
			c.err = err
			return 0, err
		}
		if l == 0 {
			c.done = true
			return 0, io.EOF
		}
		if int64(l) > c.left {
			c.err = errors.New("file longer than its header says")
			return 0, c.err
		}
		c.cur = l
		c.left -= int64(l)
	}
	if uint32(len(p)) > c.cur {
		p = p[:c.cur]
	}
	n, err := c.r.Read(p)
	c.cur -= uint32(n)
	if err != nil {
		if errors.Is(err, io.EOF) {
			err = io.ErrUnexpectedEOF
		}
		c.err = err
	}
	return n, err
}
