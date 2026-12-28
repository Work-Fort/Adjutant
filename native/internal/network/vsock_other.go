// SPDX-License-Identifier: Apache-2.0

//go:build !linux

package network

import (
	"context"
	"errors"
	"net"
)

// dialVsock fails: AF_VSOCK is only supported on Linux.
func dialVsock(context.Context, uint32, uint32) (net.Conn, error) {
	return nil, errors.New("the vsock transport is only supported on Linux")
}
