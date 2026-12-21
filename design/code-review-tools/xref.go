// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

// Command xref prints, for one package directory, which non-test files use
// the top-level names (types, funcs, vars, consts, method names) declared in
// which other non-test files. It is a rough, name-based cross reference.
//
// Usage: xref <dir>
// Output lines: <user file> <declaring file> <count>
package main

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

func main() {
	dir := os.Args[1]
	fset := token.NewFileSet()
	entries, err := os.ReadDir(dir)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	files := map[string]*ast.File{}
	for _, e := range entries {
		n := e.Name()
		if !strings.HasSuffix(n, ".go") || strings.HasSuffix(n, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, filepath.Join(dir, n), nil, parser.SkipObjectResolution)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			continue
		}
		files[n] = f
	}
	decl := map[string]string{} // name -> file (methods: "M."+name)
	dup := map[string]bool{}
	add := func(name, file string) {
		if name == "_" || name == "init" {
			return
		}
		if prev, ok := decl[name]; ok && prev != file {
			dup[name] = true
			return
		}
		decl[name] = file
	}
	for n, f := range files {
		for _, d := range f.Decls {
			switch d := d.(type) {
			case *ast.FuncDecl:
				if d.Recv != nil {
					add("M."+d.Name.Name, n)
				} else {
					add(d.Name.Name, n)
				}
			case *ast.GenDecl:
				for _, s := range d.Specs {
					switch s := s.(type) {
					case *ast.TypeSpec:
						add(s.Name.Name, n)
					case *ast.ValueSpec:
						for _, id := range s.Names {
							add(id.Name, n)
						}
					}
				}
			}
		}
	}
	type key struct{ user, owner string }
	cnt := map[key]int{}
	for n, f := range files {
		ast.Inspect(f, func(x ast.Node) bool {
			switch x := x.(type) {
			case *ast.SelectorExpr:
				name := "M." + x.Sel.Name
				if o, ok := decl[name]; ok && !dup[name] && o != n {
					cnt[key{n, o}]++
				}
			case *ast.Ident:
				if o, ok := decl[x.Name]; ok && !dup[x.Name] && o != n {
					cnt[key{n, o}]++
				}
			}
			return true
		})
	}
	keys := make([]key, 0, len(cnt))
	for k := range cnt {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].user != keys[j].user {
			return keys[i].user < keys[j].user
		}
		return keys[i].owner < keys[j].owner
	})
	for _, k := range keys {
		fmt.Printf("%s %s %d\n", k.user, k.owner, cnt[k])
	}
}
