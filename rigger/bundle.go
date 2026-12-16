// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package rigger

import (
	"context"
	"fmt"
	"io/fs"
	"slices"

	"github.com/bacanoo-io/norca/rigger/internal/lang"
	"github.com/bacanoo-io/norca/rigger/source"
)

// SourcedModule is a module of a stack from a git source, as the lock file
// pins it, with the files of its version: what a bundle carries for an
// install without a network (design 7.1).
type SourcedModule struct {
	Source     string   `json:"source"`
	Version    string   `json:"version"`
	Repository string   `json:"repository"`
	Path       string   `json:"path"`
	Ref        string   `json:"ref"`
	Commit     string   `json:"commit"`
	Digest     string   `json:"digest"`
	Signers    []string `json:"signers,omitempty"`
	// Stack is set for the published stack of a part, whose digest is that
	// of a stack.
	Stack bool `json:"stack,omitempty"`
	// Dirs are the directories of the repository the module and its child
	// modules are in; Root holds them.
	Dirs []string `json:"dirs"`
	Root fs.FS    `json:"-"`
}

// SourcedModules returns the modules of the stack from git sources and
// the global registry, each version once, with the published stacks of its
// parts and the modules of its parts, local ones included.
func (s *Stack) SourcedModules() []SourcedModule {
	var out []SourcedModule

	add := func(m SourcedModule) {
		if !slices.ContainsFunc(out, m.isSame) {
			out = append(out, m)
		}
	}

	stacks := []*lang.Stack{s.s}

	for _, p := range s.s.Parts {
		if p.Stack != nil && p.Address == nil {
			// A local part: its files are the stack's, its modules are not.
			stacks = append(stacks, p.Stack)

			continue
		}

		if p.Stack == nil || p.Locked == nil {
			continue
		}

		// The published stack of a part, with its own modules.
		l := p.Locked
		add(SourcedModule{
			Source: l.Source, Version: l.Version, Repository: l.Repository, Path: l.Path, Ref: l.Ref,
			Commit: l.Commit, Digest: l.Digest, Signers: l.Signers, Stack: true, Dirs: []string{p.Stack.Dir}, Root: p.Stack.Root,
		})

		stacks = append(stacks, p.Stack)
	}

	for _, st := range stacks {
		for _, r := range st.Releases {
			if !isSourced(r) {
				continue
			}

			l := r.Locked
			add(SourcedModule{
				Source: l.Source, Version: l.Version, Repository: l.Repository, Path: l.Path, Ref: l.Ref,
				Commit: l.Commit, Digest: l.Digest, Signers: l.Signers, Dirs: moduleDirs(r.Module), Root: r.Module.Root,
			})
		}
	}

	return out
}

// isSourced reports a release whose module was fetched from git or the
// global registry by its lock entry.
func isSourced(r *lang.StackRelease) bool {
	if r.Address == nil || r.Locked == nil || r.Module == nil {
		return false
	}

	return r.Address.Kind == source.KindGit || r.Address.Kind == source.KindGlobal
}

// Unbundled returns the releases of the stack, and of the published stacks
// of its parts, whose modules a bundle does not carry: those of an OCI
// registry, each as "<release>" (<source>). A bundle without them would
// fail at them on an install without a network.
func (s *Stack) Unbundled() []string {
	stacks := []*lang.Stack{s.s}

	for _, p := range s.s.Parts {
		if p.Stack != nil {
			stacks = append(stacks, p.Stack)
		}
	}

	var out []string

	for _, st := range stacks {
		for _, r := range st.Releases {
			if r.Address != nil && r.Address.Kind == source.KindOCI {
				out = append(out, fmt.Sprintf("%q (%s)", r.Name, r.Address.Source))
			}
		}
	}

	return out
}

// isSame reports whether two are one version of one module.
func (m SourcedModule) isSame(o SourcedModule) bool {
	return o.Repository == m.Repository && o.Commit == m.Commit && o.Path == m.Path
}

func moduleDirs(m *lang.Module) []string {
	dirs := []string{m.Dir}

	for _, c := range m.Children {
		for _, d := range moduleDirs(c.Module) {
			if !slices.Contains(dirs, d) {
				dirs = append(dirs, d)
			}
		}
	}

	slices.Sort(dirs)

	return dirs
}

// SourcedDigest returns the digest of what a bundle has of m in root, as
// its lock records it: how an imported bundle is checked. The published
// stack of a part has the digest of a stack (design 7.5).
func (e *Engine) SourcedDigest(ctx context.Context, root fs.FS, m SourcedModule) (_ string, retErr error) {
	if !m.Stack {
		return e.ModuleDigest(ctx, root, m.Path)
	}

	defer e.recoverErr(ctx, "stack.digest", &retErr)

	s, diags := lang.LoadStack(ctx, root, m.Path, e.langLimits())
	if diags.HasErrors() {
		return "", diags
	}

	if s.Metadata == nil {
		return "", fmt.Errorf("%s has no metadata.hcl: it is not a published stack", m.Path)
	}

	return lang.StackDigest(s)
}

// ModuleDigest loads the module in the directory dir of root and returns
// its tree digest.
func (e *Engine) ModuleDigest(ctx context.Context, root fs.FS, dir string) (_ string, retErr error) {
	defer e.recoverErr(ctx, "module.digest", &retErr)

	m, diags := lang.LoadAt(ctx, root, dir, e.langLimits())
	if diags.HasErrors() {
		return "", diags
	}

	return lang.Digest(m)
}
