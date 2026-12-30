// SPDX-License-Identifier: Apache-2.0

package toolfs

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"syscall"
)

// MaxFile is the largest file ReadFile returns.
const MaxFile = 1 << 20

var errNotRegular = errors.New("not a regular file")

// open opens a regular file without blocking on a FIFO.
func open(path string, flags int) (*os.File, fs.FileInfo, error) {
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_NONBLOCK|syscall.O_CLOEXEC|syscall.O_NOCTTY|flags, 0)
	if err != nil {
		return nil, nil, &fs.PathError{Op: "open", Path: path, Err: err}
	}
	f := os.NewFile(uintptr(fd), path)
	info, err := f.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = fmt.Errorf("%s: %w", path, errNotRegular)
	}
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	return f, info, nil
}

func read(path string, flags int) ([]byte, error) {
	f, _, err := open(path, flags)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, MaxFile+1))
	if err != nil {
		return nil, err
	}
	if len(data) > MaxFile {
		return nil, fmt.Errorf("%s: larger than %d bytes", path, MaxFile)
	}
	return data, nil
}

// ReadOwn reads a file that an operation is about to replace. In the helper it
// must be a regular file of at most MaxFile bytes and no symlink. For use inside
// an Op.
func ReadOwn(path string) ([]byte, error) {
	if !inHelper {
		return os.ReadFile(path)
	}
	return read(path, syscall.O_NOFOLLOW)
}

var (
	readOp = NewOp("read", func(path string) ([]byte, error) { return read(path, 0) })

	statOp = NewOp("stat", func(path string) (FileState, error) {
		info, err := os.Stat(path)
		if err != nil {
			return FileState{}, err
		}
		return FileState{Regular: info.Mode().IsRegular(), Dir: info.IsDir(), Size: info.Size()}, nil
	})

	mkdirOp = NewOp("mkdir", func(path string) (bool, error) { return true, os.MkdirAll(path, 0o700) })

	tailOp = NewOp("tail", func(r tailRequest) (Tail, error) {
		f, info, err := open(r.Path, 0)
		if err != nil {
			return Tail{}, err
		}
		defer f.Close()
		limit := min(max(r.Max, 0), MaxFile)
		off := max(info.Size()-limit, 0)
		data, err := io.ReadAll(io.NewSectionReader(f, off, limit))
		return Tail{Data: data, Cut: off > 0}, err
	})
)

// FileState is what Stat tells of a path (symlinks followed).
type FileState struct {
	Regular, Dir bool
	Size         int64
}

type tailRequest struct {
	Path string
	Max  int64
}

// Tail is the end of a file.
type Tail struct {
	Data []byte
	Cut  bool // the file is longer
}

// ReadFile reads a regular file of at most MaxFile bytes as the tool user.
func ReadFile(path string) ([]byte, error) { return readOp.Do(path) }

// Stat looks at path as the tool user.
func Stat(path string) (FileState, error) { return statOp.Do(path) }

// MkdirAll creates a folder and its parents (0700) as the tool user.
func MkdirAll(path string) error {
	_, err := mkdirOp.Do(path)
	return err
}

// ReadTail reads at most limit bytes from the end of a file as the tool user.
func ReadTail(path string, limit int64) (Tail, error) {
	return tailOp.Do(tailRequest{Path: path, Max: limit})
}
