package cli

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strings"
	"testing"
)

// A flag is bound to a field of its verb's options value, never to a
// package variable: a package variable is shared by every command that
// binds it and outlives the call, and a function that reads one depends on
// a flag its signature does not show. Taking the address of a package
// variable is how a flag is bound to one (StringVar(&x, …),
// newSecondsDuration(&x, …)), so no file of the package takes one.
func TestNoFlagInAPackageVariable(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	var parsed []*ast.File
	pkgVars := map[string]bool{}
	topSpecs := map[any]bool{}
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		parsed = append(parsed, f)
		for _, d := range f.Decls {
			if g, ok := d.(*ast.GenDecl); ok && g.Tok == token.VAR {
				for _, s := range g.Specs {
					topSpecs[s] = true
					for _, n := range s.(*ast.ValueSpec).Names {
						pkgVars[n.Name] = true
					}
				}
			}
		}
	}
	for _, f := range parsed {
		ast.Inspect(f, func(n ast.Node) bool {
			u, ok := n.(*ast.UnaryExpr)
			if !ok || u.Op != token.AND {
				return true
			}
			if id, ok := u.X.(*ast.Ident); ok && pkgVars[id.Name] && (id.Obj == nil || topSpecs[id.Obj.Decl]) {
				t.Errorf("%s: &%s takes the address of a package variable", fset.Position(u.Pos()), id.Name)
			}
			return true
		})
	}
}
