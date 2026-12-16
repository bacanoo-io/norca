// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package rigger

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/hashicorp/hcl/v2"

	"github.com/bacanoo-io/norca/rigger/internal/eval"
	"github.com/bacanoo-io/norca/rigger/internal/lang"
	"github.com/bacanoo-io/norca/rigger/source"
)

// resolveLockedParts loads the parts of a stack (design 7.5) as its lock
// file records them: the version and its digest, which must match, signed
// as the trust of the stack asks; and the modules of each part as its own
// lock file pins them. A local part has no entry: only its modules are
// loaded, by its lock file (resolveLocalPart).
func (e *Engine) resolveLockedParts(ctx context.Context, s *lang.Stack, rules []eval.TrustRule, total *int) hcl.Diagnostics {
	var diags hcl.Diagnostics

	for _, p := range s.Parts {
		rng := p.Block.DefRange

		if p.Address == nil {
			if diags = append(diags, e.resolveLocalPart(ctx, s, p, rules, total)...); *total > e.limits.Modules {
				return diags
			}

			continue
		}

		entry := s.Lock.Stack(p.Source)
		if entry == nil {
			diags = append(diags, diagAt(rng, "Not in the lock file",
				fmt.Sprintf("%s has no entry in %s; run rigger stack sync.", p.Source, lang.LockFile)))

			continue
		}

		if err := meets(p.Version, entry.Version); err != nil {
			diags = append(diags, diagAt(rng, "Lock file out of date", err.Error()+"; run rigger stack sync."))

			continue
		}

		fs, err := e.fetchLockedStack(ctx, p, entry)
		if err == nil {
			err = trustPart(p, rules, fs, entry)
		}

		if err != nil {
			diags = append(diags, diagAt(rng, "Stack not loaded", err.Error()+"."))

			continue
		}

		diags = append(diags, e.resolveCounted(ctx, fs.stack, total, nil)...)
		if *total > e.limits.Modules {
			return diags
		}

		diags = append(diags, fs.advisories(rng)...)
		p.Stack, p.Locked, p.Signatures = fs.stack, entry, fs.signatures
	}

	return diags
}

// localPart is a part with a local source whose modules resolveCounted
// loads: they come from the lock file of the part, which a sync in the
// directory of the part writes, not the stack's; and outer, the trust of
// the stack that takes the part, goes over the trust of the part.
type localPart struct {
	part  *lang.StackPart
	outer []eval.TrustRule
	// registries are the repositories of the registries of the stack that
	// takes the part, by name, as canonicalRepository spells them.
	registries map[string]string
}

// resolveLocalPart loads the modules of sources of the local part p of the
// stack s by its own lock file, signed as its trust and outer, the trust of
// s, ask, and counts its modules in total. Its local modules were loaded
// with the stack.
func (e *Engine) resolveLocalPart(ctx context.Context, s *lang.Stack, p *lang.StackPart, outer []eval.TrustRule, total *int) hcl.Diagnostics {
	if p.Stack == nil {
		return nil
	}

	// The registries of s were read with its trust (stackTrust).
	regs, _ := s.Registries()

	lp := &localPart{part: p, outer: outer, registries: make(map[string]string, len(regs))}
	for name, repo := range regs {
		lp.registries[name] = canonicalRepository(repo)
	}

	return e.resolveCounted(ctx, p.Stack, total, lp)
}

// outerRule is the rule of the trust of the stack that takes the part for a
// module of the part of the address a. A registry block of the part names
// a repository, not a registry of the stack: the rule is that of the
// registry of the stack of the same repository, whatever the part calls
// it, else the default rule of the stack. So a part can't take a module of
// another repository under a rule of the stack for one registry, nor be
// refused by the rule of a registry of the stack that is not its own.
func (lp *localPart) outerRule(a *source.Request) eval.TrustRule {
	if a.Registry == "" {
		return trustRule(lp.outer, "")
	}

	repo := canonicalRepository(a.Repository)

	for _, name := range slices.Sorted(maps.Keys(lp.registries)) {
		if lp.registries[name] != repo {
			continue
		}

		if i := slices.IndexFunc(lp.outer, func(rule eval.TrustRule) bool { return rule.Registry == name }); i >= 0 {
			return lp.outer[i]
		}
	}

	return trustRule(lp.outer, "")
}

// canonicalRepository is a repository in one spelling, to compare two
// registry blocks by: a host and a path is https, a path is file://, no
// slash at the end.
func canonicalRepository(repo string) string {
	if p, ok := strings.CutPrefix(repo, "file://"); ok {
		return "file://" + path.Clean(p)
	}

	if strings.HasPrefix(repo, "/") || filepath.IsAbs(repo) {
		return "file://" + path.Clean(filepath.ToSlash(repo))
	}

	if !source.IsSCPAddress(repo) && !strings.Contains(repo, "://") {
		repo = "https://" + repo
	}

	return strings.TrimRight(repo, "/")
}

// of is the detail of a diagnostic of the stack of lp: it names the part.
func (lp *localPart) of(detail string) string {
	if lp == nil {
		return detail
	}

	return fmt.Sprintf("In the part %q: %s", lp.part.Name, detail)
}

// syncHint is the command that writes the lock file of the stack of lp.
func (lp *localPart) syncHint() string {
	if lp == nil {
		return "run rigger stack sync"
	}

	return "run rigger stack sync in the part's directory (" + lp.part.Source + ")"
}

// notLocked is the detail of a source the lock file of the stack of lp has
// no entry for.
func (lp *localPart) notLocked(src string) string {
	if lp == nil {
		return fmt.Sprintf("%s has no entry in %s; run rigger stack sync.", src, lang.LockFile)
	}

	return lp.of(fmt.Sprintf("%s has no entry in %s, the lock file of the part; %s, or copy a local module into its modules/.",
		src, strings.TrimSuffix(lp.part.Source, "/")+"/"+lang.LockFile, lp.syncHint()))
}

// trustPart checks the signatures of the published stack fs of the part p
// against the trust of the stack, as trust does those of a module; entry
// is its lock entry. It sets the signers of the part.
func trustPart(p *lang.StackPart, rules []eval.TrustRule, fs *fetchedStack, entry *lang.LockedModule) error {
	content := fs.signed()
	content.unindexed = p.Address.Kind == source.KindGlobal && fs.listing == nil

	signers, err := verifyTrust(trustRule(rules, p.Address.Registry), content, entry.Signers)
	if err != nil {
		return err
	}

	held, err := heldSigners(content, fs.hostSigners)
	if err != nil {
		return err
	}

	p.Signers, p.HostSigners = joinSigners(signers, fs.hostSigners), held

	return nil
}

// fetchLockedStack fetches the version of a part its lock entry records,
// and checks its digest.
func (e *Engine) fetchLockedStack(ctx context.Context, p *lang.StackPart, entry *lang.LockedModule) (*fetchedStack, error) {
	req := *p.Address
	req.Version, req.Ref, req.Commit, req.Digest = entry.Version, entry.Ref, entry.Commit, entry.Digest

	if req.Kind == source.KindGlobal {
		req.Repository = entry.Repository

		// Where the index said it is, for a tree in a cache or a bundle.
		if entry.Path != "" {
			req.Path = entry.Path
		}
	}

	fs, err := e.fetchPublished(ctx, req)
	if errors.As(err, new(*packageDigestError)) {
		return nil, fmt.Errorf("part %s: %w", p.Name, err)
	}

	if err != nil {
		return nil, err
	}

	if fs.origin.Digest != entry.Digest {
		return nil, fmt.Errorf("the content of %s %s is not what the lock file records (%s, now %s)",
			p.Source, entry.Version, entry.Digest, fs.origin.Digest)
	}

	return fs, nil
}

// syncParts resolves the versions of the parts of a stack into the lock:
// the locked version while it meets the constraint, unless upgrade, else
// the newest that does. The modules of a part come from its own lock file,
// of a local part too: a sync of the stack does not write it.
// A source is one entry of the lock file: the parts after the first that
// names it take the published stack the first resolved. total counts the
// modules of the stack and its parts against Limits.Modules, as
// resolveLockedParts does; it stops at the part that takes it over.
func (e *Engine) syncParts(ctx context.Context, s *lang.Stack, lock *lang.Lock, rules []eval.TrustRule, upgrade bool, total *int) hcl.Diagnostics {
	var diags hcl.Diagnostics

	// The part that resolved each source.
	resolved := map[string]*lang.StackPart{}

	for _, p := range s.Parts {
		rng := p.Block.DefRange

		if p.Address == nil {
			if diags = append(diags, e.resolveLocalPart(ctx, s, p, rules, total)...); *total > e.limits.Modules {
				return diags
			}

			continue
		}

		if first := resolved[p.Source]; first != nil {
			if err := meets(p.Version, first.Locked.Version); err != nil {
				diags = append(diags, diagAt(rng, "Constraints differ", fmt.Sprintf(
					"%s is a part more than once; %s.", p.Source, err)))
			}

			p.Stack, p.Locked, p.Signatures, p.Signers = first.Stack, first.Locked, first.Signatures, first.Signers

			// Its modules count for each part, as a load fetches them for each.
			*total += stackModules(p.Stack)
			if *total > e.limits.Modules {
				return append(diags, e.tooManyModules(rng))
			}

			continue
		}

		entry, fs, err := e.syncPart(ctx, s, p, upgrade)
		if err == nil {
			p.Signers, err = verifyTrust(trustRule(rules, p.Address.Registry), fs.signed(), nil)
		}

		if err != nil {
			diags = append(diags, diagAt(rng, "Stack not resolved", err.Error()+"."))

			continue
		}

		// It says so itself when the modules of the part take total over.
		diags = append(diags, e.resolveCounted(ctx, fs.stack, total, nil)...)
		if *total > e.limits.Modules {
			return diags
		}

		diags = append(diags, fs.advisories(rng)...)

		entry.Signers = p.Signers
		p.Stack, p.Locked, p.Signatures = fs.stack, entry, fs.signatures
		lock.Stacks = append(lock.Stacks, entry)
		resolved[p.Source] = p
	}

	return diags
}

// stackModules is the number of the modules of the releases of a loaded
// stack, as resolveCounted counts them.
func stackModules(s *lang.Stack) int {
	n := 0

	for _, r := range s.Releases {
		if r.Module != nil {
			n += moduleCount(r.Module)
		}
	}

	return n
}

// syncPart resolves the version of one part.
func (e *Engine) syncPart(ctx context.Context, s *lang.Stack, p *lang.StackPart, upgrade bool) (*lang.LockedModule, *fetchedStack, error) {
	if old := s.Lock.Stack(p.Source); old != nil && !upgrade && meets(p.Version, old.Version) == nil {
		fs, err := e.fetchLockedStack(ctx, p, old)
		if err != nil {
			return nil, nil, err
		}

		// As for a module (syncRelease): where this fetch found the version.
		entry := *old
		entry.Constraint, entry.Repository, entry.Path = p.Version, fs.origin.Repository, fs.origin.Path

		return &entry, fs, nil
	}

	fs, err := e.fetchNewestStack(ctx, *p.Address, p.Version)
	if err != nil {
		return nil, nil, err
	}

	o := fs.origin

	return &lang.LockedModule{
		Source: p.Source, Version: o.Version, Constraint: p.Version, Repository: o.Repository,
		Path: o.Path, Ref: o.Ref, Commit: o.Commit, Digest: o.Digest,
	}, fs, nil
}
