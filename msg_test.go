package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Every message a command returns must be a result: one without apply would reach the modal
// on top, or the pane, instead of being applied. A type is taken for such a message when its
// name ends in Msg.
func TestEveryMessageIsAResult(t *testing.T) {
	names, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	messages := make(map[string]bool) // Message type → whether it has a value apply(*model) tea.Cmd
	for _, name := range names {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		src, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		f, err := parser.ParseFile(fset, name, src, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, decl := range f.Decls {
			switch d := decl.(type) {
			case *ast.GenDecl:
				for _, spec := range d.Specs {
					if ts, ok := spec.(*ast.TypeSpec); ok && strings.HasSuffix(ts.Name.Name, "Msg") {
						if _, ok := ts.Type.(*ast.StructType); ok && !messages[ts.Name.Name] {
							messages[ts.Name.Name] = false
						}
					}
				}
			case *ast.FuncDecl:
				if recv, ok := isApply(d); ok {
					messages[recv] = true
				}
			}
		}
	}
	if len(messages) == 0 {
		t.Fatal("no message types found")
	}
	for name, ok := range messages {
		if !ok {
			t.Errorf("%s has no method apply(*model) tea.Cmd with a value receiver", name)
		}
	}
}

// isApply reports whether d is a method apply(*model) tea.Cmd on a value receiver, and of
// which type.
func isApply(d *ast.FuncDecl) (string, bool) {
	if d.Name.Name != "apply" || d.Recv == nil || len(d.Recv.List) != 1 {
		return "", false
	}
	recv, ok := d.Recv.List[0].Type.(*ast.Ident) // A pointer receiver is a *ast.StarExpr
	if !ok {
		return "", false
	}
	params, results := d.Type.Params.List, d.Type.Results
	if len(params) != 1 || len(params[0].Names) > 1 || results == nil || len(results.List) != 1 {
		return "", false
	}
	if star, ok := params[0].Type.(*ast.StarExpr); !ok || !isIdent(star.X, "model") {
		return "", false
	}
	sel, ok := results.List[0].Type.(*ast.SelectorExpr)
	if !ok || !isIdent(sel.X, "tea") || sel.Sel.Name != "Cmd" || len(results.List[0].Names) > 1 {
		return "", false
	}
	return recv.Name, true
}

func isIdent(e ast.Expr, name string) bool {
	id, ok := e.(*ast.Ident)
	return ok && id.Name == name
}
