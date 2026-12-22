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

// lintAllowed are packages that may start processes without this package:
// test helpers that re-run the test binary itself.
var lintAllowed = []string{
	"internal/spawn",
	"internal/network/networktest",
	"internal/tlstest",
}

// Every child process of the module starts through Tool or Runner
// (wi_b3fc4cb1 §4): no exec.Command, exec.CommandContext or os.StartProcess
// outside this package. Test files are exempt.
func TestNoExecOutsideSpawn(t *testing.T) {
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	var bad []string
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		if d.IsDir() {
			for _, a := range lintAllowed {
				if rel == a {
					return filepath.SkipDir
				}
			}
			if strings.HasPrefix(d.Name(), ".") || d.Name() == "testdata" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return err
		}
		names := map[string]string{} // local name -> import path
		for _, imp := range f.Imports {
			p, _ := strconv.Unquote(imp.Path.Value)
			name := filepath.Base(p)
			if imp.Name != nil {
				name = imp.Name.Name
			}
			names[name] = p
		}
		ast.Inspect(f, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			x, ok := sel.X.(*ast.Ident)
			if !ok {
				return true
			}
			switch {
			case names[x.Name] == "os/exec" && (sel.Sel.Name == "Command" || sel.Sel.Name == "CommandContext"),
				names[x.Name] == "os" && sel.Sel.Name == "StartProcess",
				names[x.Name] == "syscall" && (sel.Sel.Name == "ForkExec" || sel.Sel.Name == "StartProcess" || sel.Sel.Name == "Exec"):
				bad = append(bad, fset.Position(sel.Pos()).String())
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range bad {
		t.Errorf("%s: start child processes through internal/spawn (Tool or Runner)", b)
	}
}
