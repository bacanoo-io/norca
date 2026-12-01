// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package fetch

import (
	"context"
	"testing"

	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
)

// The default branch of a mirror follows its source: Sync reads a registry
// at HEAD, and a source whose default branch is renamed gives the commit of
// the new one, while the old branch is kept and after it is deleted.
func TestSync_DefaultBranchRenamed(t *testing.T) {
	t.Parallel()

	src, _, _ := testRepo(t)
	f := New(t.TempDir())
	ctx := context.Background()

	const remote = "registry.invalid/acme/modules"

	if _, err := f.updateMirror(ctx, src, f.mirrorDir(remote), nil); err != nil {
		t.Fatal(err)
	}

	// master stays at old; HEAD of the source is now trunk, one ahead.
	old := commitTo(t, src, "1.2.0", "")

	r, err := git.PlainOpen(src)
	if err != nil {
		t.Fatal(err)
	}

	trunk := plumbing.NewBranchReferenceName("trunk")

	for _, ref := range []*plumbing.Reference{
		plumbing.NewHashReference(trunk, plumbing.NewHash(old)),
		plumbing.NewSymbolicReference(plumbing.HEAD, trunk),
	} {
		if err := r.Storer.SetReference(ref); err != nil {
			t.Fatal(err)
		}
	}

	head := commitTo(t, src, "1.3.0", "")

	if got, err := f.Sync(ctx, remote); err != nil || got != head {
		t.Errorf("Sync() with the old branch kept = %s, %v, want the head of trunk %s (master is at %s)", got, err, head, old)
	}

	if err := r.Storer.RemoveReference(plumbing.Master); err != nil {
		t.Fatal(err)
	}

	if got, err := f.Sync(ctx, remote); err != nil || got != head {
		t.Errorf("Sync() after the old branch was deleted = %s, %v, want %s", got, err, head)
	}
}
