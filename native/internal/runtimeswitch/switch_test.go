// SPDX-License-Identifier: Apache-2.0

package runtimeswitch

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestTarget(t *testing.T) {
	on := func(string) string { return "/run/switch" }
	off := func(string) string { return "" }
	cases := []struct {
		getenv        func(string) string
		self, runtime string
		want          string
	}{
		{on, Native, "adjutant-acp", ACP},
		{on, ACP, "native", Native},
		{on, ACP, "adjutant-openai", Native},
		{on, Native, "adjutant-native", ""},
		{on, Native, "openai", ""},
		{on, Native, "", ""},
		{on, Native, "something-else", ""},
		{off, Native, "adjutant-acp", ""},
	}
	for _, c := range cases {
		if got := Target(c.getenv, c.self, c.runtime); got != c.want {
			t.Errorf("Target(%q, %q) = %q, want %q", c.self, c.runtime, got, c.want)
		}
	}
}

func TestRequest(t *testing.T) {
	path := filepath.Join(t.TempDir(), "next")
	getenv := func(k string) string {
		if k == FileEnv {
			return path
		}
		return ""
	}
	if err := Request(getenv, "acp"); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(path)
	if err != nil || string(b) != "adjutant-acp\n" {
		t.Fatalf("file = %q, %v", b, err)
	}
	if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %v, %v", fi.Mode(), err)
	}
	if left, _ := filepath.Glob(filepath.Join(filepath.Dir(path), ".runtime-switch-*")); len(left) != 0 {
		t.Fatalf("temporary files left: %v", left)
	}
	if err := Request(getenv, "nope"); err == nil {
		t.Fatal("unknown runtime accepted")
	}
	if err := Request(func(string) string { return "" }, "acp"); err == nil {
		t.Fatal("request without supervisor accepted")
	}
}

func TestServed(t *testing.T) {
	none := func(string) string { return "" }
	sup := func(k string) string {
		if k == FileEnv {
			return "/run/adjutant/runtime"
		}
		return ""
	}
	for _, tc := range []struct {
		getenv func(string) string
		self   string
		want   []string
	}{
		{none, ACP, []string{ACP}},
		{none, Native, []string{Native}},
		{none, "adjutant-openai", []string{Native}},
		{sup, ACP, []string{ACP, Native}},
		{sup, Native, []string{Native, ACP}},
		{sup, "custom", []string{"custom"}},
	} {
		if got := Served(tc.getenv, tc.self); !slices.Equal(got, tc.want) {
			t.Errorf("Served(%q) = %v, want %v", tc.self, got, tc.want)
		}
	}
}
