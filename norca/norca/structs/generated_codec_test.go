// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/shoenig/test/must"
)

// TestGeneratedCodec_CoversStructTypes checks that structs.generated.go is in
// step with the struct types of the package: every struct type, and every
// type defined over one (type AllocationDiff Allocation), has generated
// codec methods, and they decode every field the type encodes (its exported
// fields, under their codec tag names, with the fields of embedded structs
// inlined).
//
// The release builds use the generated codec (the tag codegen_generated). A
// type without methods of its own that embeds a type with them, such as
// WriteRequest, inherits the embedded type's methods and loses its own
// fields on the wire; a field added to a type without regenerating is lost
// the same way. Both happened to the restore reconcile (lab run
// 20261205-172445): the restore mark lost its restore ID, ClusterMetadata
// its RestoreID. This is the quick local check, for builds of unpushed
// branches too; the workflow generated.yml regenerates the file and compares
// it on every pull request. Run go generate ./norca/structs/ after changing
// a type.
func TestGeneratedCodec_CoversStructTypes(t *testing.T) {
	skip := generateSkipRegexp(t)

	specs := map[string]*ast.TypeSpec{}
	var names []string
	fset := token.NewFileSet()
	entries, err := os.ReadDir(".")
	must.NoError(t, err)
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") ||
			strings.HasSuffix(name, ".generated.go") {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, parser.SkipObjectResolution)
		must.NoError(t, err)
		for _, decl := range file.Decls {
			gen, ok := decl.(*ast.GenDecl)
			if !ok || gen.Tok != token.TYPE {
				continue
			}
			for _, spec := range gen.Specs {
				ts := spec.(*ast.TypeSpec)
				specs[ts.Name.Name] = ts
				names = append(names, ts.Name.Name)
			}
		}
	}

	generated, err := os.ReadFile("structs.generated.go")
	must.NoError(t, err)
	code := string(generated)

	var problems []string
	sort.Strings(names)
	for _, name := range names {
		ts := specs[name]
		if !ts.Name.IsExported() || ts.TypeParams != nil || ts.Assign != 0 || skip.MatchString(name) {
			continue
		}
		st := underlyingStruct(specs, ts.Type)
		if st == nil {
			continue
		}
		if !strings.Contains(code, "func (x *"+name+") CodecEncodeSelf(") {
			problems = append(problems, name+": no generated codec methods")
			continue
		}
		decoded := decodedFields(code, name)
		for _, field := range encodedFields(specs, st, map[*ast.StructType]bool{}) {
			if !decoded[field] {
				problems = append(problems, name+"."+field+": not in the generated codec")
			}
		}
	}
	must.SliceEmpty(t, problems, must.Sprintf("structs.generated.go is stale; run go generate ./norca/structs/: %s",
		strings.Join(problems, "; ")))
}

// generateSkipRegexp returns the expression of the types generate.sh leaves
// out of the generated codec (its -nr option).
func generateSkipRegexp(t *testing.T) *regexp.Regexp {
	t.Helper()
	script, err := os.ReadFile("generate.sh")
	must.NoError(t, err)
	m := regexp.MustCompile(`-nr="([^"]*)"`).FindSubmatch(script)
	must.NotNil(t, m, must.Sprint("generate.sh has no -nr option"))
	return regexp.MustCompile(string(m[1]))
}

// underlyingStruct returns the struct type of a type expression: a struct
// type, or a type of the package defined over one; nil otherwise.
func underlyingStruct(specs map[string]*ast.TypeSpec, expr ast.Expr) *ast.StructType {
	for range 10 {
		switch e := expr.(type) {
		case *ast.StructType:
			return e
		case *ast.Ident:
			ts, ok := specs[e.Name]
			if !ok {
				return nil
			}
			expr = ts.Type
		default:
			return nil
		}
	}
	return nil
}

// encodedFields returns the names the codec encodes a struct type's fields
// under: the exported fields by their codec tag name (or field name), not
// those tagged "-", with the fields of embedded struct types of the package
// inlined, as codecgen does.
func encodedFields(specs map[string]*ast.TypeSpec, st *ast.StructType, seen map[*ast.StructType]bool) []string {
	if seen[st] {
		return nil
	}
	seen[st] = true
	var fields []string
	for _, f := range st.Fields.List {
		tagName := ""
		if f.Tag != nil {
			if tag, err := strconv.Unquote(f.Tag.Value); err == nil {
				tagName, _, _ = strings.Cut(reflect.StructTag(tag).Get("codec"), ",")
			}
		}
		if tagName == "-" {
			continue
		}
		if len(f.Names) == 0 {
			// An embedded field: a struct type of the package is inlined.
			typ := f.Type
			if star, ok := typ.(*ast.StarExpr); ok {
				typ = star.X
			}
			if tagName == "" {
				if inner := underlyingStruct(specs, typ); inner != nil {
					fields = append(fields, encodedFields(specs, inner, seen)...)
					continue
				}
			}
			if ident, ok := typ.(*ast.Ident); ok && ident.IsExported() {
				fields = append(fields, fieldName(tagName, ident.Name))
			}
			continue
		}
		for _, n := range f.Names {
			if n.IsExported() {
				fields = append(fields, fieldName(tagName, n.Name))
			}
		}
	}
	return fields
}

// fieldName is the name a field is encoded under: its codec tag name, else
// its own.
func fieldName(tagName, name string) string {
	if tagName != "" {
		return tagName
	}
	return name
}

// decodedFields returns the field names the generated codec of a type
// decodes from a map.
func decodedFields(code, name string) map[string]bool {
	fields := map[string]bool{}
	start := strings.Index(code, "func (x *"+name+") codecDecodeSelfFromMap(")
	if start < 0 {
		return fields
	}
	body := code[start:]
	if end := strings.Index(body[1:], "\nfunc "); end >= 0 {
		body = body[:end+1]
	}
	for _, m := range regexp.MustCompile(`case "([^"]+)":`).FindAllStringSubmatch(body, -1) {
		fields[m[1]] = true
	}
	return fields
}
