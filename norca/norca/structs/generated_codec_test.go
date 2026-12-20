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
// step with the struct types of the package: every struct type, and every
// type defined over one (type AllocationDiff Allocation), has generated
// codec methods, and they decode every field the type encodes (its exported
// fields, under their codec tag names, with the fields of embedded structs
// inlined). The checks are in internal/codeccheck, shared with
// client/structs.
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
	// generate.sh hands every non-test file of the package to codecgen.
	problems, err := codeccheck.Problems(".", codeccheck.Options{Skip: generateSkipRegexp(t)})
	must.NoError(t, err)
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
