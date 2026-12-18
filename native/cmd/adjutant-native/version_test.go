// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"testing"
)

func TestVersionCommand(t *testing.T) {
	for _, args := range [][]string{{"version"}, {"--version"}, {"-version"}} {
		if !isVersionCommand(args) {
			t.Errorf("%q is not the version command", args)
		}
	}
	for _, args := range [][]string{nil, {"version", "x"}, {"drain"}, {"--check"}} {
		if isVersionCommand(args) {
			t.Errorf("%q is the version command", args)
		}
	}
	saved := version
	t.Cleanup(func() { version = saved })
	version = "v1.2.3"
	var out bytes.Buffer
	printVersion(&out)
	if out.String() != "v1.2.3\n" {
		t.Fatalf("got %q", out.String())
	}
	version = ""
	out.Reset()
	printVersion(&out)
	if want := adjutantVersion(); out.String() != want+"\n" && (want != "" || out.String() != "unknown\n") {
		t.Fatalf("got %q, want %q", out.String(), want)
	}
}
