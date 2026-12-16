// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package rigger

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"path"
	"slices"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclwrite"
	"github.com/zclconf/go-cty/cty"

	"github.com/bacanoo-io/norca/rigger/internal/lang"
	"github.com/bacanoo-io/norca/rigger/oplog"
)

// VendoredStack is a stack whose every module and part is local: the files of
// the stack directory at their paths relative to it, the vendored ones among
// them, and what was vendored.
type VendoredStack struct {
	Files    map[string][]byte
	Vendored []VendoredSource
}

// VendoredSource is one remote source written into the stack: a module block
// or a part block whose source was rewritten, in the order of the stack, a
// part followed by the modules of its own stack.
type VendoredSource struct {
	// Release is the name of the release, <part>-<release> for a module of
	// a part, or the part name.
	Release string
	Part    bool
	Source  string
	Version string
	// Dir is the new local source as the block names it now:
	// "./vendor/modules/..." or "./parts/<name>/..." in the stack, and
	// "./modules/vendor/..." in the stack of a part.
	Dir string
	// Kind, Digest and Signatures are those of the source in the manifest
	// of a package (PackageSource).
	Kind       string
	Digest     string
	Signatures []string
}

// The directories of a vendored stack. A module of a source of the stack lies
// in vendor/modules/<slug>/ of the stack directory; a published part in
// parts/<part name>/; a module of a source of a part in modules/vendor/<slug>/
// of the part's stack directory, since a local part carries its modules in
// its own modules/. Under each, the files keep their paths in the repository
// they were fetched from, so the paths between a module and its child
// modules, and between a stack and its own modules, hold.
const (
	vendorModulesDir = "vendor/modules"
	vendorPartsDir   = "parts"
	partVendorDir    = "modules/vendor"
)

// The attributes of a module or part block that vendoring rewrites.
const (
	attrSource  = "source"
	attrVersion = "version"
)

// VendorStack turns the synced stack in the directory dir of root into one
// whose every module and part is local, so that it loads and evaluates
// without a fetcher. The stack is loaded as LoadStack does, its lock file
// resolving and fetching the modules and parts of sources. Each of them is
// copied into the stack directory (vendor/modules/<slug>/, parts/<name>/; a
// part's own modules of sources into modules/vendor/<slug>/ of its stack),
// where <slug> is <source>@<version> with every rune outside [A-Za-z0-9._-]
// replaced by _. The source of its block is rewritten to that directory and
// its version removed. A source is copied once however many blocks name it.
// The lock file of the stack and of each part, and every file or
// directory whose name starts with a dot, are left out. A local module or
// part outside the stack directory is refused: the files of the directory
// could not carry it. So is a stack with a metadata.hcl, a published stack:
// its own modules lie in its modules/, where a vendored module does not. A
// file vendoring would write over another content, as of a stale vendor/
// of the stack or of two sources of the same slug, is refused. With errors
// in the diagnostics the stack is empty.
func (e *Engine) VendorStack(ctx context.Context, root fs.FS, dir string) (_ VendoredStack, retDiags hcl.Diagnostics) {
	defer e.recoverDiags(ctx, "stack.vendor", &retDiags)

	ctx, span := oplog.Start(ctx, e.logger, slog.LevelInfo, "stack.vendor", "dir", dir)

	v, diags := e.vendorStack(ctx, root, dir)
	span.End(ctx, diagsErr(diags))

	return v, diags
}

func (e *Engine) vendorStack(ctx context.Context, root fs.FS, dir string) (VendoredStack, hcl.Diagnostics) {
	s, diags := lang.LoadStack(ctx, root, dir, e.langLimits())
	if s != nil && s.Metadata != nil {
		return VendoredStack{}, append(diags, &hcl.Diagnostic{
			Severity: hcl.DiagError, Summary: "Published stack",
			Detail: s.Dir + " has a metadata.hcl: it is a published stack, which a registry carries with its own modules. " +
				"Vendor a stack that takes it as a part.",
		})
	}

	if !diags.HasErrors() {
		diags = append(diags, e.resolveLocked(ctx, s)...)
	}

	if !diags.HasErrors() {
		diags = append(diags, checkInStackDir(s)...)
	}

	if diags.HasErrors() {
		return VendoredStack{}, diags
	}

	v := &vendoring{files: map[string][]byte{}}

	moreDiags := v.vendor(s)
	if diags = append(diags, moreDiags...); moreDiags.HasErrors() {
		return VendoredStack{}, diags
	}

	return VendoredStack{Files: v.files, Vendored: v.vendored}, diags
}

// checkInStackDir refuses a local module or part of the stack that lies
// outside its directory.
func checkInStackDir(s *lang.Stack) hcl.Diagnostics {
	var diags hcl.Diagnostics

	outside := func(rng hcl.Range, dirs []string) {
		for _, d := range dirs {
			if !inDir(s.Dir, d) {
				diags = append(diags, diagAt(rng, "Outside the stack directory", fmt.Sprintf(
					"%s is outside %s, the directory of the stack: a vendored stack is the files of its directory. "+
						"Move the module into modules/ or the part into parts/ of the stack.", d, s.Dir)))

				return
			}
		}
	}

	for _, r := range s.Releases {
		if r.Address == nil && r.Module != nil {
			outside(r.Block.DefRange, moduleDirs(r.Module))
		}
	}

	for _, p := range s.Parts {
		if p.Address == nil && p.Stack != nil {
			outside(p.Block.DefRange, localDirs(p.Stack))
		}
	}

	return diags
}

// inDir reports whether the path p of a root lies in its directory dir.
func inDir(dir, p string) bool {
	dir, p = path.Clean(dir), path.Clean(p)

	return dir == "." || p == dir || strings.HasPrefix(p, dir+"/")
}

// vendoring is the vendoring of one stack: the files written so far, by
// their paths relative to the stack directory, and the blocks rewritten.
type vendoring struct {
	files    map[string][]byte
	vendored []VendoredSource
}

// vendoredCopy is a source copied into the files, and the directory it was
// copied to.
type vendoredCopy struct {
	module SourcedModule
	dir    string
}

// copiedTo is the directory a source was copied to, empty when it was not:
// the same version of the same module, by isSame and its digest.
func copiedTo(copies []vendoredCopy, m SourcedModule) string {
	for _, c := range copies {
		if c.module.isSame(m) && c.module.Digest == m.Digest {
			return c.dir
		}
	}

	return ""
}

// lockedSource is the source a lock entry pins, as isSame compares sources.
func lockedSource(l *lang.LockedModule) SourcedModule {
	return SourcedModule{Source: l.Source, Version: l.Version, Repository: l.Repository, Path: l.Path, Commit: l.Commit, Digest: l.Digest}
}

// vendorSlug is the directory of a version of a source in a vendored stack:
// <source>@<version> with every rune outside [A-Za-z0-9._-] replaced by _.
// Two sources may have one slug (a/b and a_b): vendoring refuses the second
// (vendoring.modules).
func vendorSlug(src, version string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r >= 'A' && r <= 'Z', r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '.', r == '_', r == '-':
			return r
		}

		return '_'
	}, src+"@"+version)
}

// vendor writes the files of the stack s, its modules of sources and its
// published parts into v, and rewrites the blocks of all of them.
func (v *vendoring) vendor(s *lang.Stack) hcl.Diagnostics {
	if err := v.copy(s.Root, []string{s.Dir}, s.Dir, ""); err != nil {
		return errorDiags("Stack not vendored", err)
	}

	delete(v.files, lang.LockFile)

	sources, err := v.modules(s, "", vendorModulesDir, "", "")
	if err != nil {
		return errorDiags("Stack not vendored", err)
	}

	var (
		diags  hcl.Diagnostics
		copies []vendoredCopy
	)

	for _, p := range s.Parts {
		if p.Address == nil {
			moreDiags := v.localPart(s, p)
			if diags = append(diags, moreDiags...); moreDiags.HasErrors() {
				return diags
			}

			continue
		}

		if p.Stack == nil || p.Locked == nil {
			return append(diags, diagAt(p.Block.DefRange, "Stack not vendored", fmt.Sprintf("The part %q is not loaded.", p.Name)))
		}

		// A published stack two parts take is copied for the first.
		m := lockedSource(p.Locked)
		copied := copiedTo(copies, m)
		into := cmp.Or(copied, path.Join(vendorPartsDir, p.Name, p.Stack.Dir))

		ps, err := partSource(p)
		if err != nil {
			return append(diags, errorDiags("Stack not vendored", err)...)
		}

		src := "./" + into
		sources[blockRef{blockType: "part", label: p.Name}] = src
		v.vendored = append(v.vendored, VendoredSource{
			Release: p.Name, Part: true, Source: p.Source, Version: p.Locked.Version, Dir: src,
			Kind: ps.Kind, Digest: ps.Digest, Signatures: ps.Signatures,
		})

		if copied != "" {
			continue
		}

		copies = append(copies, vendoredCopy{module: m, dir: into})

		moreDiags := v.part(p, into)
		if diags = append(diags, moreDiags...); moreDiags.HasErrors() {
			return diags
		}
	}

	return append(diags, rewriteSources(v.files, ".", sources)...)
}

// localPart vendors the modules of sources of the local part p of the stack
// s, whose files are written already, into modules/vendor/ of the part, and
// rewrites its blocks. Its lock file is left out: every module of it is
// local now.
func (v *vendoring) localPart(s *lang.Stack, p *lang.StackPart) hcl.Diagnostics {
	if p.Stack == nil {
		return hcl.Diagnostics{diagAt(p.Block.DefRange, "Stack not vendored", fmt.Sprintf("The part %q is not loaded.", p.Name))}
	}

	into := relDir(s.Dir, p.Stack.Dir)
	delete(v.files, path.Join(into, lang.LockFile))

	sources, err := v.modules(p.Stack, into, partVendorDir, p.Name+"-", p.Name)
	if err != nil {
		return errorDiags("Stack not vendored", fmt.Errorf("the part %s: %w", p.Name, err))
	}

	return rewriteSources(v.files, into, sources)
}

// part writes the published stack of a part into the directory into of the
// files, its own modules with it and its modules of sources into
// modules/vendor/ of it, and rewrites its blocks. Its lock file is left out:
// every module of it is local now.
func (v *vendoring) part(p *lang.StackPart, into string) hcl.Diagnostics {
	partRoot := path.Join(vendorPartsDir, p.Name)

	if err := v.copy(p.Stack.Root, localDirs(p.Stack), "", partRoot); err != nil {
		return errorDiags("Stack not vendored", fmt.Errorf("the part %s: %w", p.Name, err))
	}

	delete(v.files, path.Join(into, lang.LockFile))

	sources, err := v.modules(p.Stack, into, partVendorDir, p.Name+"-", p.Name)
	if err != nil {
		return errorDiags("Stack not vendored", fmt.Errorf("the part %s: %w", p.Name, err))
	}

	return rewriteSources(v.files, into, sources)
}

// modules copies the modules of sources of the stack s, whose directory is
// dir of the files, into base/<slug>/ of it, and returns the new sources of
// their blocks. prefix is put before the names of the releases in Vendored;
// part is the part the stack is of, empty for the stack itself. A
// directory holds one source: a second source of the same slug is an
// error, not merged into the files of the first.
func (v *vendoring) modules(s *lang.Stack, dir, base, prefix, part string) (map[blockRef]string, error) {
	sources := map[blockRef]string{}

	var copies []vendoredCopy

	for _, r := range s.Releases {
		if r.Address == nil {
			continue
		}

		if r.Module == nil || r.Locked == nil {
			return nil, fmt.Errorf("the module of the release %s is not loaded", r.Name)
		}

		m := lockedSource(r.Locked)

		into := copiedTo(copies, m)
		if into == "" {
			into = path.Join(base, vendorSlug(r.Source, r.Locked.Version))

			// The directory name is not unique to a source (vendorSlug):
			// another source of the same name is not merged into it.
			if i := slices.IndexFunc(copies, func(c vendoredCopy) bool { return c.dir == into }); i >= 0 {
				other := copies[i].module

				return nil, fmt.Errorf("%s %s and %s %s would both be vendored into %s: the names of their directories are the same, "+
					"as every character outside [A-Za-z0-9._-] of a source becomes _, or one source has two contents; "+
					"a vendored stack takes one of them", other.Source, other.Version, r.Source, r.Locked.Version, path.Join(dir, into))
			}

			if err := v.copy(r.Module.Root, moduleDirs(r.Module), "", path.Join(dir, into)); err != nil {
				return nil, fmt.Errorf("%s %s: %w", r.Source, r.Locked.Version, err)
			}

			copies = append(copies, vendoredCopy{module: m, dir: into})
		}

		ps, err := releaseSource(r, prefix+r.Name, part)
		if err != nil {
			return nil, err
		}

		src := "./" + path.Join(into, r.Module.Dir)
		sources[blockRef{blockType: "module", label: r.Name}] = src
		v.vendored = append(v.vendored, VendoredSource{
			Release: prefix + r.Name, Source: r.Source, Version: r.Locked.Version, Dir: src,
			Kind: ps.Kind, Digest: ps.Digest, Signatures: ps.Signatures,
		})
	}

	return sources, nil
}

// copy writes the regular files under dirs of root into the files: a path
// relative to from (empty for the root itself) lands under to. Files and
// directories whose name starts with a dot are left out (stackFiles). A file
// already written with another content is refused: one source would replace
// the files of another, or of the stack.
func (v *vendoring) copy(root fs.FS, dirs []string, from, to string) error {
	files, err := stackFiles(root, dirs)
	if err != nil {
		return err
	}

	for _, p := range slices.Sorted(maps.Keys(files)) {
		rel := p
		if from != "" && from != "." {
			rel = strings.TrimPrefix(p, from+"/")
		}

		name := path.Join(to, rel)
		if old, ok := v.files[name]; ok && !bytes.Equal(old, files[p]) {
			return fmt.Errorf("%s would be written over with another content: a file of the stack or of another source "+
				"lies there (a stale vendor/, or two sources of the same directory name); remove it", name)
		}

		v.files[name] = files[p]
	}

	return nil
}

// blockRef is a block of a stack file by its type and its label.
type blockRef struct {
	blockType, label string
}

// rewriteSources sets the source of each block of sources, and removes its
// version, in the top-level .hcl files of the directory dir of files. Only a
// file with such a block is written again, formatted.
func rewriteSources(files map[string][]byte, dir string, sources map[blockRef]string) hcl.Diagnostics {
	if len(sources) == 0 {
		return nil
	}

	found := map[blockRef]bool{}

	for _, name := range slices.Sorted(maps.Keys(files)) {
		if path.Dir(name) != path.Clean(dir) || path.Ext(name) != ".hcl" {
			continue
		}

		f, diags := hclwrite.ParseConfig(files[name], name, hcl.InitialPos)
		if diags.HasErrors() {
			return diags
		}

		changed := false

		for _, b := range f.Body().Blocks() {
			if len(b.Labels()) != 1 {
				continue
			}

			ref := blockRef{blockType: b.Type(), label: b.Labels()[0]}

			src, ok := sources[ref]
			if !ok {
				continue
			}

			b.Body().SetAttributeValue(attrSource, cty.StringVal(src))
			b.Body().RemoveAttribute(attrVersion)

			found[ref], changed = true, true
		}

		if changed {
			files[name] = hclwrite.Format(f.Bytes())
		}
	}

	var missing []string

	for ref := range sources {
		if !found[ref] {
			missing = append(missing, fmt.Sprintf("%s %q", ref.blockType, ref.label))
		}
	}

	if len(missing) == 0 {
		return nil
	}

	slices.Sort(missing)

	return hcl.Diagnostics{{
		Severity: hcl.DiagError, Summary: "Source not rewritten",
		Detail: fmt.Sprintf("No top-level file of %s has the blocks %s.", dir, strings.Join(missing, ", ")),
	}}
}
