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

var errUnowned = errors.New("409: acl policy reader exists and no release owns it; give --adopt to take it over")

// unownedCluster is a cluster in which the ACL policy reader of the release
// db exists and no release owns it: its plan says so, and it refuses, as the
// server does, an apply that does not take the policy over.
type unownedCluster struct{ *fakeCluster }

func (c unownedCluster) Plan(ctx context.Context, req host.ApplyRequest) (host.Plan, error) {
	plan, err := c.fakeCluster.Plan(ctx, req)
	if err == nil && req.Release.Name == "db" && req.TakeOwnership {
		plan.Changes = append(plan.Changes, host.Change{Kind: "acl_policy", Name: "reader", Action: host.ActionUpdate, Owner: host.Unowned})
	}

	return plan, err
}

func (c unownedCluster) Apply(ctx context.Context, req host.ApplyRequest) (host.Revision, error) {
	if req.Release.Name == "db" && !req.TakeOwnership {
		return host.Revision{}, errUnowned
	}

	return c.fakeCluster.Apply(ctx, req)
}

// unownedEngine is an engine over an unownedCluster of f.
func unownedEngine(t *testing.T, f *fakeCluster) *rigger.Engine {
	t.Helper()

	c := unownedCluster{f}

	e, err := rigger.New(rigger.WithReleases(c), rigger.WithSecrets(c), rigger.WithLogger(slog.New(slog.DiscardHandler)))
	if err != nil {
		t.Fatal(err)
	}

	return e
}

// marksUnowned reports whether the plan of a release marks the policy
// reader as no release's.
func marksUnowned(rp rigger.ReleasePlan) bool {
	for _, ch := range rp.Changes {
		if ch.Kind == "acl_policy" && ch.Name == "reader" && ch.Owner == host.Unowned {
			return true
		}
	}

	return false
}

// The plan of a stack marks a resource that exists and no release owns as
// such (host.Unowned), which is not a take-over of the release, and its
// apply needs adopt (ErrAdoptNeeded).
func TestPlanStack_ShowsUnowned(t *testing.T) {
	t.Parallel()

	plan := planOf(t, unownedEngine(t, newFakeCluster()), stackFiles(twoReleases), nil)

	db := plan.Releases[0]
	if db.Release.Name != "db" || db.TakesOver != "" || !marksUnowned(db) {
		t.Fatalf("first release = %+v, want db with acl_policy reader of no release", db)
	}

	err := plan.CheckAdopt(false)
	if !errors.Is(err, rigger.ErrAdoptNeeded) || !strings.Contains(err.Error(), "acl_policy reader, which exists and no release owns") {
		t.Fatalf("CheckAdopt(false) = %v, want ErrAdoptNeeded naming the policy", err)
	}

	if err := plan.CheckAdopt(true); err != nil {
		t.Fatalf("CheckAdopt(true) = %v", err)
	}
}

// An apply takes a resource no release owns over only with adopt: without
// it nothing is written, with it the release is applied with TakeOwnership
// and without the release take-over (Adopt), and the others without either.
func TestApplyStack_UnownedNeedsAdopt(t *testing.T) {
	t.Parallel()

	f := newFakeCluster()
	e := unownedEngine(t, f)
	plan := planOf(t, e, stackFiles(twoReleases), nil)

	if _, diags := e.ApplyStack(t.Context(), plan, rigger.ApplyOptions{}); !diags.HasErrors() || len(f.releases) != 0 {
		t.Fatalf("apply without adopt = %v, %d releases written; want refused before any write", diags, len(f.releases))
	}

	if _, diags := e.ApplyStack(t.Context(), plan, rigger.ApplyOptions{Adopt: true}); diags.HasErrors() {
		t.Fatal(diags)
	}

	for _, rp := range plan.Releases {
		req := f.releases[rp.Release]
		want := rp.Release.Name == "db"

		if len(req) != 1 || req[0].TakeOwnership != want || req[0].Adopt {
			t.Errorf("release %s written with %+v; want it written once, taking the policy over: %v", rp.Release.Name, req, want)
		}
	}
}
