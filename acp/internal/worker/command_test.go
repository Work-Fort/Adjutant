// SPDX-License-Identifier: Apache-2.0

package worker

import (
	"context"
	"errors"
	"os/exec"
	"testing"
)

// A flow binary spawn.Runner cannot resolve fails to start with that error,
// and the call is not retried.
func TestFlowCommandMissingBinary(t *testing.T) {
	cmd := flowCommand(context.Background(), "adjutant-no-such-flow-binary", "items", "get")
	err := cmd.Run()
	var execErr *exec.Error
	if !errors.As(err, &execErr) {
		t.Fatalf("Run error = %v, want an *exec.Error", err)
	}
	if isTransient(&flowError{msg: err.Error(), err: err}) {
		t.Error("a missing binary is retried")
	}
}
