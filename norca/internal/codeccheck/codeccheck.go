// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

// Package codeccheck checks that the msgpack codec codecgen generated for a
// package (its structs.generated.go) is in step with the struct types of the
// package. The release builds use the generated codec (the tag
// codegen_generated): a type without generated methods that embeds a type
// with them inherits the embedded type's methods and loses its own fields on
// the wire, and a field added without regenerating is lost the same way.
// The tests of norca/structs and client/structs call Problems.
package codeccheck

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Options describe how codecgen generates the codec of a package.
type Options struct {
	// Generated is the generated file, structs.generated.go if empty.
	Generated string

	// Inputs are the files codecgen reads; empty means every non-test file
	// of the package.
	Inputs []string

	// Skip matches the types codecgen leaves out (its -nr option); nil
	// means none.
	Skip *regexp.Regexp
}

// typeSpec is a type declaration of the package and the file it is in.
type typeSpec struct {
	spec *ast.TypeSpec
	file string
}

// Problems returns what is out of step between the struct types of the
// package in dir and its generated codec, one entry per problem:
//
//   - every exported struct type of an input file, and every type defined
//     over one (type AllocationDiff Allocation), has generated codec methods,
//     and they decode every field the type encodes (its exported fields,
//     under their codec tag names, with the fields of embedded struct types
//     of the package inlined);
//   - a struct type of a file codecgen does not read embeds no type that has
//     a codec, directly or through an embedded type of the package: a type
//     of another package (such as structs.QueryOptions) or a type with
//     generated methods. It would inherit that codec.
func Problems(dir string, opts Options) ([]string, error) {
	if opts.Generated == "" {
		opts.Generated = "structs.generated.go"
	}
	specs, names, err := parseTypes(dir)
	if err != nil {
		return nil, err
	}
	generated, err := os.ReadFile(filepath.Join(dir, opts.Generated))
	if err != nil {
		return nil, err
	}
	code := string(generated)
	inputs := map[string]bool{}
	for _, f := range opts.Inputs {
		inputs[f] = true
	}

	var problems []string
	for _, name := range names {
		ts := specs[name]
		if !ts.spec.Name.IsExported() || ts.spec.TypeParams != nil || ts.spec.Assign != 0 ||
			(opts.Skip != nil && opts.Skip.MatchString(name)) {
			continue
		}
		st := underlyingStruct(specs, ts.spec.Type)
		if st == nil {
			continue
		}
		if len(inputs) > 0 && !inputs[ts.file] {
			if via := inheritedCodec(specs, code, st, map[*ast.StructType]bool{}); via != "" {
				problems = append(problems, fmt.Sprintf(
					"%s (%s): embeds %s, which has a codec; it is not in a file codecgen reads (%s)",
					name, ts.file, via, strings.Join(opts.Inputs, ", ")))
			}
			continue
		}
		if !hasCodec(code, name) {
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
	return problems, nil
}

// parseTypes returns the type declarations of the non-test, non-generated Go
// files of dir, by name, and the names sorted.
func parseTypes(dir string) (map[string]typeSpec, []string, error) {
	specs := map[string]typeSpec{}
	var names []string
	fset := token.NewFileSet()
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, nil, err
	}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") ||
			strings.HasSuffix(name, ".generated.go") {
			continue
		}
		file, err := parser.ParseFile(fset, filepath.Join(dir, name), nil, parser.SkipObjectResolution)
		if err != nil {
			return nil, nil, err
		}
		for _, decl := range file.Decls {
			gen, ok := decl.(*ast.GenDecl)
			if !ok || gen.Tok != token.TYPE {
				continue
			}
			for _, spec := range gen.Specs {
				ts := spec.(*ast.TypeSpec)
				specs[ts.Name.Name] = typeSpec{spec: ts, file: name}
				names = append(names, ts.Name.Name)
			}
		}
	}
	sort.Strings(names)
	return specs, names, nil
}

func hasCodec(code, name string) bool {
	return strings.Contains(code, "func (x *"+name+") CodecEncodeSelf(")
}

// inheritedCodec returns the embedded type through which a struct type would
// get a codec it does not own, or "".
func inheritedCodec(specs map[string]typeSpec, code string, st *ast.StructType, seen map[*ast.StructType]bool) string {
	if seen[st] {
		return ""
	}
	seen[st] = true
	for _, f := range st.Fields.List {
		if len(f.Names) != 0 {
			continue
		}
		typ := f.Type
		if star, ok := typ.(*ast.StarExpr); ok {
			typ = star.X
		}
		switch t := typ.(type) {
		case *ast.SelectorExpr:
			// A type of another package: the struct packages of the module
			// have generated codecs, so take it as one.
			if x, ok := t.X.(*ast.Ident); ok {
				return x.Name + "." + t.Sel.Name
			}
			return t.Sel.Name
		case *ast.Ident:
			if hasCodec(code, t.Name) {
				return t.Name
			}
			if inner := underlyingStruct(specs, t); inner != nil {
				if via := inheritedCodec(specs, code, inner, seen); via != "" {
					return t.Name + " (" + via + ")"
				}
			}
		}
	}
	return ""
}

// underlyingStruct returns the struct type of a type expression: a struct
// type, or a type of the package defined over one; nil otherwise.
func underlyingStruct(specs map[string]typeSpec, expr ast.Expr) *ast.StructType {
	for range 10 {
		switch e := expr.(type) {
		case *ast.StructType:
			return e
		case *ast.Ident:
			ts, ok := specs[e.Name]
			if !ok {
				return nil
			}
			expr = ts.spec.Type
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
func encodedFields(specs map[string]typeSpec, st *ast.StructType, seen map[*ast.StructType]bool) []string {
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
