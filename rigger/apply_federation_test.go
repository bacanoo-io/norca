// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package rigger_test

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"testing"

	rigger "github.com/bacanoo-io/norca/rigger"
	"github.com/bacanoo-io/norca/rigger/host"
)

// unseenHolds is a holding cluster whose dry runs show no hold: those of a
// token that may write a resource and not read it, and those made before
// the work came that the servers hold the removal for. Its applies hold as
// those of holdingCluster do.
type unseenHolds struct{ *holdingCluster }

func (c unseenHolds) Plan(ctx context.Context, req host.ApplyRequest) (host.Plan, error) {
	plan, err := c.holdingCluster.Plan(ctx, req)
	for i := range plan.Changes {
		plan.Changes[i].Held, plan.Changes[i].HeldReason = false, ""
	}

	return plan, err
}

// noForget is a release API that can't forget a release.
type noForget struct{ host.Releases }

// engineOver is an engine over the releases of a host and the secrets of c.
func engineOver(t *testing.T, releases host.Releases, c *holdingCluster) *rigger.Engine {
	t.Helper()

	e, err := rigger.New(rigger.WithReleases(releases), rigger.WithSecrets(c), rigger.WithLogger(slog.New(slog.DiscardHandler)))
	if err != nil {
		t.Fatal(err)
	}

	return e
}

// addOld installs the release old of the stack of the tests, which the
// stack does not have, and returns it.
func addOld(t *testing.T, c *holdingCluster) host.ReleaseRef {
	t.Helper()

	old := host.ReleaseRef{Namespace: testNamespace, Name: oldRelease}
	module := host.ModuleRef{Name: "old", Version: "1.0.0", Digest: "sha256:old"}

	if _, err := c.Apply(t.Context(), host.ApplyRequest{
		Release: old, Owner: host.StackOwner(testNamespace, "shop"), Module: module, Digest: "d1",
	}); err != nil {
		t.Fatal(err)
	}

	return old
}

// checkRemoval checks that the outcome of the release name is a remove that
// is held or not, neither failed nor skipped.
func checkRemoval(t *testing.T, out []rigger.ReleaseOutcome, name string, held bool) {
	t.Helper()

	o := outcomeOf(t, out, name)
	if o.Held != held || o.Action != rigger.ActionRemove || o.Failed || o.Skipped {
		t.Errorf("outcome of %s = %+v, want a remove held %v", name, o, held)
	}

	// The outcome names what the release holds.
	var holds []string
	if held {
		holds = []string{heldTeam}
	}

	if !slices.Equal(o.Holds, holds) {
		t.Errorf("outcome of %s holds %q, want %q", name, o.Holds, holds)
	}
}

// checkGone checks which releases are gone, in order, and which of them
// were forgotten, not uninstalled: a federation run without PruneGuarded
// uninstalls none.
func checkGone(t *testing.T, c *holdingCluster, gone, forgotten []string) {
	t.Helper()

	if !slices.Equal(c.removed, gone) || !slices.Equal(c.forgotten, forgotten) {
		t.Errorf("gone %v, of them forgotten %v; want %v and %v", c.removed, c.forgotten, gone, forgotten)
	}
}

// The servers decide what a federation run keeps of a release it removes
// when they delete, not the plan before: a release whose dry run shows no
// hold (the token may not read the resource, or the work came after it) and
// whose apply holds is kept with what it holds, not uninstalled. A release
// that holds nothing is forgotten after the servers deleted its resources,
// and no release is uninstalled.
func TestApplyStack_FederationRemovalDecidedByTheApply(t *testing.T) {
	t.Parallel()

	c := newHoldingCluster()
	e := engineOver(t, unseenHolds{c}, c)
	federation := rigger.ApplyOptions{Prune: true, Federation: true}

	applyHolding(t, e, rigger.ApplyOptions{})

	old := addOld(t, c)
	c.keeps[old] = true

	checkRemoval(t, applyHolding(t, e, federation), oldRelease, true)
	checkGone(t, c, nil, nil)

	if !c.keeps[old] {
		t.Error("old lost the namespace it holds")
	}

	checkRevisions(t, c, old, 2, "the apply without resources that keeps what it holds")
	checkHoldApply(t, c.releases[old][1], host.StackOwner(testNamespace, "shop"), host.ModuleRef{Digest: "sha256:old"})

	// One that holds nothing is forgotten, after the apply without
	// resources deleted what it had.
	c.keeps[old], c.holds[old] = false, ""

	checkRemoval(t, applyHolding(t, e, federation), oldRelease, false)
	checkGone(t, c, []string{oldRelease}, []string{oldRelease})
}

// A federation destroy removes the releases as a federation run removes
// one: a release that holds a resource whose removal stops work is kept with
// only that, the others are forgotten once the servers deleted what they
// had, and none is uninstalled. A second destroy writes no revision of the
// release that only holds, and PruneGuarded uninstalls it.
func TestDestroyStackWith_FederationHolds(t *testing.T) {
	t.Parallel()

	c := newHoldingCluster()
	e := engineOver(t, unseenHolds{c}, c)

	applyHolding(t, e, rigger.ApplyOptions{})

	db := host.ReleaseRef{Namespace: testNamespace, Name: "db"}
	c.keeps[db] = true

	s, diags := e.LoadStack(t.Context(), stackFiles(twoReleases), "s")
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	destroy := func(e *rigger.Engine, opts rigger.DestroyOptions) []rigger.ReleaseOutcome {
		out, err := e.DestroyStackWith(t.Context(), s, opts)
		if err != nil {
			t.Fatal(err)
		}

		return out
	}

	out := destroy(e, rigger.DestroyOptions{Federation: true})
	checkRemoval(t, out, "db", true)
	checkRemoval(t, out, appRelease, false)
	checkGone(t, c, []string{appRelease}, []string{appRelease})
	checkRevisions(t, c, db, 2, "the apply without resources that keeps what it holds")

	// The dry runs of a token that may read show the hold: the release
	// that only holds is not applied again.
	seeing := holdingEngine(t, c)

	checkRemoval(t, destroy(seeing, rigger.DestroyOptions{Federation: true}), "db", true)
	checkRevisions(t, c, db, 2, "a release that holds only what it held is not applied again")

	checkRemoval(t, destroy(seeing, rigger.DestroyOptions{Federation: true, PruneGuarded: true}), "db", false)
	checkGone(t, c, []string{appRelease, "db"}, []string{appRelease})
}

// A federation run removes no release on a host that can't forget one: an
// uninstall would hold nothing.
func TestApplyStack_FederationRemovalNeedsForget(t *testing.T) {
	t.Parallel()

	c := newHoldingCluster()
	e := engineOver(t, noForget{c}, c)

	applyHolding(t, e, rigger.ApplyOptions{})
	addOld(t, c)

	out, diags := e.ApplyStack(t.Context(), planOf(t, e, stackFiles(twoReleases), nil), rigger.ApplyOptions{Prune: true, Federation: true})
	if !diags.HasErrors() || !outcomeOf(t, out, oldRelease).Failed || len(c.removed) != 0 {
		t.Errorf("apply = %+v, %v, gone %v; want old failed and nothing removed", out, diags, c.removed)
	}

	s, diags := e.LoadStack(t.Context(), stackFiles(twoReleases), "s")
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	if _, err := e.DestroyStackWith(t.Context(), s, rigger.DestroyOptions{Federation: true}); !errors.Is(err, rigger.ErrNoForget) {
		t.Errorf("destroy = %v, want %v", err, rigger.ErrNoForget)
	}
}

// tornRecord is a cluster whose release old has its record and not its
// current revision, as an uninstall or an apply interrupted between its two
// writes leaves it: the stack owns it, and it has no current revision.
type tornRecord struct{ *holdingCluster }

func (c tornRecord) Current(ctx context.Context, ref host.ReleaseRef) (host.Revision, error) {
	if ref.Name == oldRelease {
		return host.Revision{}, host.ErrNotFound
	}

	return c.holdingCluster.Current(ctx, ref)
}

// A release whose record is there without its current revision is a release
// still. A federation run that prunes applies it without resources and
// forgets it, the status of the stack shows it, and a destroy removes it.
func TestApplyStack_FederationRemovesRecordWithoutRevision(t *testing.T) {
	t.Parallel()

	c := newHoldingCluster()
	old := addOld(t, c)
	e := engineOver(t, tornRecord{c}, c)

	s, diags := e.LoadStack(t.Context(), stackFiles(twoReleases), "s")
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	status, err := e.StackStatus(t.Context(), s)
	if err != nil {
		t.Fatalf("status of a stack with a record without its revision: %v", err)
	}

	if !slices.ContainsFunc(status, func(rs rigger.ReleaseStatus) bool { return rs.Revision.Release == old }) {
		t.Errorf("status = %+v, want the release %s in it", status, old.Name)
	}

	checkRemoval(t, applyHolding(t, e, rigger.ApplyOptions{Prune: true, Federation: true}), oldRelease, false)
	checkGone(t, c, []string{oldRelease}, []string{oldRelease})

	// A destroy removes such a record too.
	addOld(t, c)

	if _, err := e.DestroyStack(t.Context(), s); err != nil {
		t.Fatalf("destroy of a stack with a record without its revision: %v", err)
	}

	if _, ok := c.revision(old); ok {
		t.Errorf("the release %s is there after the destroy", old.Name)
	}
}
