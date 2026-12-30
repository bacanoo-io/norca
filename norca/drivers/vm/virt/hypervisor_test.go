// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package virt

import (
	"go/build"
	"slices"
	"strings"
	"testing"

	"github.com/shoenig/test/must"
)

// TestImports keeps this package free of every hypervisor and of every system:
// it needs the standard library only, and each of its files is built everywhere.
func TestImports(t *testing.T) {
	for _, goos := range []string{"linux", "windows", "darwin"} {
		target := build.Default
		target.GOOS = goos
		target.CgoEnabled = false

		pkg, err := target.ImportDir(".", 0)
		must.NoError(t, err)
		must.SliceContains(t, pkg.GoFiles, "hypervisor.go")
		must.SliceEmpty(t, pkg.IgnoredGoFiles, must.Sprintf("files that are not built on %s", goos))

		for _, path := range pkg.Imports {
			// Only a path outside of the standard library begins with a host name.
			host, _, _ := strings.Cut(path, "/")
			must.StrNotContains(t, host, ".", must.Sprintf("%s is not in the standard library", path))
		}
	}
}

func TestPhase_String(t *testing.T) {
	var zero Phase
	must.Eq(t, PhaseUnknown, zero)
	must.Eq(t, "unknown", zero.String())
	must.Eq(t, "unknown", Phase(99).String())
	mustHaveOwnNames(t, PhaseUnknown, PhaseDefined, PhaseRunning, PhasePaused, PhaseNoSpace, PhaseEnded)
}

func TestReason_String(t *testing.T) {
	var zero Reason
	must.Eq(t, ReasonUnknown, zero)
	must.Eq(t, "unknown", zero.String())
	must.Eq(t, "unknown", Reason(99).String())
	mustHaveOwnNames(t, ReasonUnknown, ReasonShutdown, ReasonPowerOff, ReasonCrashed, ReasonOutOfMemory, ReasonFailed,
		ReasonHostRestart)
}

func mustHaveOwnNames[S interface{ String() string }](t *testing.T, values ...S) {
	t.Helper()
	var names []string
	for _, v := range values {
		must.NotEq(t, "", v.String())
		names = append(names, v.String())
	}
	slices.Sort(names)
	must.Len(t, len(values), slices.Compact(names))
}
