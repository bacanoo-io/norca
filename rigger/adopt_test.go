// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package rigger_test

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"

	rigger "github.com/bacanoo-io/norca/rigger"
	"github.com/bacanoo-io/norca/rigger/host"
)

var errManaged = errors.New("409: another manager applied the release")

// packCluster is a cluster where the first revision of db is another
// package manager's, which refuses a request that does not adopt it.
type packCluster struct{ *fakeCluster }

func (p packCluster) Current(ctx context.Context, ref host.ReleaseRef) (host.Revision, error) {
	rev, err := p.fakeCluster.Current(ctx, ref)
	if err == nil && ref.Name == "db" && rev.Number == 1 {
		rev.ForeignManager = "pack"
	}

	return rev, err
}

func (p packCluster) Plan(ctx context.Context, req host.ApplyRequest) (host.Plan, error) {
	if cur, err := p.Current(ctx, req.Release); err == nil && cur.ForeignManager != "" && !req.Adopt {
		return host.Plan{}, errManaged
	}

	return p.fakeCluster.Plan(ctx, req)
}

// A take-over is planned without being asked for and says so; an apply
// without Adopt stops before it writes anything.
func TestStack_TakeOver(t *testing.T) {
	t.Parallel()

	f := newFakeCluster()
	c := packCluster{f}
	db := host.ReleaseRef{Namespace: testNamespace, Name: "db"}

	if _, err := f.Apply(t.Context(), host.ApplyRequest{Release: db, Digest: "of the pack"}); err != nil {
		t.Fatal(err)
	}

	e, err := rigger.New(rigger.WithReleases(c), rigger.WithSecrets(c), rigger.WithLogger(slog.New(slog.DiscardHandler)))
	if err != nil {
		t.Fatal(err)
	}

	plan := planOf(t, e, stackFiles(twoReleases), nil)

	if got := plan.Releases[0]; got.Release != db || !strings.Contains(got.TakesOver, "pack") {
		t.Fatalf("plan of db = %+v, want a take-over from pack", got)
	}

	_, diags := e.ApplyStack(t.Context(), plan, rigger.ApplyOptions{})
	if !strings.Contains(diags.Error(), "-adopt") {
		t.Errorf("apply without adopt = %v", diags)
	}

	if len(f.secrets) != 0 || len(f.releases) != 1 || len(f.releases[db]) != 1 {
		t.Errorf("an apply without adopt wrote: %d secrets, releases %v", len(f.secrets), f.releases)
	}

	if _, diags := e.ApplyStack(t.Context(), plan, rigger.ApplyOptions{Adopt: true}); diags.HasErrors() {
		t.Fatal(diags)
	}

	if got := actions(planOf(t, e, stackFiles(twoReleases), nil)); got != "db:unchanged app:unchanged" {
		t.Errorf("the plan after the take-over = %s", got)
	}

	// The release is taken over, and no resource of another release
	// (review of fix/rigger-review-2026-12-01, item B7).
	checkTakenOver(t, f, db, 2, true, false)
}

// checkTakenOver fails t unless the release has the number of revisions, the
// newest applied with adopt and takeOwnership as given.
func checkTakenOver(t *testing.T, f *fakeCluster, ref host.ReleaseRef, revisions int, adopt, takeOwnership bool) {
	t.Helper()

	got := f.releases[ref]
	if len(got) != revisions {
		t.Errorf("%s has %d revisions, want %d", ref.Name, len(got), revisions)

		return
	}

	if newest := got[len(got)-1]; newest.Adopt != adopt || newest.TakeOwnership != takeOwnership {
		t.Errorf("%s was applied with adopt %v and take ownership %v, want %v and %v",
			ref.Name, newest.Adopt, newest.TakeOwnership, adopt, takeOwnership)
	}
}

var errTaken = errors.New("409: resources of the release belong to other releases")

// takenCluster is a cluster where the job of app belongs to the release
// old, as after a rename of the release in the stack: the servers take it
// over only with TakeOwnership, which Adopt sets (review R64) for a release
// that takes over resources only (review of fix/rigger-review-2026-12-01,
// item B7).
type takenCluster struct{ *fakeCluster }

func (c takenCluster) Plan(ctx context.Context, req host.ApplyRequest) (host.Plan, error) {
	if req.Release.Name != appRelease {
		return c.fakeCluster.Plan(ctx, req)
	}

	if !req.TakeOwnership {
		return host.Plan{}, errTaken
	}

	plan, err := c.fakeCluster.Plan(ctx, req)
	plan.Changes[0].Owner = "apps/old"

	return plan, err
}

func (c takenCluster) Apply(ctx context.Context, req host.ApplyRequest) (host.Revision, error) {
	if req.Release.Name == appRelease && !req.TakeOwnership {
		return host.Revision{}, errTaken
	}

	return c.fakeCluster.Apply(ctx, req)
}

// A resource another release owns is planned as taken over, without being
// asked for; an apply takes it only with Adopt, and stops before it writes
// anything without.
func TestStack_TakeOverResources(t *testing.T) {
	t.Parallel()

	f := newFakeCluster()
	c := takenCluster{f}

	e, err := rigger.New(rigger.WithReleases(c), rigger.WithSecrets(c), rigger.WithLogger(slog.New(slog.DiscardHandler)))
	if err != nil {
		t.Fatal(err)
	}

	plan := planOf(t, e, stackFiles(twoReleases), nil)

	app := plan.Releases[1]
	if app.Release.Name != appRelease || len(app.Changes) != 1 || app.Changes[0].Owner != "apps/old" {
		t.Fatalf("plan of app = %+v, want its job taken over from apps/old", app)
	}

	_, diags := e.ApplyStack(t.Context(), plan, rigger.ApplyOptions{})
	if !strings.Contains(diags.Error(), "--adopt") || !strings.Contains(diags.Error(), "apps/old") {
		t.Errorf("apply without adopt = %v, want an error that names apps/old and --adopt", diags)
	}

	if len(f.secrets) != 0 || len(f.releases) != 0 {
		t.Errorf("an apply without adopt wrote: %d secrets, releases %v", len(f.secrets), f.releases)
	}

	if _, diags := e.ApplyStack(t.Context(), plan, rigger.ApplyOptions{Adopt: true}); diags.HasErrors() {
		t.Fatal(diags)
	}

	// TakeOwnership goes with the release that takes resources over only,
	// and none of them adopts a release (review of
	// fix/rigger-review-2026-12-01, item B7).
	for _, rp := range plan.Releases {
		checkTakenOver(t, f, rp.Release, 1, false, rp.Release == app.Release)
	}
}
