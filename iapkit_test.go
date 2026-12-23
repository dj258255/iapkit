package iapkit

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"strings"
	"testing"
)

// kit의 공개 이름이 이 별칭 패키지에도 모두 있는지 본다. 빠지면 예전 주소를 쓰는 앱이 새 기능을 못 쓴다
func TestAliasesCoverKit(t *testing.T) {
	kit, root := exported(t, "kit"), exported(t, ".")
	if len(kit) < 40 {
		t.Fatalf("kit의 공개 이름을 %d개만 찾았다", len(kit))
	}
	for name := range kit {
		if !root[name] {
			t.Errorf("iapkit.go에 %s가 없다", name)
		}
	}
	for name := range root {
		if !kit[name] {
			t.Errorf("iapkit.go의 %s가 kit에 없다", name)
		}
	}
}

func exported(t *testing.T, dir string) map[string]bool {
	t.Helper()
	pkgs, err := parser.ParseDir(token.NewFileSet(), dir, func(i fs.FileInfo) bool { return !strings.HasSuffix(i.Name(), "_test.go") }, 0)
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	add := func(id *ast.Ident) {
		if id.IsExported() {
			names[id.Name] = true
		}
	}
	for _, f := range pkgs["iapkit"].Files {
		for _, d := range f.Decls {
			switch d := d.(type) {
			case *ast.FuncDecl:
				if d.Recv == nil {
					add(d.Name)
				}
			case *ast.GenDecl:
				for _, s := range d.Specs {
					switch s := s.(type) {
					case *ast.TypeSpec:
						add(s.Name)
					case *ast.ValueSpec:
						for _, n := range s.Names {
							add(n)
						}
					}
				}
			}
		}
	}
	return names
}
