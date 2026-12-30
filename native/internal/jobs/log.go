// SPDX-License-Identifier: Apache-2.0

package jobs

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
)

// logFile is a job's output on disk, bounded to about max bytes: once full, its
// middle is dropped, so it always holds the start and the latest output.
type logFile struct {
	f       *os.File
	max     int64
	size    int64
	dropped int64 // output bytes no longer in the file
	marker  int64 // length of the marker after the kept start
	err     error
}

func createLog(path string, max int64) (*logFile, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	return &logFile{f: f, max: max}, nil
}

// Write never fails, because an error would break the job's output pipe. The
// first error is kept and returned by Close.
func (l *logFile) Write(p []byte) (int, error) {
	for rest := p; len(rest) > 0 && l.err == nil; {
		chunk := rest[:min(int64(len(rest)), l.max/4)]
		rest = rest[len(chunk):]
		if l.size+int64(len(chunk)) > l.max {
			l.err = l.dropMiddle()
		}
		if l.err == nil {
			_, l.err = l.f.WriteAt(chunk, l.size)
			l.size += int64(len(chunk))
		}
	}
	return len(p), nil
}

// dropMiddle keeps the first and the last quarter of max bytes.
func (l *logFile) dropMiddle() error {
	keep := l.max / 4
	tail := make([]byte, keep)
	if _, err := l.f.ReadAt(tail, l.size-keep); err != nil {
		return err
	}
	l.dropped += l.size - 2*keep - l.marker
	marker := fmt.Sprintf("\n[... %d bytes dropped, log limit reached ...]\n", l.dropped)
	l.marker = int64(len(marker))
	if err := l.f.Truncate(keep); err != nil {
		return err
	}
	if _, err := l.f.WriteAt(append([]byte(marker), tail...), keep); err != nil {
		return err
	}
	l.size = keep + l.marker + keep
	return nil
}

func (l *logFile) Close() error {
	return errors.Join(l.err, l.f.Close())
}

// excerpt returns the first head and the last tail bytes of f, or all of it if
// it is not longer than that.
func excerpt(f *os.File, head, tail int64) (string, error) {
	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	read := func(off, n int64) string {
		data, readErr := io.ReadAll(io.NewSectionReader(f, off, n))
		err = errors.Join(err, readErr)
		return strings.ToValidUTF8(string(data), "�")
	}
	size := info.Size()
	if size <= head+tail {
		return read(0, size), err
	}
	out := fmt.Sprintf("[... %d bytes omitted ...]\n", size-head-tail) + read(size-tail, tail)
	if head > 0 {
		out = read(0, head) + "\n" + out
	}
	return out, err
}

// errLogUnavailable is what callers learn of a log that cannot be opened; the
// cause, which names a private runner path, is logged by the runner only.
var errLogUnavailable = errors.New("unavailable")

// openLog opens the log of the job with the given ID. The file is derived from
// the validated ID under the manager's own log directory (never from a path
// persisted on disk or given by a caller), opened without following symlinks
// and without blocking on a FIFO, and must be a regular file. Errors carry no
// path; the full cause goes to the runner's log.
func (m *Manager) openLog(id string) (*os.File, error) {
	if !validJobID.MatchString(id) {
		return nil, fmt.Errorf("invalid job ID %q", id)
	}
	f, err := os.OpenFile(filepath.Join(m.dir, id+".log"), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		m.opts.Logf("jobs: open log of %s: %v", id, err)
		return nil, errLogUnavailable
	}
	info, err := f.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = errors.New("not a regular file")
	}
	if err != nil {
		_ = f.Close()
		m.opts.Logf("jobs: log of %s: %v", id, err)
		return nil, errLogUnavailable
	}
	return f, nil
}

// maxLogTail is the ceiling of a tail returned over the tool socket.
const maxLogTail = 64 << 10

// validJobID matches the IDs newID makes (and nothing with a path in it).
var validJobID = regexp.MustCompile(`^bg-[0-9a-f]{1,32}$`)

// LogTail is the answer to `bg logs`: the end of a job's output. It carries no
// file path.
type LogTail struct {
	Job       Job    `json:"job"`
	Text      string `json:"text"`
	Size      int64  `json:"size"`
	Truncated bool   `json:"truncated,omitempty"`
}

// Logs returns at most max (capped at maxLogTail) bytes from the end of the
// job's log. The job must be one of this manager's own; the file is derived
// from the validated ID under the manager's log directory (never from a path
// persisted on disk or given by the caller) and opened without following
// symlinks.
func (m *Manager) Logs(id string, max int64) (LogTail, error) {
	if !validJobID.MatchString(id) {
		return LogTail{}, fmt.Errorf("invalid job ID %q", id)
	}
	if max <= 0 || max > maxLogTail {
		max = maxLogTail
	}
	job, err := m.Get(id)
	if err != nil {
		return LogTail{}, err
	}
	f, err := m.openLog(job.ID)
	if err != nil {
		return LogTail{}, fmt.Errorf("log of %s: %w", id, err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		m.opts.Logf("jobs: log of %s: %v", id, err)
		return LogTail{}, fmt.Errorf("log of %s: %w", id, errLogUnavailable)
	}
	size := info.Size()
	off := max64(0, size-max)
	data, err := io.ReadAll(io.NewSectionReader(f, off, size-off))
	if err != nil {
		m.opts.Logf("jobs: read log of %s: %v", id, err)
		return LogTail{}, fmt.Errorf("log of %s is unreadable", id)
	}
	return LogTail{Job: public(job), Text: strings.ToValidUTF8(string(data), "�"), Size: size, Truncated: off > 0}, nil
}

func max64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}
