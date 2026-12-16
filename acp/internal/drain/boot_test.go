// SPDX-License-Identifier: Apache-2.0

package drain

import (
	"context"
	"testing"
	"time"
)

func TestHoldBoot(t *testing.T) {
	c := NewController(Options{})
	end := c.HoldBoot(t.Context())
	for range 2 { // also a second drain
		c.Request()
		waitState(t, c, Drained)
		c.Cancel()
	}
	c.Request()
	waitState(t, c, Drained)

	ended, running := make(chan struct{}), make(chan bool, 1)
	go func() { end(); close(ended) }()
	go func() { running <- c.WaitRunning(t.Context()) }()
	select {
	case <-ended:
		t.Fatal("the boot ended during a drain")
	case <-running:
		t.Fatal("the boot went on during a drain")
	case <-time.After(50 * time.Millisecond):
	}
	c.Cancel()
	<-ended
	if !<-running {
		t.Error("WaitRunning reports a stop after a cancel")
	}

	// Now the turn loop is responsible.
	c.Request()
	time.Sleep(20 * time.Millisecond)
	if s, _ := c.Status(); s != Draining {
		t.Errorf("state %s after the boot, want draining", s)
	}
}

func TestHoldBootStopped(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	c := NewController(Options{})
	end := c.HoldBoot(ctx)
	c.Request()
	waitState(t, c, Drained)
	cancel()
	end()
	if c.WaitRunning(ctx) {
		t.Error("stopped during a drain, but WaitRunning reports that the boot goes on")
	}
	c.Cancel()
	if !c.WaitRunning(ctx) {
		t.Error("without a drain the boot itself handles the stop")
	}
}

func TestHealthWhileAwaitingSignIn(t *testing.T) {
	c := NewController(Options{})
	c.SetBoot(Boot{AwaitingSignIn: true})
	requireHealth(t, c, ReasonSignIn, awaitingSignInDetail)
	if _, failing := c.StartFailingSince(); failing {
		t.Error("waiting for a sign-in counts as a failed start")
	}
	c.SetBoot(Boot{})
	requireHealth(t, c, ReasonStarting, "")
	c.SetBoot(Boot{Ready: true})
	requireHealth(t, c, "", "")
}
