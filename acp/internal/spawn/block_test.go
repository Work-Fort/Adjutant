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
	cmd := Tool(context.Background(), "/bin/true", nil, Options{Dir: "/"})
	err := cmd.Run()
	if !errors.Is(err, ErrIsolation) {
		t.Fatalf("tool ran: %v", err)
	}
	if _, err := Runner(context.Background(), "true", nil, Options{}); !errors.Is(err, ErrIsolation) {
		t.Fatalf("runner helper not blocked: %v", err)
	}
	unblockForTest()
	if err := Tool(context.Background(), "/bin/true", nil, Options{Dir: "/"}).Run(); err != nil {
		t.Fatalf("after unblock: %v", err)
	}
}
