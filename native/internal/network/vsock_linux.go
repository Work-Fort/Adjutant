// SPDX-License-Identifier: Apache-2.0

//go:build linux

package network

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"time"

	"golang.org/x/sys/unix"
)

// dialVsock connects a non-blocking AF_VSOCK stream socket to (cid, port).
// Cancelling ctx aborts the connect.
func dialVsock(ctx context.Context, cid, port uint32) (net.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	fd, err := unix.Socket(unix.AF_VSOCK, unix.SOCK_STREAM|unix.SOCK_NONBLOCK|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, dialError(cid, port, os.NewSyscallError("socket", err))
	}
	err = unix.Connect(fd, &unix.SockaddrVM{CID: cid, Port: port})
	if err != nil && !errors.Is(err, unix.EINPROGRESS) {
		_ = unix.Close(fd)
		return nil, dialError(cid, port, os.NewSyscallError("connect", err))
	}
	// A non-blocking fd gets a pollable File, so deadlines and Close work.
	f := os.NewFile(uintptr(fd), fmt.Sprintf("vsock:%d:%d", cid, port))
	if err != nil { // EINPROGRESS: wait until the socket is writable
		if err := waitConnected(ctx, f); err != nil {
			_ = f.Close()
			return nil, dialError(cid, port, err)
		}
	}
	return &vsockConn{File: f, local: VsockAddr{CID: unix.VMADDR_CID_ANY}, remote: VsockAddr{CID: cid, Port: port}}, nil
}

func waitConnected(ctx context.Context, f *os.File) error {
	rc, err := f.SyscallConn()
	if err != nil {
		return err
	}
	if d, ok := ctx.Deadline(); ok {
		_ = f.SetWriteDeadline(d)
	}
	stop := context.AfterFunc(ctx, func() { _ = f.SetWriteDeadline(time.Unix(1, 0)) })
	defer stop()
	var soErr error
	werr := rc.Write(func(fd uintptr) bool {
		n, err := unix.GetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_ERROR)
		if err != nil {
			soErr = err
			return true
		}
		if n == 0 {
			// Writable with no error: connected? Check with getpeername.
			if _, err := unix.Getpeername(int(fd)); err != nil {
				return false
			}
			return true
		}
		soErr = unix.Errno(n)
		return true
	})
	if err := ctx.Err(); err != nil {
		return err
	}
	if werr != nil {
		return werr
	}
	if soErr != nil {
		return os.NewSyscallError("connect", soErr)
	}
	return f.SetWriteDeadline(time.Time{})
}

func dialError(cid, port uint32, err error) error {
	return &net.OpError{Op: "dial", Net: VsockScheme, Addr: VsockAddr{CID: cid, Port: port}, Err: err}
}

// vsockConn is a connected AF_VSOCK socket as a net.Conn.
type vsockConn struct {
	*os.File
	local, remote VsockAddr
}

func (c *vsockConn) LocalAddr() net.Addr  { return c.local }
func (c *vsockConn) RemoteAddr() net.Addr { return c.remote }
