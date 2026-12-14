// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package lang

import (
	"strings"

	"github.com/hashicorp/hcl/v2"
)

// RegionsDir holds the values of a stack or a module in each region:
// regions/<region>.vars.hcl of its directory, a file for each region named
// exactly as the region. The loader lists the regions of the files
// (Stack.Regions, Module.Regions); the evaluation of a region reads the
// file of that region alone.
const RegionsDir = "regions"

// regionSuffix ends the name of the file of a region.
const regionSuffix = ".vars.hcl"

// isRegionName reports whether name is a name of a region a file of
// regions/ can be named after: every name Norca accepts for a region (not
// empty, no NUL), as one element of a path.
func isRegionName(name string) bool {
	return name != "" && !strings.ContainsAny(name, "\x00/")
}

// RegionFile is the path of the file of the values of a region, relative to
// the directory of its stack or module.
func RegionFile(region string) string { return RegionsDir + "/" + region + regionSuffix }

// regionOf is the region of the file at p, relative to the directory of a
// stack or a module: regions/<region>.vars.hcl, of a valid region name. Any
// other file of regions/ is an error, named name in it.
func regionOf(p, name string) (string, *hcl.Diagnostic) {
	base, ok := strings.CutPrefix(p, RegionsDir+"/")
	if ok {
		if region, ok := strings.CutSuffix(base, regionSuffix); ok && isRegionName(region) {
			return region, nil
		}
	}

	return "", regionsDiag(name)
}

// regionsDiag is the error of an entry of regions/ that is no file of a
// region.
func regionsDiag(name string) *hcl.Diagnostic {
	return &hcl.Diagnostic{
		Severity: hcl.DiagError, Summary: "Unknown file of regions/",
		Detail: name + " is not a file regions/ may have: it holds a file <region>.vars.hcl for each region, " +
			"named exactly as the region, and nothing else.",
	}
}
