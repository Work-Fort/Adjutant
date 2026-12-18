// SPDX-License-Identifier: Apache-2.0

package jobs

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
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

// excerpt returns the first head and the last tail bytes of the file at path,
// or all of it if it is not longer than that.
func excerpt(path string, head, tail int64) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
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
