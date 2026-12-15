// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package rigger

import (
	"encoding/json"
	"fmt"
	"path"
	"strings"

	"github.com/bacanoo-io/norca/rigger/internal/lang"
	"github.com/bacanoo-io/norca/rigger/sign"
	"github.com/bacanoo-io/norca/rigger/source"
)

// PackageFormat is the format of the manifest of a package.
const PackageFormat = "rigger.norca.io/package/v1"

// PackageManifestFile is the manifest of a package, at the root of its
// archive.
const PackageManifestFile = "rigger.package.json"

// The kinds of the sources of a package (PackageSource.Kind).
const (
	// SourceRegistry is a module of a registry: of the global registry, or
	// of a registry the stack names.
	SourceRegistry = "registry"
	// SourcePublished is a published stack taken as a part.
	SourcePublished = "published"
	// SourceGit is a module of a git repository named by its address.
	SourceGit = "git"
	// SourceOCI is a module of a repository of an OCI registry.
	SourceOCI = "oci"
	// SourceLocal is a module or a part of files that came with the stack:
	// nothing can sign them.
	SourceLocal = "local"
)

// PackageManifest says what a package holds: the stack and every source it
// uses, as the client resolved them.
type PackageManifest struct {
	// Format is PackageFormat.
	Format string `json:"format"`
	// Stack is the name of the stack.
	Stack string `json:"stack"`
	// Sources are the modules and parts of the stack in the order of the
	// stack: its modules, then each part followed by the modules of its own
	// stack.
	Sources []PackageSource `json:"sources"`
}

// PackageSource is one module or part of a package.
type PackageSource struct {
	// Release is the release the source makes: the name of the module
	// block, <part>-<name> for a module of a part, the part's name for a
	// part.
	Release string `json:"release"`
	// Part is the part the source belongs to, the part itself included;
	// empty for a module of the stack.
	Part string `json:"part,omitempty"`
	// Kind is one of SourceRegistry, SourcePublished, SourceGit, SourceOCI
	// and SourceLocal.
	Kind string `json:"kind"`
	// Source is the address of the block as written; Version the version
	// the lock file pinned, or that of the metadata of a local module.
	Source  string `json:"source"`
	Version string `json:"version,omitempty"`
	// Digest is the tree digest of the module or published stack, the one
	// a signature signs (rigger key sign).
	Digest string `json:"digest"`
	// Signatures are the signatures the source carries, each the JSON of a
	// signature of package sign; none for a local source.
	Signatures []string `json:"signatures,omitempty"`
	// Dir is the directory of the package that holds a source fetched by
	// its address (a module or a published part), as it was fetched: its
	// files at their paths in what was fetched, nothing rewritten, hidden
	// files left out. It is .rigger-sources/modules/<slug> or
	// .rigger-sources/parts/<slug> of the root of the package, <slug> being
	// <source>@<version> with every character outside [A-Za-z0-9._-]
	// written as _. Empty for a module or part that lies among the files of
	// the stack.
	Dir string `json:"dir,omitempty"`
}

// clone is a copy of m that shares nothing with it.
func (m *PackageManifest) clone() *PackageManifest {
	out := *m
	out.Sources = make([]PackageSource, len(m.Sources))

	for i, s := range m.Sources {
		s.Signatures = append([]string(nil), s.Signatures...)
		out.Sources[i] = s
	}

	return &out
}

// sourceKind is the kind of a source of a package: addr is the address of
// a module or a part, nil for a local one.
func sourceKind(addr *source.Request, part bool) string {
	switch {
	case addr == nil || addr.Kind == source.KindDirectory:
		return SourceLocal
	case part:
		return SourcePublished
	case addr.Kind == source.KindGlobal || addr.Registry != "":
		return SourceRegistry
	case addr.Kind == source.KindOCI:
		return SourceOCI
	default:
		return SourceGit
	}
}

// registryStandIn stands in for the repository of a registry a stack names
// when the address of a source of a manifest is read: the manifest does not
// carry the registries, and any git repository gives the same kind.
const registryStandIn = "https://registry.invalid/registry"

// isPartSource reports a source of a manifest that is a part itself, not a
// module: its release is the name of its part.
func isPartSource(ps PackageSource) bool { return ps.Part != "" && ps.Release == ps.Part }

// manifestKind is the kind the source ps of a manifest has by its address,
// as sourceKind tells it of a loaded stack, and the directory of the
// package it must lie in: none for a local path (./x, ../x), else
// <modules or parts dir>/<slug>.
func manifestKind(ps PackageSource) (kind, dir string, err error) {
	part := isPartSource(ps)

	if strings.HasPrefix(ps.Source, "./") || strings.HasPrefix(ps.Source, "../") {
		return sourceKind(nil, part), "", nil
	}

	reg, _, _ := strings.Cut(ps.Source, "/")

	req, err := source.Parse(ps.Source, map[string]string{reg: registryStandIn})
	if err != nil {
		return "", "", err
	}

	base := packageModulesDir
	if part {
		base = packagePartsDir
	}

	return sourceKind(&req, part), path.Join(base, vendorSlug(ps.Source, ps.Version)), nil
}

// encodeSignatures are the signatures as the manifest records them; nil
// for none.
func encodeSignatures(sigs []sign.Signature) ([]string, error) {
	if len(sigs) == 0 {
		return nil, nil
	}

	out := make([]string, 0, len(sigs))

	for _, s := range sigs {
		data, err := json.Marshal(s)
		if err != nil {
			return nil, err
		}

		out = append(out, string(data))
	}

	return out, nil
}

// decodeSignatures are the signatures of a source of a manifest.
func decodeSignatures(ps PackageSource) ([]sign.Signature, error) {
	out := make([]sign.Signature, 0, len(ps.Signatures))

	for _, text := range ps.Signatures {
		var s sign.Signature
		if err := json.Unmarshal([]byte(text), &s); err != nil {
			return nil, fmt.Errorf("a signature of %s %s: %w", source.Redact(ps.Source), ps.Version, err)
		}

		out = append(out, s)
	}

	return out, nil
}

// releaseSource is the source of the module of the release r, named
// release; part names the part it is of (empty for the stack's own).
func releaseSource(r *lang.StackRelease, release, part string) (PackageSource, error) {
	if r.Module == nil {
		return PackageSource{}, fmt.Errorf("the module of the release %s is not loaded", release)
	}

	digest, err := lang.Digest(r.Module)
	if err != nil {
		return PackageSource{}, fmt.Errorf("the module of the release %s: %w", release, err)
	}

	sigs, err := encodeSignatures(r.Signatures)
	if err != nil {
		return PackageSource{}, err
	}

	ps := PackageSource{
		Release: release, Part: part, Kind: sourceKind(r.Address, false), Source: r.Source,
		Version: r.Module.Metadata.Version, Digest: digest, Signatures: sigs,
	}

	if r.Locked != nil {
		ps.Version = r.Locked.Version
	}

	return ps, nil
}

// partSource is the source of the part p.
func partSource(p *lang.StackPart) (PackageSource, error) {
	if p.Stack == nil {
		return PackageSource{}, fmt.Errorf("the part %s is not loaded", p.Name)
	}

	digest, err := lang.StackDigest(p.Stack)
	if err != nil {
		return PackageSource{}, fmt.Errorf("the part %s: %w", p.Name, err)
	}

	sigs, err := encodeSignatures(p.Signatures)
	if err != nil {
		return PackageSource{}, err
	}

	ps := PackageSource{
		Release: p.Name, Part: p.Name, Kind: sourceKind(p.Address, true), Source: p.Source,
		Digest: digest, Signatures: sigs,
	}

	switch {
	case p.Locked != nil:
		ps.Version = p.Locked.Version
	case p.Stack.Metadata != nil:
		ps.Version = p.Stack.Metadata.Version
	}

	return ps, nil
}

// twoContents is the refusal of the source ps, of a source and version
// already packed or listed with another digest or other signatures: the
// package fetcher finds a source by its source and version.
func twoContents(ps PackageSource) error {
	return fmt.Errorf("%s %s is there twice, of two contents; a package holds one", source.Redact(ps.Source), ps.Version)
}
