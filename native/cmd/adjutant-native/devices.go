// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"

	"github.com/Work-Fort/Adjutant/native/internal/device"
	"github.com/Work-Fort/Adjutant/native/internal/idle"
)

// deviceController is what run uses of device.Controller.
type deviceController interface {
	ReleaseIdle()
	Close()
}

// Replaced by tests.
var (
	startDevices = func(ctx context.Context, o device.Options) deviceController {
		return device.StartController(ctx, o)
	}
	// deviceRecheck is how soon the idle turn loop looks again whether the
	// background tasks that keep the phones connected have ended.
	deviceRecheck = idle.PollInterval
)

// releaseDevices lets other VMs use the lent phones while a persistent runner
// waits between turns, unless background tasks run: they may still use a phone.
// Workers never call it: they keep their phones until they exit.
func releaseDevices(c deviceController, backgroundTasks int) {
	if backgroundTasks == 0 {
		c.ReleaseIdle()
	}
}
