// SPDX-License-Identifier: Apache-2.0

package sharedhost

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

const nativeInternal = "github.com/Work-Fort/Adjutant/native/internal/"

// diskWriters are the functions that change a disk, or that build a store
// which does, by the import path of their package. "*" is every name in it.
var diskWriters = map[string][]string{
	"os": {
		"WriteFile", "Create", "CreateTemp", "Mkdir", "MkdirAll", "MkdirTemp", "OpenFile",
		"Rename", "Remove", "RemoveAll", "Link", "Symlink", "Truncate", "CopyFS", "OpenRoot", "OpenInRoot",
	},
	"io/ioutil":                   {"*"},
	nativeInternal + "statefile":  {"*"},
	nativeInternal + "hold":       {"NewStore"},
	nativeInternal + "sharedhost": {"NewFilePendingStore", "NewFileHandoffStore", "NewFileCursorStore"},
}

// localStoreFuncs are the functions of store.go through which the File stores,
// which are for local use only, write.
var localStoreFuncs = []string{"writeKeyFile", "removeKeyFile"}

// diskWrites lists the uses of diskWriters in src (nil: the file name), also
// those that do not call the function but pass it on. In store.go of this
// package the File stores may write, and nothing else.
func diskWrites(name string, src any) ([]string, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, name, src, parser.SkipObjectResolution)
	if err != nil {
		return nil, err
	}
	var found []string
	report := func(n ast.Node, what string) {
		found = append(found, fmt.Sprintf("%s: %s", fset.Position(n.Pos()), what))
	}
	banned := map[string][]string{} // by the local name of the import
	for _, imp := range file.Imports {
		importPath, _ := strconv.Unquote(imp.Path.Value)
		names, ok := diskWriters[importPath]
		if !ok {
			continue
		}
		local := path.Base(importPath)
		if imp.Name != nil {
			local = imp.Name.Name
		}
		if local == "." {
			report(imp, "dot import of "+importPath)
		}
		banned[local] = names
	}
	inThisPackage := file.Name.Name == "sharedhost"
	storeFile := inThisPackage && filepath.Base(name) == "store.go"
	for _, decl := range file.Decls {
		var self *ast.Ident // the name of the declared function is no use of it
		writes, usesHelpers := false, false
		if fn, ok := decl.(*ast.FuncDecl); ok {
			self = fn.Name
			writes = storeFile && fn.Recv == nil && slices.Contains(localStoreFuncs, fn.Name.Name)
			usesHelpers = storeFile && isFileStoreMethod(fn)
		}
		ast.Inspect(decl, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.SelectorExpr:
				if pkg, ok := n.X.(*ast.Ident); ok && !writes {
					if names := banned[pkg.Name]; slices.Contains(names, n.Sel.Name) || slices.Contains(names, "*") {
						report(n, pkg.Name+"."+n.Sel.Name)
					}
				}
			case *ast.Ident:
				if !inThisPackage || n == self {
					break
				}
				if slices.Contains(localStoreFuncs, n.Name) && !usesHelpers ||
					slices.Contains(diskWriters[nativeInternal+"sharedhost"], n.Name) {
					report(n, n.Name)
				}
			}
			return true
		})
	}
	return found, nil
}

// isFileStoreMethod reports whether fn is a method of a File*Store.
func isFileStoreMethod(fn *ast.FuncDecl) bool {
	if fn.Recv == nil {
		return false
	}
	recv := fn.Recv.List[0].Type
	if star, ok := recv.(*ast.StarExpr); ok {
		recv = star.X
	}
	id, ok := recv.(*ast.Ident)
	return ok && strings.HasPrefix(id.Name, "File") && strings.HasSuffix(id.Name, "Store")
}

// The packages that a Cloud shared host is made of write to no disk. Only the
// File stores do, and nothing in these packages uses them by itself. See
// TestCloudModeZeroHostDisk in sharkfinwatch for the same at run time.
func TestSharedHostPackagesWriteNoDisk(t *testing.T) {
	for _, pkg := range []string{"sharedhost", "combineread", "computesubmit", "sharkfinwatch", "../pkg/sharedhost"} {
		files, err := filepath.Glob(filepath.Join("..", pkg, "*.go"))
		if err != nil {
			t.Fatal(err)
		}
		files = slices.DeleteFunc(files, func(name string) bool {
			// local.go of the public package exports the disk stores, for local use.
			return strings.HasSuffix(name, "_test.go") || name == filepath.Join("..", "..", "pkg", "sharedhost", "local.go")
		})
		if len(files) == 0 {
			t.Errorf("no Go files of %s: was it moved?", pkg)
		}
		for _, name := range files {
			found, err := diskWrites(name, nil)
			if err != nil {
				t.Fatal(err)
			}
			for _, use := range found {
				t.Errorf("%s: a shared host must not write to the local disk (Cloud mode)", use)
			}
		}
	}
}

// The check itself finds what it should.
func TestDiskWritesFindsWriters(t *testing.T) {
	for _, c := range []struct {
		name, file, src string
		want            int
	}{
		{"reads and lookalikes", "x.go", `package x; import "os"; func f(s S) { os.ReadFile("a"); os.Getenv("b"); s.Create("c") }`, 0},
		{"each listed call", "x.go", `package x; import "os"; func f() { os.WriteFile("", nil, 0); os.Create(""); os.CreateTemp("", ""); os.Mkdir("", 0); os.MkdirAll("", 0); os.MkdirTemp("", ""); os.OpenFile("", 0, 0) }`, 7},
		{"renamed import", "x.go", `package x; import disk "os"; func f() { disk.Create("a") }`, 1},
		{"dot import", "x.go", `package x; import . "os"; func f() { Create("a") }`, 1},
		{"function value", "x.go", `package x; import "os"; var create = os.Create`, 1},
		{"statefile", "x.go", `package x; import "` + nativeInternal + `statefile"; func f() { statefile.Write("a", nil) }`, 1},
		{"disk stores", "x.go", `package x; import ("` + nativeInternal + `hold"; "` + nativeInternal + `sharedhost"); func f() { hold.NewStore("a"); sharedhost.NewFileCursorStore("a") }`, 2},
		{"File store in store.go", "store.go", `package sharedhost; import "os"; func writeKeyFile() { os.Create("a") }; func NewFileCursorStore() {}; func (s *FileCursorStore) Save() { writeKeyFile() }`, 0},
		{"other code in store.go", "store.go", `package sharedhost; import "os"; func f() { os.Create("a"); writeKeyFile() }; func (s *MemCursorStore) Save() { writeKeyFile() }`, 3},
		{"File store used elsewhere", "host.go", `package sharedhost; func f() { NewFilePendingStore("a"); writeKeyFile() }`, 2},
		{"store.go of another package", "store.go", `package x; import "os"; func writeKeyFile() { os.Create("a") }`, 1},
	} {
		if found, err := diskWrites(c.file, c.src); err != nil || len(found) != c.want {
			t.Errorf("%s: found %v, %v; want %d", c.name, found, err, c.want)
		}
	}
}
