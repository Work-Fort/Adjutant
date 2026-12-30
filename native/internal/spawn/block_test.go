// SPDX-License-Identifier: Apache-2.0

package spawn

import (
	"context"
	"errors"
	"testing"
)

func TestBlockStopsEveryChild(t *testing.T) {
	defer unblockForTest()
	Block(errors.New("self-check thread 7: uid"))
	cmd := Tool(context.Background(), "/", nil, "/bin/true")
	err := cmd.Run()
	if !errors.Is(err, ErrIsolation) {
		t.Fatalf("tool ran: %v", err)
	}
	if err := Runner(context.Background(), "true", nil).Run(); !errors.Is(err, ErrIsolation) {
		t.Fatalf("runner helper ran: %v", err)
	}
	unblockForTest()
	if err := Tool(context.Background(), "/", nil, "/bin/true").Run(); err != nil {
		t.Fatalf("after unblock: %v", err)
	}
}
