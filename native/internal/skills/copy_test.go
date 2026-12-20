// SPDX-License-Identifier: Apache-2.0

package skills

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// nativeOnly are the skills that adjutant-acp does not have.
var nativeOnly = []string{"adjutant-background-jobs.md"}

// differing are the sections that differ because the runners do. All others
// must be the same in both modules.
var differing = map[string][]string{
	"adjutant-flow-worker.md": {"Sharkfin messages", "Background work", "Time limit", "Exit codes"},
	"adjutant-runtime.md":     {"Messages", "Sessions and restarts", "State and health: `adjutant drain`", "Profile changes", "Environment"},
}

// The modules are separate, so each has its own copy of this package.
func TestSameAsInACPModule(t *testing.T) {
	acp := filepath.Join("..", "..", "..", "acp", "internal", "skills")
	if _, err := os.Stat(acp); err != nil {
		t.Skip("the acp module is not here")
	}
	read := func(path string) string {
		t.Helper()
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	names := func(dir string) []string {
		paths, err := filepath.Glob(filepath.Join(dir, "*.md"))
		if err != nil {
			t.Fatal(err)
		}
		for i := range paths {
			paths[i] = filepath.Base(paths[i])
		}
		return paths
	}
	shared := names(acp)
	if got, want := names("."), append(slices.Clone(shared), nativeOnly...); !slices.Equal(got, slices.Sorted(slices.Values(want))) {
		t.Errorf("native has the skills %q, want %q", got, want)
	}

	for _, name := range append([]string{"skills.go", "skills_test.go"}, shared...) {
		want, got := read(filepath.Join(acp, name)), read(name)
		if len(differing[name]) == 0 {
			if got != want {
				t.Errorf("%s differs from the acp module", name)
			}
			continue
		}
		wantParts, gotParts := strings.Split(want, "\n## "), strings.Split(got, "\n## ")
		if len(wantParts) != len(gotParts) {
			t.Errorf("%s has other sections than in the acp module", name)
			continue
		}
		var diff []string
		for i := range gotParts {
			if gotParts[i] != wantParts[i] {
				title, _, _ := strings.Cut(gotParts[i], "\n")
				diff = append(diff, title)
			}
		}
		if !slices.Equal(diff, differing[name]) {
			t.Errorf("%s: the sections %q differ from the acp module, want %q", name, diff, differing[name])
		}
	}
}
