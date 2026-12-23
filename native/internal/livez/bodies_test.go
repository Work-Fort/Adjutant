// SPDX-License-Identifier: Apache-2.0

package livez

import (
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"slices"
	"testing"
)

// allowedBodies is the complete set of answers livez may give (design
// wi_b3fc4cb1, amendment 4). UID 1000 can reach this endpoint, so a new or
// longer answer needs a review: change this list only together with one.
var allowedBodies = map[string]string{
	"bodyOK":          "ok",
	"bodyStuck":       "stuck",
	"bodyStartFailed": "start_failed",
}

// TestBodySetIsFixed pins the values of the answer constants.
func TestBodySetIsFixed(t *testing.T) {
	got := map[string]string{"bodyOK": bodyOK, "bodyStuck": bodyStuck, "bodyStartFailed": bodyStartFailed}
	if !maps.Equal(got, allowedBodies) {
		t.Fatalf("answers %q, want exactly %q", got, allowedBodies)
	}
}

// TestOnlyFixedBodiesAreWritten reads livez.go and fails if check can return
// anything but one of the allowed constants, or if anything other than
// check's answer is written to the response.
func TestOnlyFixedBodiesAreWritten(t *testing.T) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "livez.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var returns, writes int
	ast.Inspect(f, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.FuncDecl:
			if n.Name.Name != "check" {
				return true
			}
			ast.Inspect(n.Body, func(n ast.Node) bool {
				r, ok := n.(*ast.ReturnStmt)
				if !ok {
					return true
				}
				returns++
				if len(r.Results) != 2 {
					t.Errorf("%s: check returns %d values, want 2", fset.Position(r.Pos()), len(r.Results))
					return true
				}
				id, ok := r.Results[1].(*ast.Ident)
				if !ok || allowedBodies[id.Name] == "" {
					t.Errorf("%s: check returns a body that is not one of %v", fset.Position(r.Pos()), slices.Sorted(maps.Keys(allowedBodies)))
				}
				return true
			})
			return false
		case *ast.CallExpr:
			sel, ok := n.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			switch sel.Sel.Name {
			case "Write", "WriteString", "Fprint", "Fprintf", "Fprintln", "Encode", "Error":
			default:
				return true
			}
			writes++
			pkg, _ := sel.X.(*ast.Ident)
			if pkg == nil || pkg.Name != "io" || sel.Sel.Name != "WriteString" || len(n.Args) != 2 {
				t.Errorf("%s: response written by something other than io.WriteString(w, body)", fset.Position(n.Pos()))
				return true
			}
			if arg, ok := n.Args[1].(*ast.Ident); !ok || arg.Name != "body" {
				t.Errorf("%s: io.WriteString writes something other than check's body", fset.Position(n.Pos()))
			}
		}
		return true
	})
	if returns == 0 {
		t.Fatal("check not found in livez.go")
	}
	if writes != 1 {
		t.Fatalf("%d response writes in livez.go, want exactly 1", writes)
	}
}
