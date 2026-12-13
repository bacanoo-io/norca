// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package eval

import (
	"io/fs"
	"maps"
	"path"
	"slices"

	"github.com/hashicorp/hcl/v2"

	"github.com/bacanoo-io/norca/rigger/internal/lang"
)

// RegionValues are the values of the file of a region,
// regions/<region>.vars.hcl, in fsys, the directory of a stack or a module
// whose loader listed the regions of its files (lang.Stack.Regions,
// lang.Module.Regions). It returns the path of the file, relative to fsys,
// and its values; an empty path and no values when there is no file of the
// region. Only a file the loader listed is read, by the name it listed: on
// a file system that ignores case, regions/EU.vars.hcl is the file of EU and
// never of eu. Diagnostics name the file prefix/regions/<region>.vars.hcl.
func RegionValues(fsys fs.FS, regions []string, region, prefix string) (string, map[string]Input, hcl.Diagnostics) {
	if !slices.Contains(regions, region) {
		return "", nil, nil
	}

	file := lang.RegionFile(region)
	name := path.Join(prefix, file)

	src, err := fs.ReadFile(fsys, file)
	if err != nil {
		return "", nil, hcl.Diagnostics{{Severity: hcl.DiagError, Summary: "Region values not read", Detail: name + ": " + err.Error() + "."}}
	}

	inputs, diags := ParseValues(name, src)

	return file, inputs, diags
}

// WithRegionValues are inputs over the values of the file of a region of
// the module m: its variable default is below them, the inputs, what the
// release is given, above them. It returns inputs when m has no file of the
// region.
func WithRegionValues(m *lang.Module, region string, inputs map[string]Input) (map[string]Input, hcl.Diagnostics) {
	return withRegionValues(m.FS, m.Regions, region, m.Prefix, inputs)
}

// withRegionValues are inputs over the values of the file of a region of
// the files fsys (RegionValues).
func withRegionValues(fsys fs.FS, regions []string, region, prefix string, inputs map[string]Input) (map[string]Input, hcl.Diagnostics) {
	_, values, diags := RegionValues(fsys, regions, region, prefix)
	if diags.HasErrors() || len(values) == 0 {
		return inputs, diags
	}

	merged := maps.Clone(values)
	maps.Copy(merged, inputs)

	return merged, diags
}
