// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package rigger_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/hashicorp/hcl/v2"
	"github.com/zclconf/go-cty/cty"

	rigger "github.com/bacanoo-io/norca/rigger"
	"github.com/bacanoo-io/norca/rigger/host"
	"github.com/bacanoo-io/norca/rigger/resource"
)

// webName is the name of the web module and release of the tests.
const webName = "web"

// oldRelease is a release the stack no longer has.
const oldRelease = "old"

// otherStack is the stack that owns the releases the tests find taken.
const otherStack = "apps/other"

var errOwned = errors.New("409: the release is of another stack")

// ownedCluster is a cluster that refuses, as the server does, the apply of
// a release another stack owns unless the request adopts it.
type ownedCluster struct{ *fakeCluster }

func (c ownedCluster) Apply(ctx context.Context, req host.ApplyRequest) (host.Revision, error) {
	if cur, err := c.Current(ctx, req.Release); err == nil && cur.Owner != req.Owner && !req.Adopt {
		return host.Revision{}, errOwned
	}

	return c.fakeCluster.Apply(ctx, req)
}

// ownedEngine is an engine over a cluster that keeps the owners.
func ownedEngine(t *testing.T, f *fakeCluster) *rigger.Engine {
	t.Helper()

	c := ownedCluster{f}

	e, err := rigger.New(rigger.WithReleases(c), rigger.WithSecrets(c), rigger.WithLogger(slog.New(slog.DiscardHandler)))
	if err != nil {
		t.Fatal(err)
	}

	return e
}

// Adopt takes over what the plan showed as taken over, and no more: a
// release that became another stack's between the plan and the apply is
// refused by the server as without adopt, not taken unseen.
func TestApplyStack_AdoptOnlyPlanned(t *testing.T) {
	t.Parallel()

	f := newFakeCluster()
	e := ownedEngine(t, f)
	db := host.ReleaseRef{Namespace: testNamespace, Name: "db"}
	app := host.ReleaseRef{Namespace: testNamespace, Name: appRelease}

	// The plan sees db as of another stack, and no app.
	if _, err := f.Apply(t.Context(), host.ApplyRequest{Release: db, Owner: otherStack}); err != nil {
		t.Fatal(err)
	}

	plan := planOf(t, e, stackFiles(twoReleases), nil)
	if plan.Releases[0].TakesOver == "" || plan.Releases[1].TakesOver != "" || actions(plan) != "db:upgrade app:install" {
		t.Fatalf("plan = %s (%+v), want db taken over and app installed", actions(plan), plan.Releases)
	}

	// The other stack installs app after the plan.
	if _, err := f.Apply(t.Context(), host.ApplyRequest{Release: app, Owner: otherStack}); err != nil {
		t.Fatal(err)
	}

	out, diags := e.ApplyStack(t.Context(), plan, rigger.ApplyOptions{Adopt: true})
	if !diags.HasErrors() || len(out) != 2 {
		t.Errorf("ApplyStack() = %+v, %v; want app refused", out, diags)
	}

	if got := f.releases[db]; len(got) != 2 || got[1].Owner != "apps/shop" || !got[1].Adopt {
		t.Errorf("db has %d revisions, want the planned take-over applied with adopt", len(got))
	}

	if got := f.releases[app]; len(got) != 1 || got[0].Owner != otherStack {
		t.Errorf("app has %d revisions, the last of %q: taken over without a plan of it", len(got), got[len(got)-1].Owner)
	}
}

// So for a release on its own: the plan of an install that takes nothing
// over is applied without adopt, whatever the options say.
func TestApplyInstall_AdoptOnlyPlanned(t *testing.T) {
	t.Parallel()

	f := newFakeCluster()
	e := ownedEngine(t, f)
	app := host.ReleaseRef{Namespace: testNamespace, Name: appRelease}

	m, diags := e.LoadModule(t.Context(), fstest.MapFS{metadataFile: {Data: []byte("module {\n  name    = \"app\"\n  version = \"1.0.0\"\n}\n")}})
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	rp, diags := e.PlanInstall(t.Context(), m, rigger.Install{Release: app.Name, Namespace: app.Namespace, Region: "eu"}, host.Settings{})
	if diags.HasErrors() || rp.Action != rigger.ActionInstall || rp.TakesOver != "" {
		t.Fatalf("PlanInstall() = %+v, %v; want an install that takes nothing over", rp, diags)
	}

	// A stack installs app after the plan.
	if _, err := f.Apply(t.Context(), host.ApplyRequest{Release: app, Owner: otherStack}); err != nil {
		t.Fatal(err)
	}

	if _, err := e.ApplyInstall(t.Context(), rp, rigger.ApplyOptions{Adopt: true}); !errors.Is(err, errOwned) {
		t.Errorf("ApplyInstall() = %v, want the release of the stack refused", err)
	}

	if got := f.releases[app]; len(got) != 1 || got[0].Owner != otherStack {
		t.Errorf("app has %d revisions, the last of %q: taken over without a plan of it", len(got), got[len(got)-1].Owner)
	}
}

// The digest of a release is over the values converted to the types of the
// variables, and over the settings that change the release: --var size=1
// (a string) and size = 1 of a values file (a number) are one digest, so are
// two runs with another --timeout or wait; another atomic is another
// digest (review 2026-11-28 R31, design 9.2).
func TestPlanInstall_DigestOfTypedValuesAndSettings(t *testing.T) {
	t.Parallel()

	e := ownedEngine(t, newFakeCluster())

	m, diags := e.LoadModule(t.Context(), fstest.MapFS{
		metadataFile:  {Data: []byte("module {\n  name    = \"app\"\n  version = \"1.0.0\"\n}\n")},
		variablesFile: {Data: []byte("variable \"size\" {\n  type = number\n}\n")},
	})
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	digest := func(size cty.Value, set host.Settings) string {
		t.Helper()

		in := rigger.Install{
			Release: appRelease, Namespace: testNamespace, Region: "eu",
			Values: rigger.Values{sizeVariable: {Value: size}},
		}

		rp, diags := e.PlanInstall(t.Context(), m, in, set)
		if diags.HasErrors() {
			t.Fatal(diags)
		}

		return rp.Digest
	}

	given := digest(cty.StringVal("1"), host.Settings{})
	yes := true

	tests := []struct {
		name     string
		size     cty.Value
		settings host.Settings
		same     bool
	}{
		{name: "a number for a string", size: cty.NumberIntVal(1), same: true},
		{name: "another timeout and wait", size: cty.StringVal("1"), settings: host.Settings{Wait: true, Timeout: time.Minute}, same: true},
		{name: "another value", size: cty.NumberIntVal(2)},
		{name: "atomic", size: cty.StringVal("1"), settings: host.Settings{Atomic: &yes}},
		{name: "max history", size: cty.StringVal("1"), settings: host.Settings{MaxHistory: 3}},
	}

	for _, tt := range tests {
		if got := digest(tt.size, tt.settings); (got == given) != tt.same {
			t.Errorf("%s: digest %s, the first %s; want the same: %t", tt.name, got, given, tt.same)
		}
	}
}

// specJobs is a job decoder that decodes every job into spec.
type specJobs struct{ spec string }

func (j specJobs) DecodeJob(context.Context, host.JobSpec) (host.Job, hcl.Diagnostics) {
	return host.Job{ID: webName, Spec: json.RawMessage(j.spec)}, nil
}

// The digest of a release covers its rendered resources: a host whose
// decoder renders a job otherwise (another rigger or Norca) makes the
// release an upgrade (review 2026-11-28 R17, decided 2026-12-01).
func TestPlanInstall_DigestOfRenderedResources(t *testing.T) {
	t.Parallel()

	files := fstest.MapFS{
		metadataFile:    {Data: []byte("module {\n  name    = \"web\"\n  version = \"1.0.0\"\n}\n")},
		"web.norca.hcl": {Data: []byte("job \"web\" {\n}\n")},
	}

	digest := func(spec string) string {
		t.Helper()

		f := newFakeCluster()

		e, err := rigger.New(rigger.WithReleases(f), rigger.WithSecrets(f), rigger.WithLogger(slog.New(slog.DiscardHandler)),
			rigger.WithJobDecoder(specJobs{spec: spec}))
		if err != nil {
			t.Fatal(err)
		}

		m, diags := e.LoadModule(t.Context(), files)
		if diags.HasErrors() {
			t.Fatal(diags)
		}

		rp, diags := e.PlanInstall(t.Context(), m, rigger.Install{Release: webName, Namespace: testNamespace, Region: "eu"}, host.Settings{})
		if diags.HasErrors() {
			t.Fatal(diags)
		}

		return rp.Digest
	}

	if a, b := digest(`{"ID":"web","Priority":50}`), digest(`{"ID":"web","Priority":70}`); a == b {
		t.Errorf("two renderings of the job have one digest %s", a)
	}
}

// The plan of an install carries the text of the output next_steps, for
// the host to show after the apply; not when it is sensitive or not a
// string, and not when the module has no such output.
func TestPlanInstall_NextSteps(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name, outputs, expected string
	}{
		{
			name:     "a heredoc",
			outputs:  "output \"next_steps\" {\n  value = <<-EOT\n    ${rigger.release} runs.\n      norca service info ${rigger.release}\n  EOT\n}\n",
			expected: "app runs.\n  norca service info app\n",
		},
		{name: "sensitive", outputs: "output \"next_steps\" {\n  value     = \"secret\"\n  sensitive = true\n}\n"},
		{name: "not a string", outputs: "output \"next_steps\" {\n  value = [\"a\"]\n}\n"},
		{name: "another output", outputs: "output \"service\" {\n  value = rigger.release\n}\n"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			e := ownedEngine(t, newFakeCluster())

			m, diags := e.LoadModule(t.Context(), fstest.MapFS{
				metadataFile: {Data: []byte("module {\n  name    = \"app\"\n  version = \"1.0.0\"\n}\n")},
				outputsFile:  {Data: []byte(tt.outputs)},
			})
			if diags.HasErrors() {
				t.Fatal(diags)
			}

			rp, diags := e.PlanInstall(t.Context(), m, rigger.Install{Release: appRelease, Namespace: testNamespace, Region: "eu"}, host.Settings{})
			if diags.HasErrors() {
				t.Fatal(diags)
			}

			if got := rp.NextSteps(); got != tt.expected {
				t.Errorf("NextSteps() = %q, want %q", got, tt.expected)
			}
		})
	}
}

// cancelDuringWrite is a cluster whose writes are cancelled while they run:
// the apply is cancelled (cancel) during the write of a release, and the
// write fails as an HTTP request does when its context ends.
type cancelDuringWrite struct {
	*fakeCluster

	cancel context.CancelFunc
}

func (c *cancelDuringWrite) Apply(ctx context.Context, req host.ApplyRequest) (host.Revision, error) {
	c.cancel()

	if err := ctx.Err(); err != nil {
		return host.Revision{}, err
	}

	return c.fakeCluster.Apply(ctx, req)
}

func (c *cancelDuringWrite) Uninstall(ctx context.Context, ref host.ReleaseRef) error {
	c.cancel()

	if err := ctx.Err(); err != nil {
		return err
	}

	return c.fakeCluster.Uninstall(ctx, ref)
}

// A cancel during an apply, a prune or a destroy takes effect between two
// releases: the write of the release being applied is not cut, the rest are
// skipped (review 2026-11-28 R32, design 9.2).
func TestApplyStack_CancelLetsTheReleaseFinish(t *testing.T) {
	t.Parallel()

	f := newFakeCluster()
	c := &cancelDuringWrite{fakeCluster: f}

	e, err := rigger.New(rigger.WithReleases(c), rigger.WithSecrets(f), rigger.WithLogger(slog.New(slog.DiscardHandler)))
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	c.cancel = cancel

	out, diags := e.ApplyStack(ctx, planOf(t, e, stackFiles(twoReleases), nil), rigger.ApplyOptions{})
	if !errors.Is(ctx.Err(), context.Canceled) || len(out) != 2 || out[0].Failed || out[0].Revision != 1 || !out[1].Skipped {
		t.Fatalf("ApplyStack() = %+v, %v; want db applied and app skipped", out, diags)
	}

	cancelledPruneAndDestroy(t, e, c)
}

// cancelledPruneAndDestroy is the second half of
// TestApplyStack_CancelLetsTheReleaseFinish: a prune and a destroy cut by
// a cancel.
func cancelledPruneAndDestroy(t *testing.T, e *rigger.Engine, c *cancelDuringWrite) {
	t.Helper()

	f := c.fakeCluster

	// The rest applied; then a release the stack no longer has, pruned by an
	// apply that is cancelled while it is uninstalled.
	c.cancel = func() {}

	if _, diags := e.ApplyStack(t.Context(), planOf(t, e, stackFiles(twoReleases), nil), rigger.ApplyOptions{}); diags.HasErrors() {
		t.Fatal(diags)
	}

	if _, err := f.Apply(t.Context(), host.ApplyRequest{
		Release: host.ReleaseRef{Namespace: testNamespace, Name: oldRelease}, Owner: host.StackOwner(testNamespace, "shop"),
	}); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	c.cancel = cancel

	out, diags := e.ApplyStack(ctx, planOf(t, e, stackFiles(twoReleases), nil), rigger.ApplyOptions{Prune: true})
	if diags.HasErrors() || len(f.removed) != 1 || f.removed[0] != oldRelease || out[len(out)-1].Failed {
		t.Fatalf("apply with prune = %+v, %v, removed %v; want old removed", out, diags, f.removed)
	}

	ctx, cancel = context.WithCancel(t.Context())
	c.cancel = cancel

	s, diags := e.LoadStack(t.Context(), stackFiles(twoReleases), "s")
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	removed, err := e.DestroyStack(ctx, s)
	if !errors.Is(err, context.Canceled) || len(removed) != 1 || len(f.removed) != 2 {
		t.Fatalf("DestroyStack() = %v, %v, removed %v; want the first release removed and the rest stopped", removed, err, f.removed)
	}
}

// goneMeanwhile is a cluster in which another run uninstalls every release
// right before this one does: its uninstall finds none.
type goneMeanwhile struct{ *fakeCluster }

func (c goneMeanwhile) Uninstall(ctx context.Context, ref host.ReleaseRef) error {
	if err := c.fakeCluster.Uninstall(ctx, ref); err != nil {
		return err
	}

	return fmt.Errorf("release %s: %w", ref.Name, host.ErrNotFound)
}

// A release that is gone already when a prune or a destroy uninstalls it is
// done, not an error (review 2026-11-28 R33).
func TestApplyStack_UninstallOfAReleaseGone(t *testing.T) {
	t.Parallel()

	f := newFakeCluster()

	e, err := rigger.New(rigger.WithReleases(goneMeanwhile{f}), rigger.WithSecrets(f), rigger.WithLogger(slog.New(slog.DiscardHandler)))
	if err != nil {
		t.Fatal(err)
	}

	if _, diags := e.ApplyStack(t.Context(), planOf(t, e, stackFiles(twoReleases), nil), rigger.ApplyOptions{}); diags.HasErrors() {
		t.Fatal(diags)
	}

	if _, err := f.Apply(t.Context(), host.ApplyRequest{
		Release: host.ReleaseRef{Namespace: testNamespace, Name: oldRelease}, Owner: host.StackOwner(testNamespace, "shop"),
	}); err != nil {
		t.Fatal(err)
	}

	out, diags := e.ApplyStack(t.Context(), planOf(t, e, stackFiles(twoReleases), nil), rigger.ApplyOptions{Prune: true})
	if diags.HasErrors() || out[len(out)-1].Failed {
		t.Errorf("prune of a release gone meanwhile = %+v, %v; want it done", out, diags)
	}

	s, diags := e.LoadStack(t.Context(), stackFiles(twoReleases), "s")
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	if removed, err := e.DestroyStack(t.Context(), s); err != nil || len(removed) != 2 {
		t.Errorf("destroy of releases gone meanwhile = %v, %v; want both done", removed, err)
	}
}

// heldTeam is the namespace team of holdingCluster as the status of a
// release that holds it says it.
const heldTeam = "namespace/team: " + namespaceHeld

// namespaceHeld is the reason the servers hold the removal of a namespace.
const namespaceHeld = "namespace"

// dbUpgraded is a plan of the stack of the tests that upgrades db only.
const dbUpgraded = "db:upgrade app:unchanged"

// holdingCluster is a cluster whose servers hold, as those of a federation
// run do, the removal of the namespace team of the releases that have it
// (keeps). A dry run shows the removal as held unless the request makes what
// is held (PruneGuarded); it shows the removal of the ACL policy p of a
// release removed whole, which is not held. An apply of a federation run
// without PruneGuarded that removes team keeps it held in the status of the
// release (holds, with the reason the servers give: reason); any other
// apply removes it.
type holdingCluster struct {
	*fakeCluster
	keeps  map[host.ReleaseRef]bool
	holds  map[host.ReleaseRef]string
	reason string
}

func newHoldingCluster() *holdingCluster {
	return &holdingCluster{
		fakeCluster: newFakeCluster(), keeps: map[host.ReleaseRef]bool{}, holds: map[host.ReleaseRef]string{}, reason: namespaceHeld,
	}
}

func (c *holdingCluster) withHeld(rev host.Revision) host.Revision {
	if reason := c.holds[rev.Release]; reason != "" {
		rev.Held = []string{"namespace/team: " + reason}
	}

	return rev
}

func (c *holdingCluster) Current(ctx context.Context, ref host.ReleaseRef) (host.Revision, error) {
	rev, err := c.fakeCluster.Current(ctx, ref)

	return c.withHeld(rev), err
}

func (c *holdingCluster) Owned(ctx context.Context, owner string) ([]host.Revision, error) {
	revs, err := c.fakeCluster.Owned(ctx, owner)
	for i := range revs {
		revs[i] = c.withHeld(revs[i])
	}

	return revs, err
}

func (c *holdingCluster) Plan(ctx context.Context, req host.ApplyRequest) (host.Plan, error) {
	ref := req.Release
	if !c.keeps[ref] {
		return c.fakeCluster.Plan(ctx, req)
	}

	plan := host.Plan{Release: ref}
	if len(req.Resources) == 0 || c.holds[ref] != "" {
		plan.Changes = append(plan.Changes, host.Change{
			Kind: resource.KindNamespace, Name: "team", Action: host.ActionDelete, Held: !req.PruneGuarded, HeldReason: c.reason,
		})
	}

	if len(req.Resources) == 0 && c.holds[ref] == "" {
		plan.Changes = append(plan.Changes, host.Change{Kind: resource.KindACLPolicy, Name: "p", Action: host.ActionDelete})
	}

	return plan, nil
}

func (c *holdingCluster) Apply(ctx context.Context, req host.ApplyRequest) (host.Revision, error) {
	rev, err := c.fakeCluster.Apply(ctx, req)
	if err != nil || !c.keeps[req.Release] {
		return rev, err
	}

	switch {
	case req.PruneGuarded || !req.Federation:
		c.keeps[req.Release], c.holds[req.Release] = false, ""
	case len(req.Resources) == 0 || c.holds[req.Release] != "":
		c.holds[req.Release] = c.reason
	}

	return c.withHeld(rev), nil
}

func (c *holdingCluster) Uninstall(ctx context.Context, ref host.ReleaseRef) error {
	delete(c.keeps, ref)
	delete(c.holds, ref)

	return c.fakeCluster.Uninstall(ctx, ref)
}

// Forget forgets a release: its resources stay, so what it keeps does too.
func (c *holdingCluster) Forget(ctx context.Context, ref host.ReleaseRef) error {
	delete(c.holds, ref)

	return c.fakeCluster.Forget(ctx, ref)
}

// holdingEngine is an engine over a holding cluster.
func holdingEngine(t *testing.T, c *holdingCluster) *rigger.Engine {
	t.Helper()

	e, err := rigger.New(rigger.WithReleases(c), rigger.WithSecrets(c), rigger.WithLogger(slog.New(slog.DiscardHandler)))
	if err != nil {
		t.Fatal(err)
	}

	return e
}

// outcomeOf is the outcome of the release name among out.
func outcomeOf(t *testing.T, out []rigger.ReleaseOutcome, name string) rigger.ReleaseOutcome {
	t.Helper()

	for _, o := range out {
		if o.Release.Name == name {
			return o
		}
	}

	t.Fatalf("no outcome of %s in %+v", name, out)

	return rigger.ReleaseOutcome{}
}

// applyHolding plans the stack of the tests and applies the plan with opts.
func applyHolding(t *testing.T, e *rigger.Engine, opts rigger.ApplyOptions) []rigger.ReleaseOutcome {
	t.Helper()

	out, diags := e.ApplyStack(t.Context(), planOf(t, e, stackFiles(twoReleases), nil), opts)
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	return out
}

// checkHeld checks that the outcome of the release name is held or not,
// and that the releases uninstalled are removed.
func checkHeld(t *testing.T, c *holdingCluster, out []rigger.ReleaseOutcome, name string, held bool, removed ...string) {
	t.Helper()

	o := outcomeOf(t, out, name)
	if o.Held != held || o.Skipped || o.Failed {
		t.Errorf("outcome of %s = %+v, want held %v", name, o, held)
	}

	// The outcome names what the release holds, with the reason the
	// servers give now.
	var holds []string
	if held {
		holds = []string{"namespace/team: " + c.reason}
	}

	if !slices.Equal(o.Holds, holds) {
		t.Errorf("outcome of %s holds %q, want %q", name, o.Holds, holds)
	}

	if !slices.Equal(c.removed, removed) {
		t.Errorf("uninstalled %v, want %v", c.removed, removed)
	}
}

// checkRevisions checks that the release ref has n revisions; why is what
// the count shows.
func checkRevisions(t *testing.T, c *holdingCluster, ref host.ReleaseRef, n int, why string) {
	t.Helper()

	if got := len(c.releases[ref]); got != n {
		t.Errorf("%s has %d revisions, want %d: %s", ref.Name, got, n, why)
	}
}

// checkHeldAgain checks that the release ref has n revisions and holds for
// the reason of c: one held for another reason is applied again, which
// records the reason.
func checkHeldAgain(t *testing.T, c *holdingCluster, ref host.ReleaseRef, n int) {
	t.Helper()

	if got := len(c.releases[ref]); got != n || c.holds[ref] != c.reason {
		t.Errorf("%s has %d revisions and holds for %q, want %d and %q", ref.Name, got, c.holds[ref], n, c.reason)
	}
}

// checkHoldApply checks that hold is the apply that keeps a removed release
// with only what it holds: a federation apply of no resources by owner, of
// the module of the release, without its digest.
func checkHoldApply(t *testing.T, hold host.ApplyRequest, owner string, module host.ModuleRef) {
	t.Helper()

	if len(hold.Resources) != 0 || !hold.Federation || hold.PruneGuarded || hold.Owner != owner ||
		hold.Module.Digest != module.Digest || hold.Digest != "" {
		t.Errorf("%s was applied with %+v, want a federation apply of no resources by %s, of its module, without its digest",
			hold.Release.Name, hold, owner)
	}
}

// checkHoldingJSON checks that the plan JSON of holding, the plan of a
// release that only holds, says it, and that the JSON of an upgrade of the
// release that does not hold omits it: a client reads it to tell a plan
// that only holds from a real change of the release.
func checkHoldingJSON(t *testing.T, holding rigger.ReleasePlan) {
	t.Helper()

	holdingJSON, err := json.Marshal(holding)
	if err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(string(holdingJSON), `"holding":true`) {
		t.Errorf("plan JSON of the holding %s = %s, want holding true", holding.Release.Name, holdingJSON)
	}

	if !holding.Holding {
		t.Errorf("plan of %s is not holding", holding.Release.Name)
	}

	upgrade := rigger.ReleasePlan{Release: holding.Release, Action: rigger.ActionUpgrade, Held: []string{heldTeam}}

	upgradeJSON, err := json.Marshal(upgrade)
	if err != nil {
		t.Fatal(err)
	}

	if strings.Contains(string(upgradeJSON), "holding") {
		t.Errorf("plan JSON of an upgrade that is not holding = %s, want no holding", upgradeJSON)
	}
}

// A federation run with prune does not uninstall a release it removes that
// holds a resource whose removal stops work: it applies the release without
// resources, which keeps only what it holds, and then leaves it as it is
// while it holds only that, for the same reasons. A release that holds
// nothing is uninstalled as before, and PruneGuarded uninstalls the one
// that holds.
func TestApplyStack_FederationKeepsHoldingRelease(t *testing.T) {
	t.Parallel()

	c := newHoldingCluster()
	e := holdingEngine(t, c)
	owner := host.StackOwner(testNamespace, "shop")

	applyHolding(t, e, rigger.ApplyOptions{})

	old := host.ReleaseRef{Namespace: testNamespace, Name: oldRelease}
	plain := host.ReleaseRef{Namespace: testNamespace, Name: "plain"}
	module := host.ModuleRef{Name: "old", Version: "1.0.0", Digest: "sha256:old"}

	for _, ref := range []host.ReleaseRef{old, plain} {
		if _, err := c.Apply(t.Context(), host.ApplyRequest{Release: ref, Owner: owner, Module: module, Digest: "d1"}); err != nil {
			t.Fatal(err)
		}
	}

	c.keeps[old] = true
	federation := rigger.ApplyOptions{Prune: true, Federation: true}

	// The first run keeps old with only what it holds, and uninstalls plain.
	out := applyHolding(t, e, federation)
	checkHeld(t, c, out, oldRelease, true, "plain")
	checkHeld(t, c, out, "plain", false, "plain")

	revs := c.releases[old]
	if len(revs) != 2 {
		t.Fatalf("old has %d revisions, want 2", len(revs))
	}

	checkHoldApply(t, revs[1], owner, module)

	// The plan shows what it holds; a second run changes nothing.
	plan := planOf(t, e, stackFiles(twoReleases), nil)
	if rp := plan.Releases[len(plan.Releases)-1]; rp.Release != old || !slices.Equal(rp.Held, []string{heldTeam}) {
		t.Errorf("plan of %s holds %v, want old holding %s", rp.Release.Name, rp.Held, heldTeam)
	}

	checkHeld(t, c, applyHolding(t, e, federation), oldRelease, true, "plain")
	checkRevisions(t, c, old, 2, "a release that holds only what it held is not applied again")

	// Held for another reason now, it is applied again, which records it.
	c.reason = "namespace, with its quota"
	checkHeld(t, c, applyHolding(t, e, federation), oldRelease, true, "plain")
	checkHeldAgain(t, c, old, 3)

	// PruneGuarded uninstalls it.
	federation.PruneGuarded = true
	checkHeld(t, c, applyHolding(t, e, federation), oldRelease, false, "plain", oldRelease)
}

// A release of the stack whose current revision holds a resource is planned
// as an upgrade, which shows the held change, not as unchanged: a federation
// run without PruneGuarded does not apply it again while it would change
// nothing but what it holds, for the reasons it holds it, a run with
// PruneGuarded applies it, and then it is unchanged.
func TestApplyStack_FederationHoldingRelease(t *testing.T) {
	t.Parallel()

	c := newHoldingCluster()
	e := holdingEngine(t, c)

	applyHolding(t, e, rigger.ApplyOptions{})

	db := host.ReleaseRef{Namespace: testNamespace, Name: "db"}
	c.keeps[db], c.holds[db] = true, namespaceHeld

	plan := planOf(t, e, stackFiles(twoReleases), nil)
	if got := actions(plan); got != dbUpgraded {
		t.Fatalf("plan = %s, want db upgraded", got)
	}

	if rp := plan.Releases[0]; !slices.Equal(rp.Held, []string{heldTeam}) || len(rp.Changes) != 1 || !rp.Changes[0].Held {
		t.Errorf("plan of db = %+v, want it holding %s", rp, heldTeam)
	}

	// The plan JSON says it, which a client reads to tell a plan that only
	// holds from a real change of the release; an upgrade that does not
	// hold omits it.
	checkHoldingJSON(t, plan.Releases[0])

	checkHeld(t, c, applyHolding(t, e, rigger.ApplyOptions{Prune: true, Federation: true}), "db", true)
	checkRevisions(t, c, db, 1, "an apply that would change only what it holds is not made")

	// Held for another reason now, it is applied again, which records it.
	c.reason = "namespace, with its quota"
	checkHeld(t, c, applyHolding(t, e, rigger.ApplyOptions{Prune: true, Federation: true}), "db", true)
	checkHeldAgain(t, c, db, 2)

	checkHeld(t, c, applyHolding(t, e, rigger.ApplyOptions{Prune: true, Federation: true, PruneGuarded: true}), "db", false)

	if revs := c.releases[db]; len(revs) != 3 || !revs[2].PruneGuarded || !revs[2].Federation {
		t.Errorf("db has the revisions %+v, want a third one applied with Federation and PruneGuarded", revs)
	}

	if got := actions(planOf(t, e, stackFiles(twoReleases), nil)); got != bothUnchanged {
		t.Errorf("plan after the prune = %s, want %s", got, bothUnchanged)
	}
}
