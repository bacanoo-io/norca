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
	"testing"
	"testing/fstest"
	"time"

	"github.com/hashicorp/hcl/v2"
	"github.com/zclconf/go-cty/cty"

	rigger "github.com/bacanoo-io/norca/rigger"
	"github.com/bacanoo-io/norca/rigger/host"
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

func (c *cancelDuringWrite) Uninstall(ctx context.Context, ref host.ReleaseRef, opts host.UninstallOptions) error {
	c.cancel()

	if err := ctx.Err(); err != nil {
		return err
	}

	return c.fakeCluster.Uninstall(ctx, ref, opts)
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

	removed, err := e.DestroyStack(ctx, s, rigger.DestroyOptions{})
	if !errors.Is(err, context.Canceled) || len(removed) != 1 || len(f.removed) != 2 {
		t.Fatalf("DestroyStack() = %v, %v, removed %v; want the first release removed and the rest stopped", removed, err, f.removed)
	}
}

// goneMeanwhile is a cluster in which another run uninstalls every release
// right before this one does: its uninstall finds none.
type goneMeanwhile struct{ *fakeCluster }

func (c goneMeanwhile) Uninstall(ctx context.Context, ref host.ReleaseRef, opts host.UninstallOptions) error {
	if err := c.fakeCluster.Uninstall(ctx, ref, opts); err != nil {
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

	if removed, err := e.DestroyStack(t.Context(), s, rigger.DestroyOptions{}); err != nil || len(removed) != 2 {
		t.Errorf("destroy of releases gone meanwhile = %v, %v; want both done", removed, err)
	}
}

// statusTorn is a cluster whose release db has its record and not its
// current revision, as an uninstall or an apply interrupted between its two
// writes leaves it: the stack owns it, and Current does not find it.
type statusTorn struct{ *fakeCluster }

func (c statusTorn) Current(ctx context.Context, ref host.ReleaseRef) (host.Revision, error) {
	if ref.Name == "db" {
		return host.Revision{}, host.ErrNotFound
	}

	return c.fakeCluster.Current(ctx, ref)
}

// The status of a stack shows a release whose record is there without its
// current revision as the list of the releases has it, and a destroy of
// the stack removes it with the others.
func TestStack_StatusAndDestroyOfARecordWithoutRevision(t *testing.T) {
	t.Parallel()

	f := newFakeCluster()
	files := stackFiles(twoReleases)

	if _, diags := stackEngine(t, f).ApplyStack(t.Context(), planOf(t, stackEngine(t, f), files, nil), rigger.ApplyOptions{}); diags.HasErrors() {
		t.Fatal(diags)
	}

	torn := statusTorn{f}

	e, err := rigger.New(rigger.WithReleases(torn), rigger.WithSecrets(f), rigger.WithLogger(slog.New(slog.DiscardHandler)))
	if err != nil {
		t.Fatal(err)
	}

	s := mustLoad(t, e, files)

	status, err := e.StackStatus(t.Context(), s)
	if err != nil {
		t.Fatalf("status of a stack with a record without its revision: %v", err)
	}

	var names []string
	for _, rs := range status {
		names = append(names, rs.Revision.Release.Name)
	}

	slices.Sort(names)

	if !slices.Equal(names, []string{"app", "db"}) {
		t.Errorf("releases of the status = %q, want app and db", names)
	}

	removed, err := e.DestroyStack(t.Context(), s, rigger.DestroyOptions{})
	if err != nil {
		t.Fatalf("destroy of a stack with a record without its revision: %v", err)
	}

	if len(removed) != 2 || len(f.releases) != 0 {
		t.Errorf("destroy removed %v and left %v, want both removed", removed, f.releases)
	}
}
