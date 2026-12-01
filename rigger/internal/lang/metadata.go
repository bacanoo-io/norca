// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package lang

import (
	"fmt"
	"io"
	"io/fs"
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/gohcl"
	"github.com/hashicorp/hcl/v2/hclsyntax"

	"github.com/bacanoo-io/norca/rigger/internal/syntax"
	"github.com/bacanoo-io/norca/rigger/module"
	"github.com/bacanoo-io/norca/rigger/version"
)

// moduleName is the name of a module or of a release: the rule of the
// deployer (design 6.4).
var moduleName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)

// validVersion reports whether s is a version of a module or of a stack
// (design 7.2): one version.Parse takes, written as a tag, the index and
// the lock file write it, without a leading v. The metadata has no rule of
// its own, so that a version it takes is one the rest of Rigger reads.
func validVersion(s string) bool {
	v, err := version.Parse(s)

	return err == nil && v.String() == s
}

// metadataFile is metadata.hcl of a module.
type metadataFile struct {
	Module *moduleBlock `hcl:"module,block"`
	UI     *uiBlock     `hcl:"ui,block"`
}

type moduleBlock struct {
	Name        string         `hcl:"name"`
	Version     string         `hcl:"version,optional"`
	Description string         `hcl:"description,optional"`
	URL         string         `hcl:"url,optional"`
	License     string         `hcl:"license,optional"`
	Category    string         `hcl:"category,optional"`
	Keywords    []string       `hcl:"keywords,optional"`
	Icon        string         `hcl:"icon,optional"`
	Library     bool           `hcl:"library,optional"`
	Requires    *requiresBlock `hcl:"requires,block"`
}

type requiresBlock struct {
	Norca    string                 `hcl:"norca,optional"`
	Features []string               `hcl:"features,optional"`
	Modules  []*requiredModuleBlock `hcl:"module,block"`
}

type requiredModuleBlock struct {
	Name    string   `hcl:"name,label"`
	Source  string   `hcl:"source,optional"`
	Version string   `hcl:"version,optional"`
	When    string   `hcl:"when,optional"`
	Body    hcl.Body `hcl:",body"`
}

// rangeOf is where a body is, for a diagnostic.
func rangeOf(body hcl.Body) hcl.Range {
	if b, ok := body.(*hclsyntax.Body); ok {
		return b.SrcRange
	}

	return body.MissingItemRange()
}

type uiBlock struct {
	Tabs []*tabBlock `hcl:"tab,block"`
}

type tabBlock struct {
	Name  string `hcl:"name,label"`
	Label string `hcl:"label,optional"`
	Icon  string `hcl:"icon,optional"`
}

// decodeMetadata decodes metadata.hcl into m.
func (m *Module) decodeMetadata(file *hcl.File) hcl.Diagnostics {
	var md metadataFile

	diags := gohcl.DecodeBody(file.Body, nil, &md)
	if diags.HasErrors() {
		return diags
	}

	if md.Module == nil {
		return hcl.Diagnostics{errorAt(file.Body.MissingItemRange(), "Missing module block",
			"metadata.hcl of a module holds a module block with its name and version.")}
	}

	md2, moreDiags := md.Module.metadata(blockRange(file.Body, blockModule), blockModule)
	m.Metadata, diags = md2, append(diags, moreDiags...)

	if r := md.Module.Requires; r != nil {
		for _, rm := range r.Modules {
			m.requiredAt = append(m.requiredAt, rangeOf(rm.Body))
		}
	}

	if md.UI != nil {
		for _, t := range md.UI.Tabs {
			m.Tabs = append(m.Tabs, module.Tab{Name: t.Name, Label: t.Label, Icon: t.Icon})
		}
	}

	return diags
}

// metadata checks the block of a module or of a stack (what) and returns
// it as metadata.
func (b *moduleBlock) metadata(rng hcl.Range, what string) (module.Metadata, hcl.Diagnostics) {
	var diags hcl.Diagnostics

	if !moduleName.MatchString(b.Name) {
		diags = append(diags, errorAt(rng, "Invalid "+what+" name",
			fmt.Sprintf("%q is not a name: lower case letters, digits and -, at most 63.", b.Name)))
	}

	// A module of a stack's own needs no version (design 6.4); publishing
	// needs one.
	if b.Version != "" && !validVersion(b.Version) {
		diags = append(diags, errorAt(rng, "Invalid version",
			fmt.Sprintf("%q is not a semver version such as 1.2.0.", b.Version)))
	}

	// A catalog filters on the category and shows an icon of each.
	if b.Category != "" && !slices.Contains(module.Categories, b.Category) {
		diags = append(diags, errorAt(rng, "Invalid category",
			fmt.Sprintf("%q is not a category: %s.", b.Category, strings.Join(module.Categories, ", "))))
	}

	diags = append(diags, b.requiresDiags(rng)...)

	md := module.Metadata{
		Name: b.Name, Version: b.Version, Description: b.Description, URL: b.URL,
		License: b.License, Category: b.Category, Keywords: b.Keywords, Icon: b.Icon, Library: b.Library,
	}

	if r := b.Requires; r != nil {
		md.Requires = module.Requires{Norca: r.Norca, Features: r.Features}
		for _, rm := range r.Modules {
			md.Requires.Modules = append(md.Requires.Modules,
				module.RequiredModule{Name: rm.Name, Source: rm.Source, Version: rm.Version, When: rm.When})
		}
	}

	return md, diags
}

// requiresDiags checks the constraints of the requires block of b.
func (b *moduleBlock) requiresDiags(rng hcl.Range) hcl.Diagnostics {
	r := b.Requires
	if r == nil {
		return nil
	}

	var diags hcl.Diagnostics

	// The servers check requires.norca with the constraints of Rigger, the
	// ones of required_version.
	if r.Norca != "" {
		if _, err := version.ParseConstraint(r.Norca); err != nil {
			diags = append(diags, errorAt(rng, "Invalid Norca requirement",
				fmt.Sprintf("requires.norca %q is no version constraint such as \">= 0.3.0\" or \"~> 0.3\": %s.", r.Norca, err)))
		}
	}

	// A plan reads the version of a required module as requirement does.
	for _, rm := range r.Modules {
		if rm.Version == "" {
			continue
		}

		if _, err := version.ParseConstraint(rm.Version); err != nil {
			diags = append(diags, errorAt(rangeOf(rm.Body), "Invalid requirement",
				fmt.Sprintf("requires.module %q: %q is no version constraint such as \">= 0.3.0\" or \"~> 0.3\": %s.",
					rm.Name, rm.Version, err)))
		}
	}

	return diags
}

// stackMetadataFile is metadata.hcl of a published stack (design 7.5).
type stackMetadataFile struct {
	Stack *moduleBlock `hcl:"stack,block"`
	// UI has the tabs of the install form of the stack, as a module has.
	UI *uiBlock `hcl:"ui,block"`
}

// decodeMetadata decodes metadata.hcl of a stack: its stack block, with the
// name of the rigger block and a version.
func (s *Stack) decodeMetadata(file *hcl.File) hcl.Diagnostics {
	var md stackMetadataFile

	diags := gohcl.DecodeBody(file.Body, nil, &md)
	if diags.HasErrors() {
		return diags
	}

	rng := blockRange(file.Body, "stack")

	if md.Stack == nil {
		return hcl.Diagnostics{errorAt(rng, "Missing stack block",
			"metadata.hcl of a stack holds a stack block with its name and version.")}
	}

	meta, moreDiags := md.Stack.metadata(rng, "stack")
	diags = append(diags, moreDiags...)

	if md.UI != nil && s.Vars != nil {
		for _, t := range md.UI.Tabs {
			s.Vars.Tabs = append(s.Vars.Tabs, module.Tab{Name: t.Name, Label: t.Label, Icon: t.Icon})
		}
	}

	switch {
	case meta.Version == "":
		diags = append(diags, errorAt(rng, "Missing version", "A published stack has a version."))
	case meta.Library:
		diags = append(diags, errorAt(rng, "Library stack", "A stack is installed; library is an attribute of a module."))
	}

	s.Metadata = &meta

	return diags
}

// maxMetadataBytes bounds a metadata.hcl that ReadMetadata reads alone, as
// the file of a module is bounded.
const maxMetadataBytes = 1 << 20

// anyMetadataFile is metadata.hcl of a module or of a published stack.
type anyMetadataFile struct {
	Module *moduleBlock `hcl:"module,block"`
	Stack  *moduleBlock `hcl:"stack,block"`
	UI     *uiBlock     `hcl:"ui,block"`
}

// ReadMetadata reads the metadata.hcl of a module or a published stack in
// the directory dir of fsys and nothing else: what a catalog lists of a
// registry repository without loading each module.
func ReadMetadata(fsys fs.FS, dir string) (module.Metadata, hcl.Diagnostics) {
	name := path.Join(dir, "metadata.hcl")

	f, err := fsys.Open(name)
	if err != nil {
		return module.Metadata{}, hcl.Diagnostics{{Severity: hcl.DiagError, Summary: "No metadata", Detail: err.Error()}}
	}
	defer f.Close() //nolint:errcheck // read only

	src, err := io.ReadAll(io.LimitReader(f, maxMetadataBytes+1))
	if err != nil || len(src) > maxMetadataBytes {
		return module.Metadata{}, hcl.Diagnostics{{
			Severity: hcl.DiagError, Summary: "Unreadable metadata",
			Detail: fmt.Sprintf("%s can't be read, or has more than %d bytes.", name, maxMetadataBytes),
		}}
	}

	file, diags := syntax.ParseConfig(src, name)
	if diags.HasErrors() {
		return module.Metadata{}, diags
	}

	var md anyMetadataFile
	if diags := gohcl.DecodeBody(file.Body, nil, &md); diags.HasErrors() {
		return module.Metadata{}, diags
	}

	switch {
	case md.Module != nil:
		return md.Module.metadata(blockRange(file.Body, blockModule), blockModule)
	case md.Stack != nil:
		return md.Stack.metadata(blockRange(file.Body, "stack"), "stack")
	default:
		return module.Metadata{}, hcl.Diagnostics{errorAt(file.Body.MissingItemRange(), "Missing module block",
			"metadata.hcl holds a module or a stack block.")}
	}
}

// blockRange returns the range of the header of the first block of type
// typ in body, or the range where it is missing.
func blockRange(body hcl.Body, typ string) hcl.Range {
	content, _, _ := body.PartialContent(&hcl.BodySchema{Blocks: []hcl.BlockHeaderSchema{{Type: typ}}})
	if len(content.Blocks) == 0 {
		return body.MissingItemRange()
	}

	return content.Blocks[0].DefRange
}

// checkWhen checks that the when of each required module names a variable
// of m, as a plan reads it (isSettingOn of the engine): the first name of
// the path, with or without var. before it. It runs once the variables are
// read.
func (m *Module) checkWhen() hcl.Diagnostics {
	var diags hcl.Diagnostics

	for i, rm := range m.Metadata.Requires.Modules {
		if rm.When == "" {
			continue
		}

		name, _, _ := strings.Cut(strings.TrimPrefix(rm.When, "var."), ".")
		if _, ok := m.Variable(name); ok {
			continue
		}

		var rng hcl.Range
		if i < len(m.requiredAt) {
			rng = m.requiredAt[i]
		}

		diags = append(diags, errorAt(rng, "Invalid requirement",
			fmt.Sprintf("requires.module %q: when = %q names no variable of the module.", rm.Name, rm.When)))
	}

	return diags
}
