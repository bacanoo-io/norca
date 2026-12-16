// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package rigger

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/hashicorp/hcl/v2"

	"github.com/bacanoo-io/norca/rigger/internal/eval"
	"github.com/bacanoo-io/norca/rigger/internal/lang"
	"github.com/bacanoo-io/norca/rigger/source"
)

// CheckedSource is a module, a part or the plain files of a stack loaded
// from a package
// (LoadPackage, FetchPackage), as the engine checked it: what a host may
// decide by, an admission policy for one. Nothing of it is taken from the
// manifest of the package, nor from what the stack says of itself: the
// kind is that of the address the stack writes as the host has it
// (SourceTrust.Registry), the version the one its lock file pins, and
// Signed is set only for a signature the engine verified with a key the
// host holds: of the index that lists the version, or of the rules of the
// host. A key of the trust of the stack lets a source load where the trust
// requires a signature, and does not make it signed.
type CheckedSource struct {
	// Release is the release the source makes, as PackageSource.Release
	// names it; Part the part it belongs to, empty for the stack's own.
	Release string `json:"release"`
	Part    string `json:"part,omitempty"`
	// Kind is one of SourceRegistry, SourcePublished, SourceGit, SourceOCI
	// and SourceLocal. A source of a registry block of the stack whose
	// repository the host does not have as a registry is of SourceGit.
	Kind string `json:"kind"`
	// Source is the address of the block, without credentials
	// (source.Redact).
	Source  string `json:"source"`
	Version string `json:"version,omitempty"`
	// Signed is set for a source a key the host holds signed. A local
	// source is signed by what holds it: the published stack it is a file
	// of, else by nothing.
	Signed bool `json:"signed"`
}

// CheckedSources are the sources of a stack loaded from a package, in the
// order of the stack: the release of its plain files, its modules, then
// each part followed by the modules of its own stack. The plain files of a
// part have no entry of their own: their release is named like the part,
// and the entry of the part, whose files they are, is theirs. A local part
// without plain files has no entry: its stack.hcl is a file of the stack,
// as the stack's own is, and its modules have theirs, of their own kind. It
// is nil for a stack loaded otherwise.
func (s *Stack) CheckedSources() []CheckedSource {
	return slices.Clone(s.checked)
}

// ErrNotPackage is the error of an archive of a stack that is not a
// package: it has no PackageManifestFile.
var ErrNotPackage = errors.New("the stack is not a package")

// notPackage marks the diagnostic of an archive that is not a package
// (IsNotPackage).
type notPackage struct{}

// IsNotPackage reports diagnostics of LoadPackage that refuse an archive
// because it is not a package.
func IsNotPackage(diags hcl.Diagnostics) bool {
	return slices.ContainsFunc(diags, func(d *hcl.Diagnostic) bool {
		_, ok := d.Extra.(notPackage)

		return ok
	})
}

// cover is what vouches for the local sources of a stack: the published
// stack they are files of, else nothing, and then the trust rule of the
// stack, whose required signature refuses them.
type cover struct {
	// published is set for files of a published stack, signed when a key
	// the host holds signed it.
	published, signed bool
	// rule is the default trust rule of the stack, named what.
	rule eval.TrustRule
	what string
	// outer is the cover of the stack that takes a local part, whose
	// files are its files too.
	outer *cover
}

// allow refuses a local source of release under a rule that requires a
// signature, of the stack or of one that takes it as a local part, unless
// a published stack holds it.
func (c cover) allow(release string) error {
	if c.published {
		return nil
	}

	if c.outer != nil {
		if err := c.outer.allow(release); err != nil {
			return err
		}
	}

	if !c.rule.Require {
		return nil
	}

	return fmt.Errorf("%s: a local source cannot be signed, and %s requires a signature", release, c.what)
}

// packageCheck matches the sources a manifest records with the modules and
// parts of the loaded stack.
type packageCheck struct {
	// pkg is the fetcher of the package, which says the kind of a source
	// as the host has it.
	pkg *packageFetcher
	// recorded are the sources of the manifest by part and release.
	recorded map[[2]string]PackageSource
	out      []CheckedSource
}

// checkPackage checks a stack loaded from the package of the manifest m
// against it, release by release of the loaded stack, by the stack's own
// addresses and lock files: every release and part has its source in the
// manifest, of the kind, source, version and digest the stack loads, and
// the manifest records no other. A local source is refused where the
// trust of its stack requires a signature, unless it is a file of a
// published stack: origin, the published stack of FetchPackage (nil for a
// package that was sent), or a published part. It returns the sources as
// checked.
func (e *Engine) checkPackage(ctx context.Context, s *lang.Stack, m *PackageManifest, origin *StackOrigin) ([]CheckedSource, error) {
	c, err := newPackageCheck(e.pkg, m)
	if err != nil {
		return nil, err
	}

	// The signers of a published stack fetched are keys the host holds: no
	// trust of a stack takes part in its fetch (fetchStack).
	top := cover{published: origin != nil, signed: origin != nil && len(origin.Signers) > 0}

	if origin != nil {
		digest, err := lang.StackDigest(s)
		if err != nil {
			return nil, err
		}

		if digest != origin.Digest {
			return nil, fmt.Errorf("the files of the stack %s are not those of %s %s", s.Rigger.Name, source.Redact(origin.Source), origin.Version)
		}
	}

	if top.rule, err = e.defaultTrust(ctx, s); err != nil {
		return nil, err
	}

	top.what = "the trust of the stack " + s.Rigger.Name

	if err := c.plain(s, top); err != nil {
		return nil, err
	}

	if err := c.releases(s, "", "", top); err != nil {
		return nil, err
	}

	for _, p := range s.Parts {
		if err := e.checkPart(ctx, c, p, top); err != nil {
			return nil, err
		}
	}

	for _, ps := range m.Sources {
		if _, ok := c.recorded[[2]string{ps.Part, ps.Release}]; ok {
			return nil, fmt.Errorf("%s records %s %s for the release %s, which the stack does not have",
				PackageManifestFile, source.Redact(ps.Source), ps.Version, ps.Release)
		}
	}

	return c.out, nil
}

// newPackageCheck is the check of the sources the manifest m records, with
// the fetcher of the package pkg. A release recorded twice is refused.
func newPackageCheck(pkg *packageFetcher, m *PackageManifest) (*packageCheck, error) {
	c := &packageCheck{pkg: pkg, recorded: map[[2]string]PackageSource{}}

	for _, ps := range m.Sources {
		key := [2]string{ps.Part, ps.Release}
		if _, ok := c.recorded[key]; ok {
			return nil, fmt.Errorf("%s records the release %s twice", PackageManifestFile, ps.Release)
		}

		c.recorded[key] = ps
	}

	return c, nil
}

// checkPart checks the part p of a stack whose local sources top vouches
// for, and the modules of its stack.
func (e *Engine) checkPart(ctx context.Context, c *packageCheck, p *lang.StackPart, top cover) error {
	want, err := partSource(p)
	if err != nil {
		return err
	}

	// A published part vouches for its own files, its plain files among
	// them: the entry of the part is theirs (CheckedSources).
	if want.Kind != SourceLocal {
		inner := cover{published: true, signed: len(p.HostSigners) > 0}

		if err := c.add(want, inner.signed); err != nil {
			return err
		}

		return c.releases(p.Stack, p.Name+"-", p.Name, inner)
	}

	// A local part is files of the stack, under the trust of the stack and
	// then of its own. Its entry is that of its plain files, when it has
	// some; its modules of sources are checked as those of the stack are.
	rule, err := e.defaultTrust(ctx, p.Stack)
	if err != nil {
		return err
	}

	inner := cover{published: top.published, signed: top.signed, rule: rule, what: "the trust of the part " + p.Name, outer: &top}

	if err := c.take(want); err != nil {
		return err
	}

	if p.Stack.Plain != nil {
		if err := inner.allow(eval.PartPlainRelease(p) + " (the plain files of the part)"); err != nil {
			return err
		}

		c.out = append(c.out, c.checked(want, top.signed))
	}

	return c.releases(p.Stack, p.Name+"-", p.Name, inner)
}

// defaultTrust is the default trust rule of the stack s: of its trust
// block that names no registry, none without one.
func (e *Engine) defaultTrust(ctx context.Context, s *lang.Stack) (eval.TrustRule, error) {
	rules, diags := e.stackTrust(ctx, s)
	if diags.HasErrors() {
		return eval.TrustRule{}, diagsErr(diags)
	}

	return trustRule(rules, ""), nil
}

// plain adds the source of the release of the plain files of the stack s,
// when it has some. They are files of the stack, which no manifest records
// apart (the package holds them): a local source, as a module of the
// stack's own modules/ is, which cv vouches for or refuses.
func (c *packageCheck) plain(s *lang.Stack, cv cover) error {
	if s.Plain == nil {
		return nil
	}

	release := eval.StackPlainRelease(s)
	if err := cv.allow(release + " (the plain files of the stack)"); err != nil {
		return err
	}

	checked := CheckedSource{Release: release, Kind: SourceLocal, Source: s.Plain.Source, Signed: cv.signed}
	if s.Metadata != nil {
		checked.Version = s.Metadata.Version
	}

	c.out = append(c.out, checked)

	return nil
}

// releases checks the modules of the releases of the stack s, named
// prefix+name, of the part part, whose local sources cv vouches for.
func (c *packageCheck) releases(s *lang.Stack, prefix, part string, cv cover) error {
	for _, r := range s.Releases {
		want, err := releaseSource(r, prefix+r.Name, part)
		if err != nil {
			return err
		}

		signed := len(r.HostSigners) > 0

		if want.Kind == SourceLocal {
			if err := cv.allow(want.Release); err != nil {
				return err
			}

			signed = cv.signed
		}

		if err := c.add(want, signed); err != nil {
			return err
		}
	}

	return nil
}

// add checks the source want of a release of the loaded stack against the
// one the manifest records for the release, and adds it to the sources
// checked, signed or not.
func (c *packageCheck) add(want PackageSource, signed bool) error {
	if err := c.take(want); err != nil {
		return err
	}

	c.out = append(c.out, c.checked(want, signed))

	return nil
}

// take checks the source want of a release of the loaded stack against the
// one the manifest records for the release, which it takes from the
// sources the manifest records.
func (c *packageCheck) take(want PackageSource) error {
	key := [2]string{want.Part, want.Release}

	got, ok := c.recorded[key]
	if !ok {
		return fmt.Errorf("%s records no source of the release %s (%s %s)",
			PackageManifestFile, want.Release, source.Redact(want.Source), want.Version)
	}

	delete(c.recorded, key)

	if got.Kind != want.Kind || got.Source != want.Source || got.Version != want.Version || got.Digest != want.Digest {
		return fmt.Errorf("%s records the release %s as %s %s %s of the digest %s; the stack loads %s %s %s of the digest %s",
			PackageManifestFile, want.Release, got.Kind, source.Redact(got.Source), got.Version, got.Digest,
			want.Kind, source.Redact(want.Source), want.Version, want.Digest)
	}

	return nil
}

// checked is the source want as it was checked.
func (c *packageCheck) checked(want PackageSource, signed bool) CheckedSource {
	return CheckedSource{
		Release: want.Release, Part: want.Part, Kind: c.pkg.kind(want), Source: source.Redact(want.Source), Version: want.Version, Signed: signed,
	}
}
