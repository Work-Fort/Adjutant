// SPDX-License-Identifier: Apache-2.0

// Package boundary holds the guard on which files may import generated Proto
// types and third-party SDKs. It has no code of its own.
package boundary

import (
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// moduleRoot is this module, two directories up from this package.
const moduleRoot = "../.."

// rule names the only places that may import some external packages. Every
// other file of the module, also in a package added later, may not.
type rule struct {
	name string
	// imports are import paths; each also covers the packages below it.
	imports []string
	// packages may import them in any file. Only list a package that is an
	// adapter as a whole; subpackages are not covered.
	packages []string
	// files may import them in a package that also has core code.
	files []string
}

var rules = []rule{
	{
		name:    "Proto",
		imports: []string{"github.com/Work-Fort/Proto", "google.golang.org/protobuf"},
		packages: []string{
			"internal/combineread",
			"internal/computesubmit",
			"internal/device",
			"internal/flowclient",
			"internal/hive",
			"internal/holdclient",
			"internal/nexusexec",
			"internal/protoread",
			"internal/watch",
			"internal/webhook",
		},
		files: []string{
			"internal/cron/flow.go",
			"internal/drain/cli.go",
			"internal/hold/follow.go",
			"internal/hold/proto.go",
			"internal/hold/store.go",
			"internal/websearch/binding.go",
			"internal/websearch/wire.go",
		},
	},
	{
		name:     "Anthropic SDK",
		imports:  []string{"github.com/anthropics/anthropic-sdk-go"},
		packages: []string{"internal/anthropic"},
	},
	{
		name:     "WebSocket",
		imports:  []string{"github.com/coder/websocket"},
		packages: []string{"internal/nexusexec", "internal/sharkfinwatch"},
	},
	{
		name:     "age",
		imports:  []string{"filippo.io/age"},
		packages: []string{"internal/auth"},
	},
	{
		name:     "libcap",
		imports:  []string{"kernel.org/pub/linux/libs/security/libcap"},
		packages: []string{"internal/privdrop"},
	},
}

// testHelpers are packages that only tests import. Like _test.go files they
// may use any package, to check the wire encodings.
var testHelpers = []string{
	"internal/flowclient/flowtest",
	"internal/network/networktest",
	"internal/tlstest",
}

// covers reports whether r is about the import path imp.
func (r rule) covers(imp string) bool {
	return slices.ContainsFunc(r.imports, func(p string) bool {
		return imp == p || strings.HasPrefix(imp, p+"/")
	})
}

// allowedBy returns the entry of r that lets file (slash-separated, relative
// to the module) import what r covers, "" for none.
func (r rule) allowedBy(file string) string {
	if slices.Contains(r.files, file) {
		return file
	}
	if dir := file[:max(strings.LastIndexByte(file, '/'), 0)]; slices.Contains(r.packages, dir) {
		return dir
	}
	return ""
}

// TestNothingGoesAroundThePorts keeps generated Proto types and third-party
// SDKs in the adapters: core code (scheduling, lifecycle, provider selection,
// configuration) and the wiring in cmd/ use plain types, which the adapters
// translate. If it fails, translate the type in an adapter; do not add the
// file to the list. An entry that is no longer needed fails too.
func TestNothingGoesAroundThePorts(t *testing.T) {
	used := map[string]bool{} // rule name + " " + entry
	err := filepath.WalkDir(moduleRoot, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(moduleRoot, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			if rel != "." && (strings.HasPrefix(d.Name(), ".") || d.Name() == "testdata") || slices.Contains(testHelpers, rel) {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(rel, ".go") || strings.HasSuffix(rel, "_test.go") {
			return nil
		}
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, path, nil, parser.ImportsOnly)
		if err != nil {
			return err
		}
		for _, imp := range f.Imports {
			p, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				return err
			}
			for _, r := range rules {
				if !r.covers(p) {
					continue
				}
				entry := r.allowedBy(rel)
				if entry == "" {
					t.Errorf("%s:%d imports %s: only the %s adapters may", rel, fset.Position(imp.Pos()).Line, p, r.name)
					continue
				}
				used[r.name+" "+entry] = true
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rules {
		for _, entry := range slices.Concat(r.packages, r.files) {
			if !used[r.name+" "+entry] {
				t.Errorf("%s is listed for %s but does not import it: remove it from the list", entry, r.name)
			}
		}
	}
}

func TestRules(t *testing.T) {
	proto := rules[0]
	for file, want := range map[string]bool{
		"internal/hive/new.go":        true,
		"internal/hive/sub/new.go":    false,
		"internal/cron/flow.go":       true,
		"internal/cron/cron.go":       false,
		"internal/hold/hold.go":       false,
		"internal/worker/worker.go":   false,
		"internal/brandnew/a.go":      false,
		"cmd/adjutant/attachments.go": false,
		"main.go":                     false,
	} {
		if got := proto.allowedBy(file) != ""; got != want {
			t.Errorf("%s: allowed %v, want %v", file, got, want)
		}
	}
	for imp, want := range map[string]bool{
		"github.com/Work-Fort/Proto/wire":                    true,
		"google.golang.org/protobuf/proto":                   true,
		"google.golang.org/protobuf":                         true,
		"github.com/Work-Fort/Protocol":                      false,
		"github.com/Work-Fort/Adjutant/native/internal/hive": false,
	} {
		if got := proto.covers(imp); got != want {
			t.Errorf("%s: covered %v, want %v", imp, got, want)
		}
	}
}
