// SPDX-License-Identifier: Apache-2.0

package spawn

import (
	"context"
	"errors"
	"testing"
)

func TestBlockStopsToolsOnly(t *testing.T) {
	defer unblockForTest()
	Block(errors.New("self-check thread 7: uid"))
	cmd := Tool(context.Background(), "/bin/true", nil, Options{Dir: "/"})
	err := cmd.Run()
	if !errors.Is(err, ErrIsolation) {
		t.Fatalf("tool ran: %v", err)
	}
	if r, _ := Runner(context.Background(), "true", nil, Options{}); r != nil && errors.Is(r.Err, ErrIsolation) {
		t.Fatal("runner helper blocked")
	}
	unblockForTest()
	if err := Tool(context.Background(), "/bin/true", nil, Options{Dir: "/"}).Run(); err != nil {
		t.Fatalf("after unblock: %v", err)
	}
}
