// SPDX-License-Identifier: Apache-2.0

package spawn

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// moduleRoot is the native module, two directories up from this package.
const moduleRoot = "../.."

// execAllowed are the only packages that may call exec.Command*: spawn itself,
// and test helpers that re-execute the test binary (never shipped).
var execAllowed = map[string]bool{
	"internal/spawn":               true,
	"internal/network/networktest": true,
	"internal/tlstest":             true,
}

// toolFilePackages run tool calls: they never open, read, write or stat a path
// themselves, since a tool may supply it (spawn.ReadFile does that work).
var toolFilePackages = map[string]bool{
	"internal/loop": true,
}

var bannedFileCalls = map[string]bool{
	"Open": true, "OpenFile": true, "ReadFile": true, "WriteFile": true,
	"Stat": true, "Lstat": true, "ReadDir": true, "Create": true,
}

type call struct {
	pkg, file string
	line      int
	name      string
}

// selectorCalls lists calls of pkgPath.Name in every non-test Go file of the
// module, with the import's local name taken into account.
func selectorCalls(t *testing.T, pkgPath string, names func(string) bool) []call {
	t.Helper()
	var calls []call
	fset := token.NewFileSet()
	err := filepath.WalkDir(moduleRoot, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if n := d.Name(); n == "testdata" || (strings.HasPrefix(n, ".") && n != "." && n != "..") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		f, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		local := ""
		for _, imp := range f.Imports {
			if p, _ := strconv.Unquote(imp.Path.Value); p == pkgPath {
				local = filepath.Base(pkgPath)
				if imp.Name != nil {
					local = imp.Name.Name
				}
			}
		}
		if local == "" || local == "_" {
			return nil
		}
		rel, _ := filepath.Rel(moduleRoot, filepath.Dir(path))
		ast.Inspect(f, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			if id, ok := sel.X.(*ast.Ident); ok && id.Name == local && names(sel.Sel.Name) {
				calls = append(calls, call{pkg: filepath.ToSlash(rel), file: path, line: fset.Position(sel.Pos()).Line, name: local + "." + sel.Sel.Name})
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return calls
}

// TestOnlySpawnStartsProcesses is the lint rule of design wi_b3fc4cb1 §4: every
// child process goes through spawn.Tool or spawn.Runner.
func TestOnlySpawnStartsProcesses(t *testing.T) {
	calls := selectorCalls(t, "os/exec", func(n string) bool { return n == "Command" || n == "CommandContext" })
	found := false
	for _, c := range calls {
		if c.pkg == "internal/spawn" {
			found = true
		}
		if !execAllowed[c.pkg] {
			t.Errorf("%s:%d: %s outside internal/spawn; use spawn.Tool or spawn.Runner", c.file, c.line, c.name)
		}
	}
	if !found {
		t.Error("the lint found no exec.Command in internal/spawn: the scan is broken")
	}
	for _, c := range selectorCalls(t, "os", func(n string) bool { return n == "StartProcess" }) {
		t.Errorf("%s:%d: %s; use spawn.Tool or spawn.Runner", c.file, c.line, c.name)
	}
	for _, c := range selectorCalls(t, "syscall", func(n string) bool { return n == "ForkExec" || n == "Exec" || n == "StartProcess" }) {
		t.Errorf("%s:%d: %s; use spawn.Tool or spawn.Runner", c.file, c.line, c.name)
	}
}

// TestToolCodeDoesNoFileWork bans file access in the tool loop: paths there may
// come from a tool, and the runner must not open them (design §4, #453 item 1).
func TestToolCodeDoesNoFileWork(t *testing.T) {
	for _, c := range selectorCalls(t, "os", func(n string) bool { return bannedFileCalls[n] }) {
		if toolFilePackages[c.pkg] {
			t.Errorf("%s:%d: %s in tool code; read through spawn.ReadFile", c.file, c.line, c.name)
		}
	}
	for _, c := range selectorCalls(t, "io/ioutil", func(string) bool { return true }) {
		if toolFilePackages[c.pkg] {
			t.Errorf("%s:%d: %s in tool code", c.file, c.line, c.name)
		}
	}
}
