// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/internal/codeccheck"
)

// TestGeneratedCodec_CoversStructTypes checks that structs.generated.go is in
// step with the struct types of the package, as the test of the same name in
// norca/structs does (internal/codeccheck): every struct type of the files
// codecgen reads (the go:generate line of structs.go) has generated codec
// methods that decode all its fields, and no struct type of another file
// embeds a type with a codec, such as structs.QueryOptions.
//
// The release builds use the generated codec (the tag codegen_generated). The
// snapshot request of the data migration (AllocSnapshotRequest) was in a file
// of its own: it took the codec of the QueryOptions it embeds and lost its
// AllocID on the wire (lab run 20261220-201850), while the tests, built
// without the tag, passed. ResyncPending and SelfDrain had no codec either.
// The workflow generated.yml regenerates the file and compares it on every
// pull request. Run go generate ./client/structs/ after changing a type.
func TestGeneratedCodec_CoversStructTypes(t *testing.T) {
	problems, err := codeccheck.Problems(".", codeccheck.Options{Inputs: generateInputs(t)})
	must.NoError(t, err)
	must.SliceEmpty(t, problems, must.Sprintf("structs.generated.go is stale; run go generate ./client/structs/: %s",
		strings.Join(problems, "; ")))
}

// generateInputs returns the files the go:generate line of structs.go hands
// to codecgen: its arguments that are Go files, but the output file.
func generateInputs(t *testing.T) []string {
	t.Helper()
	src, err := os.ReadFile("structs.go")
	must.NoError(t, err)
	m := regexp.MustCompile(`(?m)^//go:generate (.*codecgen.*)$`).FindSubmatch(src)
	must.NotNil(t, m, must.Sprint("structs.go has no go:generate line of codecgen"))
	var inputs []string
	for _, arg := range strings.Fields(string(m[1])) {
		if strings.HasSuffix(arg, ".go") && !strings.HasSuffix(arg, ".generated.go") {
			inputs = append(inputs, arg)
		}
	}
	must.SliceNotEmpty(t, inputs, must.Sprint("the go:generate line of structs.go names no input file"))
	return inputs
}
