// SPDX-License-Identifier: Apache-2.0

package device

import "context"

// Controller is the running device support of one VM or container.
type Controller struct {
	cancel context.CancelFunc
	done   chan struct{}
	front  *front // nil unless Options.OnDemand
}

// StartController does what Start does and returns a handle on it. It ends when
// ctx ends or Close is called.
//
// With Options.OnDemand no phone is connected until a tool uses it: tools reach
// a front-proxy on the adb port that lists the lent phones and connects one
// when a command needs it (proxy.go).
func StartController(ctx context.Context, o Options) *Controller {
	ctx, cancel := context.WithCancel(ctx)
	w := newWatcher(o)
	c := &Controller{cancel: cancel, done: make(chan struct{})}
	if o.OnDemand {
		w.front = newFront(ctx, o)
		c.front = w.front
	}
	w.boot(ctx)
	go func() {
		defer close(c.done)
		w.run(ctx)
		if c.front != nil {
			c.front.close()
		}
	}()
	return c
}

// ProxyAddr is the address of the front-proxy, "" while it does not listen or
// without Options.OnDemand.
func (c *Controller) ProxyAddr() string {
	if c.front == nil {
		return ""
	}
	return c.front.addr()
}

// ReleaseIdle disconnects the connected phones so that another VM can use them;
// they stay listed. A phone that is still in use is disconnected as soon as its
// last stream closes. It does nothing without Options.OnDemand.
func (c *Controller) ReleaseIdle() {
	if c.front != nil {
		c.front.releaseIdle()
	}
}

// Close stops following the snapshot and waits for it. With Options.OnDemand it
// also closes the proxy and its streams, disconnects every phone and stops the
// adb server behind the proxy.
func (c *Controller) Close() {
	c.cancel()
	<-c.done
}
