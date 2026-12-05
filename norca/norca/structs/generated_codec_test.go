// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/shoenig/test/must"
)

// TestGeneratedCodec_CoversStructTypes checks that structs.generated.go has
// codec methods for every struct type of the package (generate.sh with
// codecgen). The release builds use the generated codec (the tag
// codegen_generated): a type without methods of its own that embeds a type
// with them, such as WriteRequest, inherits the embedded type's methods and
// loses its own fields on the wire. A request then arrives without them, in
// Raft too: the restore mark lost its restore ID that way (lab run
// 20261205-172445). The tests run without the tag and cannot see it
// otherwise. Run go generate ./norca/structs/ after adding a type.
func TestGeneratedCodec_CoversStructTypes(t *testing.T) {
	entries, err := os.ReadDir(".")
	must.NoError(t, err)

	// The types generate.sh leaves out (its -nr expression).
	skip := regexp.MustCompile(`(^ACLCache$)|(^IdentityClaims$)`)

	var types []string
	fset := token.NewFileSet()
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
				if _, isStruct := ts.Type.(*ast.StructType); !isStruct || ts.TypeParams != nil ||
					!ts.Name.IsExported() || skip.MatchString(ts.Name.Name) {
					continue
				}
				types = append(types, ts.Name.Name)
			}
		}
	}

	generated, err := os.ReadFile("structs.generated.go")
	must.NoError(t, err)
	var missing []string
	for _, name := range types {
		if !strings.Contains(string(generated), "func (x *"+name+") CodecEncodeSelf(") {
			missing = append(missing, name)
		}
	}
	sort.Strings(missing)
	must.SliceEmpty(t, missing, must.Sprint("struct types without generated codec methods; run go generate ./norca/structs/"))
}
