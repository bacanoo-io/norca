// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package rigger

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"path"
	"slices"
	"strings"

	"github.com/hashicorp/hcl/v2"

	"github.com/bacanoo-io/norca/rigger/internal/eval"
	"github.com/bacanoo-io/norca/rigger/internal/lang"
	"github.com/bacanoo-io/norca/rigger/oplog"
	"github.com/bacanoo-io/norca/rigger/sign"
	"github.com/bacanoo-io/norca/rigger/source"
	"github.com/bacanoo-io/norca/rigger/version"
)

// ErrNoFetcher is the error of a module of a source the engine can't fetch.
var ErrNoFetcher = errors.New("the engine has no fetcher of modules (rigger.WithFetcher)")

// resolveLocked loads the modules of the releases from sources as the lock
// file of the stack records them (design 8.3): the version, the tag and its
// commit, and the tree digest, which must match.
func (e *Engine) resolveLocked(ctx context.Context, s *lang.Stack) hcl.Diagnostics {
	var total int

	return e.resolveCounted(ctx, s, &total, nil)
}

// stackTrust evaluates the trust blocks of s, an evaluation of its own
// within the time of one (design 12.4).
func (e *Engine) stackTrust(ctx context.Context, s *lang.Stack) ([]eval.TrustRule, hcl.Diagnostics) {
	evalCtx, cancel := e.evaluationContext(ctx)
	defer cancel()

	return eval.StackTrust(evalCtx, s, e.limits.FileBytes, e.stepLimit())
}

// resolveCounted is resolveLocked of a stack or of the stack of a part;
// total counts the modules of them all against Limits.Modules. lp is set
// for the stack of a local part: its lock file is its own, and the trust
// of the stack that takes it goes over its own.
func (e *Engine) resolveCounted(ctx context.Context, s *lang.Stack, total *int, lp *localPart) hcl.Diagnostics {
	rules, diags := e.stackTrust(ctx, s)
	if diags.HasErrors() {
		return diags
	}

	for _, r := range s.Releases {
		if r.Address == nil && r.Module != nil {
			*total += moduleCount(r.Module)
		}
	}

	for _, r := range s.Releases {
		if *total > e.limits.Modules {
			return append(diags, e.tooManyModules(r.Block.DefRange))
		}

		if r.Address == nil {
			continue
		}

		moreDiags := e.resolveRelease(ctx, s, r, rules, lp)
		if diags = append(diags, moreDiags...); moreDiags.HasErrors() {
			continue
		}

		*total += moduleCount(r.Module)
		if *total > e.limits.Modules {
			return append(diags, e.tooManyModules(r.Block.DefRange))
		}
	}

	return append(diags, e.resolveLockedParts(ctx, s, rules, total)...)
}

// resolveRelease loads the module of the release r of a source of the
// stack s as its lock file records it, signed as rules, the trust of s,
// asks; lp is that of resolveCounted.
func (e *Engine) resolveRelease(ctx context.Context, s *lang.Stack, r *lang.StackRelease, rules []eval.TrustRule, lp *localPart) hcl.Diagnostics {
	rng := r.Block.DefRange

	entry := s.Lock.Module(r.Source)
	if entry == nil {
		return hcl.Diagnostics{diagAt(rng, "Not in the lock file", lp.notLocked(r.Source))}
	}

	if err := meets(r.Version, entry.Version); err != nil {
		return hcl.Diagnostics{diagAt(rng, "Lock file out of date", lp.of(err.Error()+"; "+lp.syncHint()+"."))}
	}

	fm, err := e.fetchLocked(ctx, r, entry)
	if err == nil {
		err = e.trust(rules, r, fm, entry.Signers)
	}

	if err == nil && lp != nil {
		err = e.trustOuter(lp.outer, r, fm)
	}

	if err != nil {
		return hcl.Diagnostics{diagAt(rng, "Module not loaded", lp.of(err.Error()+"."))}
	}

	r.Module, r.Locked = fm.module, entry

	return advisories(rng, r.Source, fm)
}

// moduleCount is the number of modules of a tree, as often as each is
// called.
func moduleCount(m *lang.Module) int {
	n := 1

	for _, c := range m.Children {
		if c.Module != nil {
			n += moduleCount(c.Module)
		}
	}

	return n
}

// tooManyModules is the diagnostic of a stack over Limits.Modules.
func (e *Engine) tooManyModules(rng hcl.Range) *hcl.Diagnostic {
	return diagAt(rng, "Too many modules", fmt.Sprintf(
		"The stack has more than %d modules with their child modules, the limit of the engine.", e.limits.Modules))
}

// trustRule is the rule of a registry, else the default rule (a trust
// block that names no registry), else none.
func trustRule(rules []eval.TrustRule, registry string) eval.TrustRule {
	var def eval.TrustRule

	for _, rule := range rules {
		switch rule.Registry {
		case "":
			def = rule
		case registry:
			return rule
		}
	}

	return def
}

// fetchedModule is a module fetched from a source.
type fetchedModule struct {
	module     *lang.Module
	origin     source.Origin
	signatures []sign.Signature
	// dir is the directory of the module in what was fetched; repository
	// the repository it was fetched from (fetchedFrom).
	dir, repository string
	// listed is set for a version the index of a registry lists: it is
	// taken only signed by a key of keys, the keys of its namespace.
	listed   bool
	keys     [][]byte
	warnings []string
	// hostSigners are the keys of the rules of the host that sign it
	// (verifyHostTrust).
	hostSigners []string
}

// advisories are the warnings the index of a registry records on the
// version of a module (design 7.3), shown by sync and plan; at rng, unless
// it names no file (a module fetched by its address).
func advisories(rng hcl.Range, src string, fm *fetchedModule) hcl.Diagnostics {
	var diags hcl.Diagnostics

	for _, w := range fm.warnings {
		d := &hcl.Diagnostic{
			Severity: hcl.DiagWarning, Summary: "Advisory",
			Detail: fmt.Sprintf("%s %s: %s", src, fm.origin.Version, w),
		}

		if rng.Filename != "" {
			d.Subject = rng.Ptr()
		}

		diags = append(diags, d)
	}

	return diags
}

// ErrNotTrusted is the error of a module the trust of the stack does not
// take (design 8.2).
var ErrNotTrusted = errors.New("not signed by a key the stack trusts")

// trust checks the signatures of a fetched module against the trust of the
// stack: the rule of its registry, else the default rule. A version an
// index lists needs a signature of a key of its namespace or of the rule.
// locked are the signers the lock file records, which must still sign. It
// sets the signatures and signers of the release.
func (e *Engine) trust(rules []eval.TrustRule, r *lang.StackRelease, fm *fetchedModule, locked []string) error {
	// A local source of a package (dir://) is signed by nothing: what it
	// carries is not looked at, and a rule that requires a signature refuses
	// it when the package is checked (checkPackage).
	if e.pkg != nil && sourceKind(r.Address, false) == SourceLocal {
		r.Signatures, r.Signers, r.HostSigners = nil, nil, nil

		return nil
	}

	content := moduleContent(r, fm)

	signers, err := verifyTrust(trustRule(rules, r.Address.Registry), content, locked)
	if err != nil {
		return err
	}

	held, err := heldSigners(content, fm.hostSigners)
	if err != nil {
		return err
	}

	r.Signatures, r.Signers, r.HostSigners = fm.signatures, joinSigners(signers, fm.hostSigners), held

	return nil
}

// trustOuter checks a module of a local part, which trust took by the trust
// of the part, against outer, the trust of the stack that takes the part:
// the files of the part are files of that stack, so its trust goes over
// them as over its own modules. The keys of outer that sign the module join
// its signers.
func (e *Engine) trustOuter(outer []eval.TrustRule, r *lang.StackRelease, fm *fetchedModule) error {
	if e.pkg != nil && sourceKind(r.Address, false) == SourceLocal {
		return nil
	}

	signers, err := verifyTrust(trustRule(outer, r.Address.Registry), moduleContent(r, fm), nil)
	if err != nil {
		return err
	}

	r.Signers = joinSigners(r.Signers, signers)

	return nil
}

// moduleContent is a fetched module of a release and what signs it.
func moduleContent(r *lang.StackRelease, fm *fetchedModule) signedContent {
	return signedContent{
		source: r.Source, version: fm.origin.Version, digest: fm.origin.Digest,
		signatures: fm.signatures, keys: fm.keys, listed: fm.listed,
		unindexed: r.Address.Kind == source.KindGlobal && !fm.listed,
	}
}

// signedContent is a fetched module or stack and what signs it.
type signedContent struct {
	source, version, digest string
	signatures              []sign.Signature
	// keys are the keys of the namespace of a version an index lists.
	keys   [][]byte
	listed bool
	// unindexed is set for content of the global registry without its index
	// (a cache, a bundle): the keys of its namespace are not known.
	unindexed bool
}

// verifyTrust verifies the signatures of fetched content with the keys of
// a trust rule and of its namespace; it returns the keys that sign it. A
// rule that requires a signature, or an index that lists the version,
// needs one; locked are the signers the lock file records, which must
// still sign. Without the index of the global registry only those of them
// are checked whose key the rule has: the digest of the lock pins the rest.
func verifyTrust(rule eval.TrustRule, c signedContent, locked []string) ([]string, error) {
	keys := make([]sign.PublicKey, 0, len(rule.Keys)+len(c.keys))

	for _, text := range rule.Keys {
		k, err := sign.ParsePublicKey([]byte(text))
		if err != nil {
			return nil, fmt.Errorf("a public key of the trust of the stack: %w", err)
		}

		keys = append(keys, k)
	}

	for _, text := range c.keys {
		k, err := sign.ParsePublicKey(text)
		if err != nil {
			return nil, fmt.Errorf("a public key of the namespace of %s: %w", c.source, err)
		}

		keys = append(keys, k)
	}

	signers := sign.Verify(c.digest, c.signatures, keys)

	if (rule.Require || c.listed) && len(signers) == 0 {
		return nil, fmt.Errorf("%s %s: %w", c.source, c.version, ErrNotTrusted)
	}

	for _, id := range locked {
		if c.unindexed && !slices.ContainsFunc(keys, func(k sign.PublicKey) bool { return k.ID == id }) {
			continue
		}

		if !slices.Contains(signers, id) {
			return nil, fmt.Errorf("%s %s: the lock file records a signature of %s, which no longer verifies; run rigger stack sync", c.source, c.version, id)
		}
	}

	return signers, nil
}

// verifyHostTrust verifies fetched content with the rules of the host for
// its source (source.Fetched.TrustedKeys): a signature by a key of each.
// They stand beside the trust of the stack, whose keys can't stand in. It
// returns the keys of the rules that sign the content.
func verifyHostTrust(rules [][]string, c signedContent) ([]string, error) {
	c.keys, c.listed = nil, false

	var signers []string

	for _, keys := range rules {
		ids, err := verifyTrust(eval.TrustRule{Require: true, Keys: keys}, c, nil)
		if err != nil {
			return nil, err
		}

		signers = joinSigners(signers, ids)
	}

	return signers, nil
}

// heldSigners are the keys that sign content of those the host holds, not
// the stack: the keys of the namespace of an index that lists it, and
// host, the keys of the rules of the host that sign it (verifyHostTrust).
// A key of the trust of the stack is not among them: the stack is what a
// client sends.
func heldSigners(c signedContent, host []string) ([]string, error) {
	c.listed = false

	signers, err := verifyTrust(eval.TrustRule{}, c, nil)
	if err != nil {
		return nil, err
	}

	return joinSigners(signers, host), nil
}

// joinSigners adds the key IDs of more to signers, each once.
func joinSigners(signers, more []string) []string {
	for _, id := range more {
		if !slices.Contains(signers, id) {
			signers = append(signers, id)
		}
	}

	return signers
}

// meets checks that a version meets a constraint; an empty constraint
// takes any version.
func meets(constraint, v string) error {
	if constraint == "" {
		return nil
	}

	c, err := version.ParseConstraint(constraint)
	if err != nil {
		return err
	}

	parsed, err := version.Parse(v)
	if err != nil {
		return err
	}

	if !c.Check(parsed) {
		return fmt.Errorf("the locked version %s does not meet %q", v, constraint)
	}

	return nil
}

// fetchLocked fetches the version a lock entry records and checks it.
func (e *Engine) fetchLocked(ctx context.Context, r *lang.StackRelease, entry *lang.LockedModule) (*fetchedModule, error) {
	req := *r.Address
	req.Version, req.Ref, req.Commit, req.Path = entry.Version, entry.Ref, entry.Commit, entry.Path
	req.Digest = entry.Digest

	if req.Kind == source.KindGlobal {
		// The repository of the version, for a tree in the cache when the
		// index can't be reached.
		req.Repository = entry.Repository
	}

	fm, err := e.fetchModule(ctx, req)
	if errors.As(err, new(*packageDigestError)) {
		return nil, fmt.Errorf("module %s: %w", r.Name, err)
	}

	if err != nil {
		return nil, err
	}

	if fm.origin.Digest != entry.Digest {
		return nil, fmt.Errorf("the content of %s %s is not what the lock file records (%s, now %s)",
			r.Source, entry.Version, entry.Digest, fm.origin.Digest)
	}

	return fm, nil
}

// fetchModule fetches and loads the module of a request, with its origin,
// its tree digest and its signatures.
func (e *Engine) fetchModule(ctx context.Context, req source.Request) (*fetchedModule, error) {
	if e.fetcher == nil {
		return nil, ErrNoFetcher
	}

	ctx, span := oplog.Start(ctx, e.logger, slog.LevelDebug, "module.fetch", "source", source.Redact(req.Source), "version", req.Version)

	fm, err := e.fetchAndLoad(ctx, req)
	span.End(ctx, err)

	return fm, err
}

func (e *Engine) fetchAndLoad(ctx context.Context, req source.Request) (*fetchedModule, error) {
	fetched, err := e.fetcher.Fetch(ctx, req)
	if err != nil {
		return nil, err
	}

	sigs, err := sign.ReadSignatures(fetched.FS, fetched.Dir)
	if err != nil {
		return nil, err
	}

	prefix := req.Source
	if req.Version != "" {
		prefix += "@" + req.Version
	}

	m, diags := lang.LoadAs(ctx, fetched.FS, fetched.Dir, prefix, e.langLimits())
	if diags.HasErrors() {
		return nil, diags
	}

	if want := moduleName(req); want != "" && m.Metadata.Name != want {
		return nil, fmt.Errorf("%s holds the module %q, not %q", req.Source, m.Metadata.Name, want)
	}

	digest, err := lang.Digest(m)
	if err != nil {
		return nil, err
	}

	// The digest a package records is never taken as it is: the files must
	// have it.
	if err := e.pkg.checkDigest(req, digest); err != nil {
		return nil, err
	}

	origin := fetched.Origin
	origin.Digest = digest

	fm := &fetchedModule{
		module: m, origin: origin, signatures: sigs, dir: path.Clean(fetched.Dir), repository: fetchedFrom(req, fetched.Origin),
	}

	if fetched.Listing != nil {
		if err := fm.checkListing(req, fetched.Listing); err != nil {
			return nil, err
		}
	}

	if err := fm.checkVersion(req); err != nil {
		return nil, err
	}

	fm.hostSigners, err = verifyHostTrust(fetched.TrustedKeys, signedContent{
		source: req.Source, version: fm.origin.Version, digest: fm.origin.Digest, signatures: fm.signatures,
	})
	if err != nil {
		return nil, err
	}

	return fm, nil
}

// fetchedFrom is the repository a version was fetched from: the one the
// source says (the global registry, by its index), else that of the
// request. It is what the lock file records, and what a cache and a bundle
// keep the version by.
func fetchedFrom(req source.Request, o source.Origin) string {
	if o.Repository != "" {
		return o.Repository
	}

	return req.Repository
}

// checkVersion checks the version a module was fetched as against the one
// its metadata says; a module fetched without a version is of the version
// of its metadata.
func (fm *fetchedModule) checkVersion(req source.Request) error {
	said := fm.module.Metadata.Version

	switch fm.origin.Version {
	case "":
		fm.origin.Version = said
	case said:
	default:
		return fmt.Errorf("%s: the tag %s is version %s, the metadata of the module says %q",
			req.Source, fm.origin.Ref, fm.origin.Version, said)
	}

	return nil
}

// checkListing checks a fetched version against what the index lists of it: the
// name and the tree digest; it adds the signatures of the index and the
// keys of the namespace.
func (fm *fetchedModule) checkListing(req source.Request, l *source.Listing) error {
	m := fm.module

	if m.Metadata.Name != l.Name {
		return fmt.Errorf("%s holds the module %q, the index lists %q", req.Source, m.Metadata.Name, l.Name)
	}

	if fm.origin.Digest != l.Digest {
		return fmt.Errorf("the content of %s %s is not what the index lists (%s, now %s)",
			req.Source, m.Metadata.Version, l.Digest, fm.origin.Digest)
	}

	statement, err := sign.Statement(l.Digest, l.Name, m.Metadata.Version)
	if err != nil {
		return err
	}

	for _, s := range l.Signatures {
		fm.signatures = append(fm.signatures, sign.Signature{Payload: statement, Signature: s.Signature})
	}

	fm.listed, fm.keys, fm.warnings = true, l.Keys, l.Warnings

	return nil
}

// moduleName is the name a module of a source must have: the last element
// of its path in a repository, the name of a module of the global
// registry; empty when the address does not say.
func moduleName(req source.Request) string {
	if req.Kind == source.KindGlobal {
		return req.Name
	}

	if req.Path == "." || req.Path == "" {
		return ""
	}

	return path.Base(req.Path)
}

// SyncStack resolves the versions of the modules of a stack from sources,
// fetches and verifies them, and returns the stack loaded with them and the
// new lock file (design 8.3, rigger stack sync). A locked version that still
// meets its constraint is kept unless upgrade is set.
func (e *Engine) SyncStack(ctx context.Context, root fs.FS, dir string, upgrade bool) (_ *Stack, _ []byte, retDiags hcl.Diagnostics) {
	defer e.recoverDiags(ctx, "stack.sync", &retDiags)

	ctx, span := oplog.Start(ctx, e.logger, slog.LevelInfo, "stack.sync", "dir", dir)

	s, lock, diags := e.syncStack(ctx, root, dir, upgrade)
	span.End(ctx, diagsErr(diags))

	return s, lock, diags
}

func (e *Engine) syncStack(ctx context.Context, root fs.FS, dir string, upgrade bool) (*Stack, []byte, hcl.Diagnostics) {
	s, diags := lang.LoadStack(ctx, root, dir, e.langLimits())
	if diags.HasErrors() {
		return nil, nil, diags
	}

	rules, moreDiags := e.stackTrust(ctx, s)
	if diags = append(diags, moreDiags...); moreDiags.HasErrors() {
		return nil, nil, diags
	}

	lock := &lang.Lock{}

	// The modules of the stack, of its sources and of its parts count
	// against Limits.Modules as a load counts them (resolveCounted): what a
	// sync locks, a load on the same engine takes.
	var total int

	diags = append(diags, e.syncReleases(ctx, s, lock, rules, upgrade, &total)...)

	// Nothing more is fetched for a stack that is over the bound.
	if total <= e.limits.Modules {
		diags = append(diags, e.syncParts(ctx, s, lock, rules, upgrade, &total)...)
	}

	if diags.HasErrors() {
		return nil, nil, diags
	}

	s.Lock = lock

	return e.loadedStack(s), lock.Bytes(), diags
}

// syncReleases resolves the modules of the releases of a stack from
// sources into the lock, and loads them into the releases. A source is one
// entry of the lock file, resolved once by the constraints of all the
// releases that name it: the releases after the first take the module the
// first resolved. total counts the modules, those of the local sources
// first; it stops at the release that takes it over Limits.Modules.
func (e *Engine) syncReleases(ctx context.Context, s *lang.Stack, lock *lang.Lock, rules []eval.TrustRule, upgrade bool, total *int) hcl.Diagnostics {
	var diags hcl.Diagnostics

	for _, r := range s.Releases {
		if r.Address == nil && r.Module != nil {
			*total += moduleCount(r.Module)
		}
	}

	// The release that resolved each source, the sources tried, and the
	// constraints of each.
	resolved, tried := map[string]*lang.StackRelease{}, map[string]bool{}
	constraints := sourceConstraints(s.Releases)

	for _, r := range s.Releases {
		// A source that was not resolved is reported at its first release.
		if r.Address == nil || (tried[r.Source] && resolved[r.Source] == nil) {
			continue
		}

		if first := resolved[r.Source]; first != nil {
			if err := meets(r.Version, first.Locked.Version); err != nil {
				diags = append(diags, diagAt(r.Block.DefRange, "Constraints differ", fmt.Sprintf(
					"%s is used by more than one release; %s.", r.Source, err)))
			}

			r.Module, r.Locked, r.Signatures, r.Signers = first.Module, first.Locked, first.Signatures, first.Signers
		} else {
			tried[r.Source] = true

			diags = append(diags, e.lockRelease(ctx, s, r, constraints[r.Source], lock, rules, upgrade)...)

			if r.Locked == nil {
				continue
			}

			resolved[r.Source] = r
		}

		// A module counts for each release of it, as a load fetches it for each.
		*total += moduleCount(r.Module)
		if *total > e.limits.Modules {
			return append(diags, e.tooManyModules(r.Block.DefRange))
		}
	}

	return diags
}

// sourceConstraint is the version constraint of a source in a stack.
type sourceConstraint struct {
	// text is the constraints of the releases of the source, joined: a
	// version that meets it meets the constraint of each.
	text string
	// shared is set when the releases have more than one constraint.
	shared bool
}

// sourceConstraints are the version constraints of the sources of the
// releases.
func sourceConstraints(releases []*lang.StackRelease) map[string]sourceConstraint {
	all := map[string][]string{}

	for _, r := range releases {
		if r.Address != nil && r.Version != "" && !slices.Contains(all[r.Source], r.Version) {
			all[r.Source] = append(all[r.Source], r.Version)
		}
	}

	out := make(map[string]sourceConstraint, len(all))
	for src, cs := range all {
		out[src] = sourceConstraint{text: strings.Join(cs, ", "), shared: len(cs) > 1}
	}

	return out
}

// lockRelease resolves the module of a release from a source into the lock
// by the constraint of all the releases of the source, and loads it into
// the release. A release it can't resolve stays without its entry (Locked).
func (e *Engine) lockRelease(ctx context.Context, s *lang.Stack, r *lang.StackRelease, constraint sourceConstraint, lock *lang.Lock,
	rules []eval.TrustRule, upgrade bool,
) hcl.Diagnostics {
	entry, fm, err := e.syncRelease(ctx, s, r, constraint.text, upgrade)
	if err == nil {
		err = e.trust(rules, r, fm, nil)
	}

	if constraint.shared && errors.Is(err, errNoVersion) {
		return hcl.Diagnostics{diagAt(r.Block.DefRange, "Constraints differ", fmt.Sprintf(
			"%s is used by more than one release, and no version meets all their constraints (%s).", r.Source, constraint.text))}
	}

	if err != nil {
		return hcl.Diagnostics{diagAt(r.Block.DefRange, "Module not resolved", err.Error()+".")}
	}

	entry.Signers = r.Signers
	r.Module, r.Locked = fm.module, entry
	lock.Modules = append(lock.Modules, entry)

	return advisories(r.Block.DefRange, r.Source, fm)
}

// syncRelease resolves the module of one release: the locked version when
// it still meets the constraint (of all the releases of its source), else
// the newest version that does.
func (e *Engine) syncRelease(ctx context.Context, s *lang.Stack, r *lang.StackRelease, constraint string, upgrade bool) (*lang.LockedModule, *fetchedModule, error) {
	if old := s.Lock.Module(r.Source); old != nil && !upgrade && meets(constraint, old.Version) == nil {
		fm, err := e.fetchLocked(ctx, r, old)
		if err != nil {
			return nil, nil, err
		}

		// The version stays; where it is, is what this fetch says: the
		// repository of a registry may have moved since the lock was written.
		entry := *old
		entry.Constraint, entry.Repository, entry.Path = constraint, fm.repository, fm.dir

		return &entry, fm, nil
	}

	if e.fetcher == nil {
		return nil, nil, ErrNoFetcher
	}

	available, err := e.fetcher.Versions(ctx, *r.Address)
	if err != nil {
		return nil, nil, err
	}

	pick, err := newest(available, constraint)
	if err != nil {
		return nil, nil, fmt.Errorf("%s: %w", r.Source, err)
	}

	req := *r.Address
	req.Version, req.Ref, req.Commit = pick.Version, pick.Ref, pick.Commit

	fm, err := e.fetchModule(ctx, req)
	if err != nil {
		return nil, nil, err
	}

	origin := fm.origin
	if err := meets(constraint, origin.Version); err != nil {
		return nil, nil, err
	}

	return &lang.LockedModule{
		Source: r.Source, Version: origin.Version, Constraint: constraint, Repository: fm.repository,
		Path: fm.dir, Ref: origin.Ref, Commit: origin.Commit, Digest: origin.Digest,
	}, fm, nil
}

// errNoVersion is the error of a source with no version that meets a
// constraint.
var errNoVersion = errors.New("no version meets the constraint")

// newest picks the newest available version that meets the constraint. A
// source of one version without a number (a directory) is taken as it is;
// its metadata says the version.
func newest(available []source.Available, constraint string) (source.Available, error) {
	if len(available) == 1 && available[0].Version == "" {
		return available[0], nil
	}

	c := version.Constraint{}

	if constraint != "" {
		parsed, err := version.ParseConstraint(constraint)
		if err != nil {
			return source.Available{}, err
		}

		c = parsed
	} else {
		c, _ = version.ParseConstraint(">= 0.0.0")
	}

	var (
		best   source.Available
		bestV  version.Version
		picked bool
	)

	for _, a := range available {
		v, err := version.Parse(a.Version)
		if err != nil || !c.Check(v) {
			continue
		}

		if !picked || version.Compare(v, bestV) > 0 {
			best, bestV, picked = a, v, true
		}
	}

	if !picked {
		return source.Available{}, fmt.Errorf("%w %q", errNoVersion, constraint)
	}

	return best, nil
}

func diagAt(rng hcl.Range, summary, detail string) *hcl.Diagnostic {
	return &hcl.Diagnostic{Severity: hcl.DiagError, Summary: summary, Detail: detail, Subject: rng.Ptr()}
}
