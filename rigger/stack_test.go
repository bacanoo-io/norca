// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package rigger_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/fstest"

	"github.com/hashicorp/hcl/v2"
	"github.com/zclconf/go-cty/cty"

	rigger "github.com/bacanoo-io/norca/rigger"
	"github.com/bacanoo-io/norca/rigger/host"
	"github.com/bacanoo-io/norca/rigger/resource"
)

// fakeCluster is a release API and a secret store in memory.
type fakeCluster struct {
	mu       sync.Mutex
	releases map[host.ReleaseRef][]host.ApplyRequest
	secrets  map[string]map[string]host.Sensitive
	// owners are the owners of the secrets, by secretKey.
	owners map[string]string
	// removed are the releases uninstalled, in order.
	removed []string
	// purges are the secrets in the namespace each release would delete, by
	// the release (host.Change.Purge), and purged the releases that were
	// written with the word to delete them.
	purges map[string]string
	purged []string
}

func newFakeCluster() *fakeCluster {
	return &fakeCluster{releases: map[host.ReleaseRef][]host.ApplyRequest{}, secrets: map[string]map[string]host.Sensitive{}, owners: map[string]string{}}
}

func (f *fakeCluster) revision(ref host.ReleaseRef) (host.Revision, bool) {
	revs := f.releases[ref]
	if len(revs) == 0 {
		return host.Revision{}, false
	}

	last := revs[len(revs)-1]

	return host.Revision{
		Release: ref, Number: uint64(len(revs)), Module: last.Module, Digest: last.Digest, Owner: last.Owner,
		Status: host.StatusDeployed,
	}, true
}

func (f *fakeCluster) Current(_ context.Context, ref host.ReleaseRef) (host.Revision, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if rev, ok := f.revision(ref); ok {
		return rev, nil
	}

	return host.Revision{}, host.ErrNotFound
}

func (f *fakeCluster) History(ctx context.Context, ref host.ReleaseRef) ([]host.Revision, error) {
	rev, err := f.Current(ctx, ref)

	return []host.Revision{rev}, err
}

func (f *fakeCluster) Owned(_ context.Context, owner string) ([]host.Revision, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	var out []host.Revision

	for ref := range f.releases {
		if rev, ok := f.revision(ref); ok && rev.Owner == owner {
			out = append(out, rev)
		}
	}

	return out, nil
}

// List returns the current revisions of the releases of a namespace.
func (f *fakeCluster) List(_ context.Context, namespace string) ([]host.Revision, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	var out []host.Revision

	for ref := range f.releases {
		if rev, ok := f.revision(ref); ok && ref.Namespace == namespace {
			out = append(out, rev)
		}
	}

	return out, nil
}

// Plan answers the dry run of the servers: an update of a release that
// exists, a create for a new one.
func (f *fakeCluster) Plan(_ context.Context, req host.ApplyRequest) (host.Plan, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	action := host.ActionUpdate
	if _, ok := f.revision(req.Release); !ok {
		action = host.ActionCreate
	}

	changes := append([]host.Change{{Kind: "job", Name: "x", Action: action}}, f.purge(req.Release)...)

	return host.Plan{Release: req.Release, Changes: changes}, nil
}

func (f *fakeCluster) PlanUninstall(_ context.Context, ref host.ReleaseRef) (host.Plan, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if _, ok := f.revision(ref); !ok {
		return host.Plan{}, host.ErrNotFound
	}

	return host.Plan{Release: ref, Changes: f.purge(ref)}, nil
}

// purge is the deletion of the namespace a release would take secrets with.
func (f *fakeCluster) purge(ref host.ReleaseRef) []host.Change {
	what, ok := f.purges[ref.Name]
	if !ok {
		return nil
	}

	return []host.Change{{Kind: resource.KindNamespace, Name: "of-" + ref.Name, Action: host.ActionDelete, Purge: what}}
}

func (f *fakeCluster) Drift(_ context.Context, ref host.ReleaseRef) (host.Drift, error) {
	return host.Drift{Release: ref}, nil
}

func (f *fakeCluster) Apply(_ context.Context, req host.ApplyRequest) (host.Revision, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if req.PurgeSecrets {
		f.purged = append(f.purged, req.Release.Name)
	}

	f.releases[req.Release] = append(f.releases[req.Release], req)
	rev, _ := f.revision(req.Release)

	return rev, nil
}

func (f *fakeCluster) Rollback(context.Context, host.ReleaseRef, uint64) (host.Revision, error) {
	return host.Revision{}, errors.New("not in the fake")
}

func (f *fakeCluster) Uninstall(_ context.Context, ref host.ReleaseRef, opts host.UninstallOptions) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	if opts.PurgeSecrets {
		f.purged = append(f.purged, ref.Name)
	}

	delete(f.releases, ref)
	f.removed = append(f.removed, ref.Name)

	return nil
}

// secretKey is the key of the secret of a path in a namespace in the fake
// cluster.
func secretKey(namespace, path string) string { return namespace + ":" + path }

func (f *fakeCluster) Ensure(_ context.Context, s host.Secret) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	key := secretKey(s.Namespace, s.Path)

	now, ok := f.secrets[key]
	if ok && (!s.Overwrite || (s.Replaces != nil && !s.ReplacesOnly(now))) {
		return false, nil
	}

	if !ok && !s.Overwrite {
		f.owners[key] = s.Owner
	}

	f.secrets[key] = maps.Clone(s.Items)

	return true, nil
}

func (f *fakeCluster) Read(_ context.Context, namespace, path string) (host.Secret, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	key := secretKey(namespace, path)
	if items, ok := f.secrets[key]; ok {
		return host.Secret{Namespace: namespace, Path: path, Items: maps.Clone(items), Owner: f.owners[key]}, nil
	}

	return host.Secret{}, host.ErrNotFound
}

// stackFiles is a stack with a database and an application that reads its
// output, as local modules.
func stackFiles(stack string) fstest.MapFS {
	return fstest.MapFS{
		stackPath:                     {Data: []byte(stack)},
		"s/variables.hcl":             {Data: []byte("variable \"size\" {\n  default = 1\n}\n")},
		"s/secrets.hcl":               {Data: []byte("secret \"apps/db\" {\n  items = { password = \"!generate:db\" }\n}\n")},
		"s/modules/db/metadata.hcl":   {Data: []byte("module {\n  name    = \"db\"\n  version = \"1.0.0\"\n}\n")},
		"s/modules/db/variables.hcl":  {Data: []byte("variable \"size\" {}\n\nvariable \"password\" {\n  sensitive = true\n}\n")},
		"s/modules/db/db.var.hcl":     {Data: []byte("variable \"db\" {\n  path = \"apps/db/info\"\n\n  items {\n    size     = var.size\n    password = var.password\n  }\n}\n")},
		"s/modules/db/outputs.hcl":    {Data: []byte("output \"service\" {\n  value = \"${rigger.release}-svc\"\n}\n")},
		"s/modules/app/metadata.hcl":  {Data: []byte("module {\n  name    = \"app\"\n  version = \"1.0.0\"\n}\n")},
		"s/modules/app/variables.hcl": {Data: []byte("variable \"db\" {}\n")},
		"s/modules/app/app.var.hcl":   {Data: []byte("variable \"app\" {\n  path = \"apps/app\"\n\n  items {\n    db = var.db\n  }\n}\n")},
	}
}

// bothInstalled is the plan of twoReleases on an empty cluster.
const bothInstalled = "db:install app:install"

const twoReleases = `rigger {
  name      = "shop"
  region    = "eu"
  namespace = "apps"
}

module "app" {
  source = "./modules/app"
  values = { db = module.db.service }
}

module "db" {
  source = "./modules/db"
  values = { size = var.size, password = "!generate:db" }
}
`

// stackPath is stack.hcl of the stack of the tests, in its root.
const stackPath = "s/stack.hcl"

// metadataFile is the file of the metadata of a module or a stack.
const metadataFile = "metadata.hcl"

// sizeVariable is the variable size of the stack of the tests.
const sizeVariable = "size"

// bothUnchanged is a plan of the stack of the tests that changes nothing.
const bothUnchanged = "db:unchanged app:unchanged"

// variablesFile is the file of the variables of a module or a stack.
const variablesFile = "variables.hcl"

// testNamespace is the namespace of the stack of the tests.
const testNamespace = "apps"

func stackEngine(t *testing.T, f *fakeCluster) *rigger.Engine {
	t.Helper()

	e, err := rigger.New(rigger.WithReleases(f), rigger.WithSecrets(f), rigger.WithLogger(slog.New(slog.DiscardHandler)))
	if err != nil {
		t.Fatal(err)
	}

	return e
}

func planOf(t *testing.T, e *rigger.Engine, fsys fstest.MapFS, values rigger.Values) *rigger.StackPlan {
	t.Helper()

	s, diags := e.LoadStack(t.Context(), fsys, "s")
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	plan, diags := e.PlanStack(t.Context(), s, values)
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	return plan
}

func actions(plan *rigger.StackPlan) string {
	var out []string
	for _, r := range plan.Releases {
		out = append(out, r.Release.Name+":"+string(r.Action))
	}

	return strings.Join(out, " ")
}

// A directory that is none of the root holds no stack: none is returned
// with the diagnostics, not one whose every method fails.
func TestEngine_LoadStackInvalidDir(t *testing.T) {
	t.Parallel()

	e := engine(t)

	loaders := map[string]func(context.Context, fs.FS, string) (*rigger.Stack, hcl.Diagnostics){
		"LoadStack": e.LoadStack,
		"ReadStack": e.ReadStack,
	}

	for name, load := range loaders {
		for _, dir := range []string{"../s", "/s"} {
			t.Run(name+" "+dir, func(t *testing.T) {
				t.Parallel()

				s, diags := load(t.Context(), stackFiles(twoReleases), dir)
				if !strings.Contains(diags.Error(), "Stack not read") {
					t.Errorf("diagnostics = %q, want the stack not read", diags.Error())
				}

				if s != nil {
					noPanic(t, func() { t.Errorf("a stack named %q was returned, want none", s.Name()) })
				}
			})
		}
	}
}

// Every stack of examples/ reads without a diagnostic, by what a program
// reads of a stack without fetching its modules: its name, its digest, and
// of a published stack the metadata, which names it as its rigger block
// does (design 7.5).
func TestEngine_ReadStack_Examples(t *testing.T) {
	t.Parallel()

	for _, dir := range exampleStacks(t) {
		t.Run(dir, func(t *testing.T) {
			t.Parallel()

			s, diags := engine(t).ReadStack(t.Context(), os.DirFS(examplesDir), dir)
			for _, d := range diags {
				t.Errorf("ReadStack(): %s", d)
			}

			if diags.HasErrors() {
				return
			}

			if s.Name() == "" {
				t.Error("the stack has no name")
			}

			if digest, err := s.Digest(); err != nil || !strings.HasPrefix(digest, "sha256:") {
				t.Errorf("Digest() = %q, %v", digest, err)
			}

			if md := s.Metadata(); md != nil && (md.Name != s.Name() || md.Version == "") {
				t.Errorf("the metadata names the stack %q %q, the rigger block %q", md.Name, md.Version, s.Name())
			}
		})
	}
}

// What rigger show describes of a stack without evaluating it: its
// variables, its outputs and its module blocks with their sources and
// constraints. A module the lock file does not pin has no version.
func TestStack_Summary(t *testing.T) {
	t.Parallel()

	fsys := stackFiles(twoReleases + "\nmodule \"cache\" {\n  source  = \"norca/redis\"\n  version = \"~> 0.4\"\n}\n")
	fsys["s/outputs.hcl"] = &fstest.MapFile{Data: []byte("output \"service\" {\n  value       = module.db.service\n  description = \"The database\"\n}\n")}

	s, diags := engine(t).ReadStack(t.Context(), fsys, "s")
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	if got := fmt.Sprintf("%+v", s.Variables()); got != "[{Name:size Description: Type:any Default:1 Required:false Sensitive:false}]" {
		t.Errorf("Variables() = %s", got)
	}

	if got := fmt.Sprintf("%+v", s.Outputs()); got != "[{Name:service Description:The database Sensitive:false}]" {
		t.Errorf("Outputs() = %s", got)
	}

	want := "[{Release:app Source:./modules/app Constraint: Version:} {Release:db Source:./modules/db Constraint: Version:} " +
		"{Release:cache Source:norca/redis Constraint:~> 0.4 Version:}]"
	if got := fmt.Sprintf("%+v", s.Modules()); got != want {
		t.Errorf("Modules() = %s, want %s", got, want)
	}
}

func TestStack_PlanApply(t *testing.T) {
	t.Parallel()

	f := newFakeCluster()
	e := stackEngine(t, f)
	fsys := stackFiles(twoReleases)

	plan := planOf(t, e, fsys, nil)
	if got := actions(plan); got != bothInstalled {
		t.Fatalf("plan = %s, want db then app installed", got)
	}

	if strings.Join(plan.Generate, ",") != "db" || plan.Secrets[0].Action != "create" || !plan.HasChanges(false) {
		t.Errorf("plan generates %v, secrets %+v", plan.Generate, plan.Secrets)
	}

	if _, diags := e.ApplyStack(t.Context(), plan, rigger.ApplyOptions{}); diags.HasErrors() {
		t.Fatal(diags)
	}

	checkApplied(t, f)

	again := planOf(t, e, fsys, nil)
	if got := actions(again); got != bothUnchanged || again.HasChanges(false) {
		t.Errorf("plan after apply = %s, generate %v, secrets %+v; want nothing to do", got, again.Generate, again.Secrets)
	}

	bigger := planOf(t, e, fsys, rigger.Values{sizeVariable: {Value: ctyNumber(3)}})
	if got := actions(bigger); got != "db:upgrade app:unchanged" || len(bigger.Releases[0].Changes) == 0 {
		t.Errorf("plan with another size = %s", got)
	}
}

// driftedCluster is the cluster of the stack tests in which the resources
// of the releases named in drifted differ from their current revision.
type driftedCluster struct {
	*fakeCluster

	drifted map[string]bool
}

func (c *driftedCluster) Drift(_ context.Context, ref host.ReleaseRef) (host.Drift, error) {
	d := host.Drift{Release: ref}
	if c.drifted[ref.Name] {
		d.Entries = []host.DriftEntry{{Kind: "job", Name: ref.Name, Detail: "the job was stopped"}}
	}

	return d, nil
}

// A release whose resources were changed in the cluster is not unchanged:
// the plan shows the drift and upgrades it, with changes (exit 2), and the
// apply writes it again (review 2026-11-28 R17, design 9.3).
func TestStack_PlanShowsDrift(t *testing.T) {
	t.Parallel()

	f := newFakeCluster()
	c := &driftedCluster{fakeCluster: f, drifted: map[string]bool{}}

	e, err := rigger.New(rigger.WithReleases(c), rigger.WithSecrets(f), rigger.WithLogger(slog.New(slog.DiscardHandler)))
	if err != nil {
		t.Fatal(err)
	}

	fsys := stackFiles(twoReleases)

	if _, diags := e.ApplyStack(t.Context(), planOf(t, e, fsys, nil), rigger.ApplyOptions{}); diags.HasErrors() {
		t.Fatal(diags)
	}

	c.drifted["db"] = true

	plan := planOf(t, e, fsys, nil)
	if got := actions(plan); got != "db:upgrade app:unchanged" || !plan.HasChanges(false) {
		t.Fatalf("plan of a drifted db = %s, has changes %t; want db upgraded", got, plan.HasChanges(false))
	}

	if drift := plan.Releases[0].Drift; len(drift) != 1 || drift[0].Detail != "the job was stopped" {
		t.Errorf("the plan of db shows the drift %+v, want the entry of the server", drift)
	}

	if _, diags := e.ApplyStack(t.Context(), plan, rigger.ApplyOptions{}); diags.HasErrors() {
		t.Fatal(diags)
	}

	if got := len(f.releases[host.ReleaseRef{Namespace: testNamespace, Name: "db"}]); got != 2 {
		t.Errorf("db has %d revisions, want the drifted release applied again", got)
	}
}

// A stack that a client fetched from a repository says at which commit: the
// releases of its own modules record it. The commit is no part of the
// digest of a release: the same stack at another commit changes nothing,
// and the releases keep the commit that last changed them.
func TestStack_Commit(t *testing.T) {
	t.Parallel()

	f := newFakeCluster()
	e := stackEngine(t, f)
	first, second := strings.Repeat("1", 40), strings.Repeat("2", 40)

	planAt := func(commit string) *rigger.StackPlan {
		s, diags := e.LoadStack(t.Context(), stackFiles(twoReleases), "s")
		if diags.HasErrors() {
			t.Fatal(diags)
		}

		s.SetCommit(commit)

		plan, diags := e.PlanStack(t.Context(), s, nil)
		if diags.HasErrors() {
			t.Fatal(diags)
		}

		return plan
	}

	plan := planAt(first)
	if _, diags := e.ApplyStack(t.Context(), plan, rigger.ApplyOptions{}); diags.HasErrors() {
		t.Fatal(diags)
	}

	if len(f.releases) != 2 {
		t.Fatalf("%d releases applied, want db and app", len(f.releases))
	}

	for ref, reqs := range f.releases {
		if got := reqs[len(reqs)-1].Module.Commit; got != first {
			t.Errorf("the release %s records the commit %q, want that of the stack, %q", ref.Name, got, first)
		}
	}

	if got := actions(planAt(second)); got != bothUnchanged {
		t.Errorf("the plan of the same stack at another commit = %s, want nothing to do", got)
	}
}

// checkApplied checks what an apply of the stack wrote: the generated
// password in the secret and the secret item, not in the revision, and the
// output of db in app.
func checkApplied(t *testing.T, f *fakeCluster) {
	t.Helper()

	db := f.releases[host.ReleaseRef{Namespace: testNamespace, Name: "db"}][0]
	generated := f.secrets[secretKey(testNamespace, "rigger/stacks/shop/generated")]["db"].Reveal()

	if len(generated) != 32 || f.secrets[secretKey(testNamespace, "apps/db")]["password"].Reveal() != generated {
		t.Errorf("generated %q, secret %q: want one value of 32 characters in both", generated, f.secrets[secretKey(testNamespace, "apps/db")]["password"].Reveal())
	}

	if data, _ := json.Marshal(db.Values); strings.Contains(string(data), generated) || db.Secrets[host.SecretsKey(resource.KindVariable, "db")]["password"].Reveal() != generated {
		t.Errorf("the revision records %s; the password must be a secret item only", data)
	}

	app := f.releases[host.ReleaseRef{Namespace: testNamespace, Name: appRelease}][0]
	if !strings.Contains(string(app.Resources[0].Spec), `"db":"db-svc"`) || app.Owner != "apps/shop" {
		t.Errorf("app = %s, owner %q", app.Resources[0].Spec, app.Owner)
	}
}

func TestStack_Prune(t *testing.T) {
	t.Parallel()

	f := newFakeCluster()
	e := stackEngine(t, f)

	if _, diags := e.ApplyStack(t.Context(), planOf(t, e, stackFiles(twoReleases), nil), rigger.ApplyOptions{}); diags.HasErrors() {
		t.Fatal(diags)
	}

	plan := planOf(t, e, stackFiles(onlyDB), nil)
	if got := actions(plan); got != "db:unchanged app:remove" {
		t.Fatalf("plan = %s, want app removed", got)
	}

	// A removal is a change only for an apply with prune (review 2026-11-28
	// R39): without it the plan exits 0 after every apply.
	if plan.HasChanges(false) || !plan.HasChanges(true) {
		t.Errorf("a plan of a removal has changes %t without prune and %t with it, want false and true",
			plan.HasChanges(false), plan.HasChanges(true))
	}

	out, diags := e.ApplyStack(t.Context(), plan, rigger.ApplyOptions{})
	if diags.HasErrors() || !out[1].Skipped || len(f.releases) != 2 {
		t.Fatalf("apply without prune: %+v %v; the release stays", out, diags)
	}

	if _, diags := e.ApplyStack(t.Context(), plan, rigger.ApplyOptions{Prune: true}); diags.HasErrors() || len(f.releases) != 1 {
		t.Fatalf("apply with prune left %d releases: %v", len(f.releases), diags)
	}

	s, _ := e.LoadStack(t.Context(), stackFiles(onlyDB), "s")
	if removed, err := e.DestroyStack(t.Context(), s, rigger.DestroyOptions{}); err != nil || len(removed) != 1 || len(f.releases) != 0 {
		t.Fatalf("destroy removed %v: %v", removed, err)
	}
}

func TestStack_Errors(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		stack    string
		expected string
	}{
		{
			name:     "a cycle",
			stack:    strings.Replace(twoReleases, "values = { size = var.size, password = \"!generate:db\" }", "values = { size = module.app.x, password = \"x\" }", 1),
			expected: "module.app → module.db → module.app",
		},
		{
			name:     "an unknown release in depends_on",
			stack:    strings.Replace(twoReleases, "source = \"./modules/app\"", "source = \"./modules/app\"\n  depends_on = [module.cache]", 1),
			expected: "depends_on names module.cache",
		},
		{
			name:     "a source of the global registry not synced",
			stack:    strings.Replace(twoReleases, "\"./modules/app\"", "\"example/app\"", 1),
			expected: "example/app has no entry in rigger.lock.hcl",
		},
		{
			name:     "an invalid release name",
			stack:    strings.Replace(twoReleases, "module \"app\"", "module \"App\"", 1),
			expected: `"App" is not a name of a release`,
		},
		{
			name:     "a value the module does not take",
			stack:    strings.Replace(twoReleases, "values = { db = module.db.service }", "values = { db = module.db.service, size = 1 }", 1),
			expected: `The module "app" has no variable "size"`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			e := stackEngine(t, newFakeCluster())

			s, diags := e.LoadStack(t.Context(), stackFiles(tt.stack), "s")
			if !diags.HasErrors() {
				_, diags = e.PlanStack(t.Context(), s, nil)
			}

			if !strings.Contains(diags.Error(), tt.expected) {
				t.Errorf("diagnostics = %q, want them to contain %q", diags.Error(), tt.expected)
			}
		})
	}
}

func TestStack_Disabled(t *testing.T) {
	t.Parallel()

	e := stackEngine(t, newFakeCluster())
	stack := strings.Replace(twoReleases, "source = \"./modules/app\"", "source = \"./modules/app\"\n  enabled = var.size > 1", 1)

	if got := actions(planOf(t, e, stackFiles(stack), nil)); got != "db:install app:disabled" {
		t.Errorf("plan = %s, want app disabled", got)
	}
}

var _ = hcl.Diagnostics{}

func ctyNumber(n int64) cty.Value { return cty.NumberIntVal(n) }

// cancelAfterFirst is the cluster of the stack tests that cancels the
// context of the apply after it applied the first release.
type cancelAfterFirst struct {
	*fakeCluster

	cancel context.CancelFunc
}

func (c *cancelAfterFirst) Apply(ctx context.Context, req host.ApplyRequest) (host.Revision, error) {
	rev, err := c.fakeCluster.Apply(ctx, req)
	c.cancel()

	return rev, err
}

// failFirst is the cluster of the stack tests that fails every apply.
type failFirst struct {
	*fakeCluster
}

var errApplyFails = errors.New("the deployment failed")

func (c *failFirst) Apply(context.Context, host.ApplyRequest) (host.Revision, error) {
	return host.Revision{}, errApplyFails
}

// A release whose apply fails is a failed outcome, not one that is done; the
// releases after it are skipped.
func TestStack_FailedReleaseOutcome(t *testing.T) {
	t.Parallel()

	f := newFakeCluster()

	e, err := rigger.New(rigger.WithReleases(&failFirst{fakeCluster: f}), rigger.WithSecrets(f), rigger.WithLogger(slog.New(slog.DiscardHandler)))
	if err != nil {
		t.Fatal(err)
	}

	plan := planOf(t, e, stackFiles(twoReleases), nil)

	out, diags := e.ApplyStack(t.Context(), plan, rigger.ApplyOptions{})
	if !strings.Contains(diags.Error(), errApplyFails.Error()) {
		t.Fatalf("ApplyStack() = %v, want the error of the apply", diags)
	}

	if len(out) != 2 || !out[0].Failed || out[0].Skipped || out[1].Failed || !out[1].Skipped {
		t.Fatalf("outcomes %+v, want db failed and app skipped", out)
	}
}

// A cancel stops an apply between two releases: the release being applied
// finishes, the rest are skipped; a destroy stops so too.
func TestStack_CancelBetweenReleases(t *testing.T) {
	t.Parallel()

	f := newFakeCluster()
	ctx, cancel := context.WithCancel(t.Context())
	c := &cancelAfterFirst{fakeCluster: f, cancel: cancel}

	e, err := rigger.New(rigger.WithReleases(c), rigger.WithSecrets(f), rigger.WithLogger(slog.New(slog.DiscardHandler)))
	if err != nil {
		t.Fatal(err)
	}

	plan := planOf(t, e, stackFiles(twoReleases), nil)

	out, diags := e.ApplyStack(ctx, plan, rigger.ApplyOptions{})
	if !strings.Contains(diags.Error(), "stopped before release apps/app") || !strings.Contains(diags.Error(), context.Canceled.Error()) {
		t.Fatalf("ApplyStack() = %v, want stopped by the cancel", diags)
	}

	if len(out) != 2 || out[0].Skipped || !out[1].Skipped || len(f.releases) != 1 {
		t.Fatalf("outcomes %+v and %d releases, want db applied and app skipped", out, len(f.releases))
	}

	s, _ := e.LoadStack(t.Context(), stackFiles(twoReleases), "s")

	removed, err := e.DestroyStack(ctx, s, rigger.DestroyOptions{})
	if !errors.Is(err, context.Canceled) || len(removed) != 0 || len(f.releases) != 1 {
		t.Fatalf("DestroyStack() with a cancelled context = %v, %v; want nothing removed", removed, err)
	}
}

// A destroy removes the releases in the reverse of the order of an apply:
// app reads db, so app goes first, whatever the order of the blocks; a
// release no longer in the stack goes before them.
func TestStack_DestroyOrder(t *testing.T) {
	t.Parallel()

	f := newFakeCluster()
	e := stackEngine(t, f)

	plan := planOf(t, e, stackFiles(twoReleases), nil)
	if got := actions(plan); got != bothInstalled {
		t.Fatalf("plan = %s", got)
	}

	if _, diags := e.ApplyStack(t.Context(), plan, rigger.ApplyOptions{}); diags.HasErrors() {
		t.Fatal(diags)
	}

	// A release of the stack that it no longer has.
	if _, err := f.Apply(t.Context(), host.ApplyRequest{Release: host.ReleaseRef{Namespace: testNamespace, Name: oldRelease}, Owner: host.StackOwner(testNamespace, "shop")}); err != nil {
		t.Fatal(err)
	}

	s, diags := e.LoadStack(t.Context(), stackFiles(twoReleases), "s")
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	if _, err := e.DestroyStack(t.Context(), s, rigger.DestroyOptions{}); err != nil {
		t.Fatal(err)
	}

	if got := strings.Join(f.removed, " "); got != "old app db" {
		t.Errorf("removed %s, want old, then app, then db", got)
	}
}

// noPanic fails the test when fn panics: a panic of the engine ends the
// process of a server that embeds it.
func noPanic(t *testing.T, fn func()) {
	t.Helper()

	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("panic: %v", r)
		}
	}()

	fn()
}

// sensitiveStack is a stack of the module db, with the variables and the
// secrets given.
func sensitiveStack(stack, variables, secrets string) fstest.MapFS {
	files := stackFiles("rigger {\n  name      = \"shop\"\n  namespace = \"apps\"\n}\n\n" + stack)
	files["s/variables.hcl"] = &fstest.MapFile{Data: []byte(variables)}
	files["s/secrets.hcl"] = &fstest.MapFile{Data: []byte(secrets)}

	return files
}

// A value that is sensitive as a whole is taken where its parts may be
// sensitive: the values of a release and the items of a secret.
func TestPlanStack_SensitiveObjects(t *testing.T) {
	t.Parallel()

	fsys := sensitiveStack(
		"module \"db\" {\n  source = \"./modules/db\"\n  values = var.db\n}\n",
		"variable \"db\" {\n  sensitive = true\n  default   = { size = 2, password = \"pw\" }\n}\n",
		"secret \"apps/db\" {\n  items = var.db\n}\n",
	)

	noPanic(t, func() {
		f := newFakeCluster()
		e := stackEngine(t, f)

		if _, diags := e.ApplyStack(t.Context(), planOf(t, e, fsys, nil), rigger.ApplyOptions{}); diags.HasErrors() {
			t.Fatal(diags)
		}

		db := f.releases[host.ReleaseRef{Namespace: testNamespace, Name: "db"}][0]
		if len(db.Values) != 0 {
			t.Errorf("the revision records %v, want none of a sensitive object", db.Values)
		}

		size, password := db.Secrets[host.SecretsKey(resource.KindVariable, "db")]["size"], db.Secrets[host.SecretsKey(resource.KindVariable, "db")]["password"]
		if size.Reveal() != "2" || password.Reveal() != "pw" {
			t.Errorf("secret items = %q, %q, want 2 and pw", size.Reveal(), password.Reveal())
		}

		if got := f.secrets[secretKey(testNamespace, "apps/db")]["password"]; got.Reveal() != "pw" {
			t.Errorf("the secret holds %q, want pw", got.Reveal())
		}
	})
}

// A sensitive value where none may be is an error that says so.
func TestPlanStack_SensitiveRefused(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		stack     string
		variables string
		onceFile  string
		module    map[string]string
		expected  string
	}{
		{
			name:      "overwrite of a secret",
			variables: "variable \"b\" {\n  sensitive = true\n  default   = true\n}\n",
			onceFile:  "secret \"apps/db\" {\n  items     = { a = \"x\" }\n  overwrite = var.b\n}\n",
			expected:  "A sensitive value can't be used in overwrite of a secret",
		},
		{
			name:     "item_of",
			stack:    "module \"db\" {\n  source = \"./modules/db\"\n  values = { l = [\"!generate:g\"] }\n}\n",
			module:   map[string]string{variablesFile: "variable \"l\" {\n  type = list(string)\n\n  validation {\n    item_of = [\"x\"]\n  }\n}\n"},
			expected: "not one of",
		},
		{
			name:  "hook",
			stack: "module \"db\" {\n  source = \"./modules/db\"\n}\n",
			module: map[string]string{
				variablesFile:     "variable \"on\" {\n  sensitive = true\n  default   = \"test\"\n}\n",
				"check.norca.hcl": "job \"check\" {\n  hook {\n    on = var.on\n  }\n}\n",
			},
			expected: "A sensitive value can't be used in a hook",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			fsys := sensitiveStack(tt.stack, tt.variables, tt.onceFile)

			if tt.module != nil {
				delete(fsys, "s/modules/db/db.var.hcl")

				for name, src := range tt.module {
					fsys["s/modules/db/"+name] = &fstest.MapFile{Data: []byte(src)}
				}
			}

			noPanic(t, func() {
				e := stackEngine(t, newFakeCluster())

				s, diags := e.LoadStack(t.Context(), fsys, "s")
				if diags.HasErrors() {
					t.Fatal(diags)
				}

				if _, diags := e.PlanStack(t.Context(), s, nil); !strings.Contains(diags.Error(), tt.expected) {
					t.Errorf("diagnostics = %q, want them to contain %q", diags.Error(), tt.expected)
				}
			})
		})
	}
}

// A validation is bounded in time as a plan is (Limits.Duration): the host
// that validates the stack of someone else must not wait on it for ever.
func TestValidateStack_Duration(t *testing.T) {
	t.Parallel()

	e := shortEngine(t, rigger.WithJobDecoder(slowJobs{}))

	// The decoder of the jobs takes longer than the bound for each of the two.
	files := stackFiles("rigger {\n  name      = \"shop\"\n  region    = \"eu\"\n  namespace = \"apps\"\n}\n\nmodule \"slow\" {\n  source = \"./modules/slow\"\n}\n")
	files["s/modules/slow/metadata.hcl"] = &fstest.MapFile{Data: []byte("module {\n  name    = \"slow\"\n  version = \"0.1.0\"\n}\n")}
	files["s/modules/slow/a.norca.hcl"] = &fstest.MapFile{Data: []byte("job \"a\" {\n}\n")}
	files["s/modules/slow/b.norca.hcl"] = &fstest.MapFile{Data: []byte("job \"b\" {\n}\n")}

	s, diags := e.LoadStack(t.Context(), files, "s")
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	diags = e.ValidateStack(t.Context(), s, nil)
	if !strings.Contains(diags.Error(), "Evaluation stopped") {
		t.Errorf("diagnostics = %q, want the evaluation stopped", diags.Error())
	}
}

// appRelease is the release app of twoReleases, and the name of its module.
const appRelease = "app"

// disableApp is twoReleases with the release app disabled.
func disableApp(stack string) string {
	return strings.Replace(stack, "source = \"./modules/app\"", "source = \"./modules/app\"\n  enabled = false", 1)
}

// planWarnings plans the stack and returns the plan and the texts of its
// warnings.
func planWarnings(t *testing.T, e *rigger.Engine, fsys fstest.MapFS) (*rigger.StackPlan, []string) {
	t.Helper()

	s, diags := e.LoadStack(t.Context(), fsys, "s")
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	plan, diags := e.PlanStack(t.Context(), s, nil)
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	var warnings []string

	for _, d := range diags {
		if d.Severity == hcl.DiagWarning {
			warnings = append(warnings, d.Summary+": "+d.Detail)
		}
	}

	return plan, warnings
}

// A release that is installed and then disabled stays installed (decided by
// the maintainer, 2026-11-24): it is in the plan once, as disabled with the
// revision that stays, an apply with prune does not remove it, and the plan
// has no changes.
func TestStack_DisabledStaysInstalled(t *testing.T) {
	t.Parallel()

	f := newFakeCluster()
	e := stackEngine(t, f)

	if _, diags := e.ApplyStack(t.Context(), planOf(t, e, stackFiles(twoReleases), nil), rigger.ApplyOptions{}); diags.HasErrors() {
		t.Fatal(diags)
	}

	plan, warnings := planWarnings(t, e, stackFiles(disableApp(twoReleases)))

	if got := actions(plan); got != "app:disabled db:unchanged" && got != "db:unchanged app:disabled" {
		t.Fatalf("plan = %s, want app disabled once and db unchanged", got)
	}

	if plan.HasChanges(false) {
		t.Errorf("the plan has changes: %s", actions(plan))
	}

	for _, r := range plan.Releases {
		if r.Release.Name == appRelease && (r.Revision != 1 || r.Module.Name != appRelease) {
			t.Errorf("the disabled release = revision %d of %q, want the installed revision 1 of app", r.Revision, r.Module.Name)
		}
	}

	if len(warnings) != 0 {
		t.Errorf("warnings = %q, want none: the module is the one installed", warnings)
	}

	if _, diags := e.ApplyStack(t.Context(), plan, rigger.ApplyOptions{Prune: true}); diags.HasErrors() {
		t.Fatal(diags)
	}

	if len(f.removed) != 0 || len(f.releases) != 2 {
		t.Errorf("removed = %v, releases = %d; want nothing removed", f.removed, len(f.releases))
	}
}

// A disabled release that is installed is not updated: the plan warns when
// the stack has another version of its module than the one installed.
func TestStack_DisabledInstalledWarnsOfNewVersion(t *testing.T) {
	t.Parallel()

	f := newFakeCluster()
	e := stackEngine(t, f)

	if _, diags := e.ApplyStack(t.Context(), planOf(t, e, stackFiles(twoReleases), nil), rigger.ApplyOptions{}); diags.HasErrors() {
		t.Fatal(diags)
	}

	files := stackFiles(disableApp(twoReleases))
	files["s/modules/app/metadata.hcl"] = &fstest.MapFile{Data: []byte("module {\n  name    = \"app\"\n  version = \"1.1.0\"\n}\n")}

	plan, warnings := planWarnings(t, e, files)

	if got := strings.Join(warnings, "\n"); len(warnings) != 1 ||
		!strings.Contains(got, appRelease) || !strings.Contains(got, "1.0.0") || !strings.Contains(got, "1.1.0") || !strings.Contains(got, "revision 1") {
		t.Errorf("warnings = %q, want one that names app, the installed 1.0.0 at revision 1 and the 1.1.0 of the stack", warnings)
	}

	if plan.HasChanges(false) {
		t.Errorf("the plan has changes: %s", actions(plan))
	}
}

// A disabled release that was never installed is only disabled: no revision,
// no warning.
func TestStack_DisabledNotInstalled(t *testing.T) {
	t.Parallel()

	e := stackEngine(t, newFakeCluster())

	plan, warnings := planWarnings(t, e, stackFiles(disableApp(twoReleases)))

	for _, r := range plan.Releases {
		if r.Release.Name == appRelease && (r.Action != rigger.ActionDisabled || r.Revision != 0) {
			t.Errorf("app = %s at revision %d, want disabled and no revision", r.Action, r.Revision)
		}
	}

	if len(warnings) != 0 {
		t.Errorf("warnings = %q, want none", warnings)
	}
}

// countingSecrets is the secret store of the stack tests that counts the
// writes of each secret.
type countingSecrets struct {
	*fakeCluster

	writes map[string]int
}

func (c *countingSecrets) Ensure(ctx context.Context, s host.Secret) (bool, error) {
	written, err := c.fakeCluster.Ensure(ctx, s)
	if written {
		c.writes[s.Path]++
	}

	return written, err
}

// A secret with overwrite = true whose items are those of the store is
// kept: the plan after an apply has nothing to do, and an apply does not
// write a new version of it (review 2026-11-28 R18). Other items are an
// overwrite.
func TestStack_OverwriteSecretKeptWhenEqual(t *testing.T) {
	t.Parallel()

	f := newFakeCluster()
	c := &countingSecrets{fakeCluster: f, writes: map[string]int{}}

	e, err := rigger.New(rigger.WithReleases(f), rigger.WithSecrets(c), rigger.WithLogger(slog.New(slog.DiscardHandler)))
	if err != nil {
		t.Fatal(err)
	}

	files := stackFiles(twoReleases)
	files["s/secrets.hcl"] = &fstest.MapFile{Data: []byte(
		"secret \"apps/db\" {\n  items     = { password = \"!generate:db\", size = var.size }\n  overwrite = true\n}\n")}

	if _, diags := e.ApplyStack(t.Context(), planOf(t, e, files, nil), rigger.ApplyOptions{}); diags.HasErrors() {
		t.Fatal(diags)
	}

	again := planOf(t, e, files, nil)
	if len(again.Secrets) != 1 || again.Secrets[0].Action != "keep" || again.HasChanges(false) {
		t.Errorf("plan after apply: secrets %+v, has changes %t; want the secret kept and nothing to do", again.Secrets, again.HasChanges(false))
	}

	if _, diags := e.ApplyStack(t.Context(), again, rigger.ApplyOptions{}); diags.HasErrors() {
		t.Fatal(diags)
	}

	if got := c.writes["apps/db"]; got != 1 {
		t.Errorf("the secret was written %d times, want once", got)
	}

	bigger := planOf(t, e, files, rigger.Values{sizeVariable: {Value: ctyNumber(3)}})
	if len(bigger.Secrets) != 1 || bigger.Secrets[0].Action != "overwrite" {
		t.Errorf("plan with another size: secrets %+v, want the secret overwritten", bigger.Secrets)
	}
}

// warnCluster is a cluster whose servers warn about every plan and apply,
// and with refuse would refuse the job of db.
type warnCluster struct {
	*fakeCluster

	refuse bool
}

func (c warnCluster) Plan(ctx context.Context, req host.ApplyRequest) (host.Plan, error) {
	plan, err := c.fakeCluster.Plan(ctx, req)
	plan.Warnings = []string{"plan of " + req.Release.Name}

	if c.refuse && req.Release.Name == "db" {
		plan.Changes[0].Error = "Permission denied"
	}

	return plan, err
}

func (c warnCluster) Apply(ctx context.Context, req host.ApplyRequest) (host.Revision, error) {
	rev, err := c.fakeCluster.Apply(ctx, req)
	rev.Warnings = []string{"apply of " + req.Release.Name}

	return rev, err
}

// warnEngine is an engine on a warnCluster of f.
func warnEngine(t *testing.T, f *fakeCluster, refuse bool) *rigger.Engine {
	t.Helper()

	c := warnCluster{fakeCluster: f, refuse: refuse}

	e, err := rigger.New(rigger.WithReleases(c), rigger.WithSecrets(c), rigger.WithLogger(slog.New(slog.DiscardHandler)))
	if err != nil {
		t.Fatal(err)
	}

	return e
}

// What the servers say of a release reaches the plan: their warnings, and
// that they would refuse a change, which makes the plan one that is
// refused. An apply of a refused plan writes nothing, in every host (review
// of fix/rigger-review-2026-12-01, item B4).
func TestStack_ServerRefusals(t *testing.T) {
	t.Parallel()

	f := newFakeCluster()
	e := warnEngine(t, f, true)

	plan := planOf(t, e, stackFiles(twoReleases), nil)

	for _, r := range plan.Releases {
		if want := "plan of " + r.Release.Name; len(r.Warnings) != 1 || r.Warnings[0] != want {
			t.Errorf("warnings of %s = %q, want %q", r.Release.Name, r.Warnings, want)
		}

		if refused := r.Release.Name == "db"; r.Refused() != refused {
			t.Errorf("%s refused = %v, want %v", r.Release.Name, r.Refused(), refused)
		}
	}

	if !plan.Refused() {
		t.Error("the plan is not refused, and the servers would refuse the job of db")
	}

	if _, diags := e.ApplyStack(t.Context(), plan, rigger.ApplyOptions{}); !strings.Contains(diags.Error(), rigger.ErrRefused.Error()) ||
		!strings.Contains(diags.Error(), "Permission denied") {
		t.Errorf("apply of a refused plan = %v, want it refused with the reason", diags)
	}

	if len(f.releases) != 0 || len(f.secrets) != 0 {
		t.Errorf("the apply of a refused plan wrote releases %v and secrets %d", f.releases, len(f.secrets))
	}
}

// What the servers say of the apply of a release reaches its outcome.
func TestStack_ServerWarnings(t *testing.T) {
	t.Parallel()

	e := warnEngine(t, newFakeCluster(), false)

	out, diags := e.ApplyStack(t.Context(), planOf(t, e, stackFiles(twoReleases), nil), rigger.ApplyOptions{})
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	for _, o := range out {
		if want := "apply of " + o.Release.Name; len(o.Warnings) != 1 || o.Warnings[0] != want {
			t.Errorf("warnings of the apply of %s = %q, want %q", o.Release.Name, o.Warnings, want)
		}
	}
}

// The values of a region, regions/<region>.vars.hcl, are files of the stack:
// its digest covers them, as it covers every file of the stack.
func TestStack_DigestCoversRegionValues(t *testing.T) {
	t.Parallel()

	const regionFile = "s/regions/us.vars.hcl"

	e := engine(t)

	digest := func(files fstest.MapFS) string {
		t.Helper()

		s, diags := e.LoadStack(t.Context(), files, "s")
		if diags.HasErrors() {
			t.Fatal(diags)
		}

		d, err := s.Digest()
		if err != nil {
			t.Fatal(err)
		}

		return d
	}

	files := stackFiles(twoReleases)
	files[regionFile] = &fstest.MapFile{Data: []byte("size = 2\n")}
	before := digest(files)

	files[regionFile] = &fstest.MapFile{Data: []byte("size = 3\n")}
	if after := digest(files); after == before {
		t.Errorf("the digest %s did not change with %s", before, regionFile)
	}
}

// RegionFiles lists regions/ of the stack but its hidden names; a stack
// without regions/ has none.
func TestStack_RegionFiles(t *testing.T) {
	t.Parallel()

	e := engine(t)

	files := stackFiles(twoReleases)

	s, diags := e.LoadStack(t.Context(), files, "s")
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	if got := s.RegionFiles(); len(got) != 0 {
		t.Errorf("RegionFiles() = %q, want none", got)
	}

	for _, name := range []string{"s/regions/us.vars.hcl", "s/regions/eu.vars.hcl", "s/regions/.keep"} {
		files[name] = &fstest.MapFile{Data: []byte("size = 2\n")}
	}

	s, diags = e.LoadStack(t.Context(), files, "s")
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	if got, want := s.RegionFiles(), []string{euFile, usFile}; !slices.Equal(got, want) {
		t.Errorf("RegionFiles() = %q, want %q", got, want)
	}
}

// regionStack is a stack with the release one, whose module outputs
// rigger.region as it evaluates it, and the outputs region (rigger.region of
// the stack) and release_region (that of the release). Its rigger block names
// the region named, none when it is empty.
func regionStack(named string) fstest.MapFS {
	region := ""
	if named != "" {
		region = fmt.Sprintf("  region    = %q\n", named)
	}

	return fstest.MapFS{
		stackPath: {Data: []byte("rigger {\n  name      = \"where\"\n" + region +
			"  namespace = \"apps\"\n}\n\nmodule \"one\" {\n  source = \"./modules/one\"\n}\n")},
		"s/outputs.hcl": {Data: []byte("output \"region\" {\n  value = rigger.region\n}\n\n" +
			"output \"release_region\" {\n  value = module.one.region\n}\n")},
		"s/modules/one/metadata.hcl": {Data: []byte("module {\n  name    = \"one\"\n  version = \"1.0.0\"\n}\n")},
		"s/modules/one/one.var.hcl":  {Data: []byte("variable \"one\" {\n  path = \"where/one\"\n\n  items {\n    region = rigger.region\n  }\n}\n")},
		"s/modules/one/outputs.hcl":  {Data: []byte("output \"region\" {\n  value = rigger.region\n}\n")},
	}
}

// regionEngine is an engine over a fake cluster, of the given region
// (WithRegion; none when it is empty), that evaluates in a child when child
// is set, in this process otherwise.
func regionEngine(t *testing.T, region string, child bool) *rigger.Engine {
	t.Helper()

	return regionalEngine(t, newFakeCluster(), region, child)
}

// regionalEngine is regionEngine over the fake cluster f.
func regionalEngine(t *testing.T, f *fakeCluster, region string, child bool) *rigger.Engine {
	t.Helper()

	var opts []rigger.Option
	if region != "" {
		opts = append(opts, rigger.WithRegion(region))
	}

	if child {
		return childEngine(t, f, nil, opts...)
	}

	e, err := rigger.New(append([]rigger.Option{
		rigger.WithReleases(f), rigger.WithSecrets(f), rigger.WithLogger(slog.New(slog.DiscardHandler)),
	}, opts...)...)
	if err != nil {
		t.Fatal(err)
	}

	return e
}

// regionStackFiles loads regionStack(named) with e from its archive, as a
// client sends the files of a stack to a server.
func regionStackFiles(t *testing.T, e *rigger.Engine, named string) *rigger.Stack {
	t.Helper()

	loaded, diags := e.LoadStack(t.Context(), regionStack(named), "s")
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	archive, err := loaded.Archive()
	if err != nil {
		t.Fatal(err)
	}

	s, diags := e.LoadStackFiles(t.Context(), archive)
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	return s
}

// A stack whose rigger block names no region is of the region of the engine
// (WithRegion), global without one: its Region, the region of its plan and
// rigger.region of the stack and of its releases, in this process and in a
// child of the evaluations alike. A region the stack names stays its own;
// NamedRegion tells it from the engine's.
func TestStack_RegionOfTheEngine(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		engine string // the region of WithRegion; empty for none
		named  string // the region of the rigger block; empty for none
		want   string
	}{
		{name: "none named takes the engine's", engine: "eu", want: "eu"},
		{name: "a named one stays", engine: "eu", named: "us", want: "us"},
		{name: "none anywhere is global", want: "global"},
	}

	for _, tt := range tests {
		for _, child := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/child=%t", tt.name, child), func(t *testing.T) {
				t.Parallel()

				e := regionEngine(t, tt.engine, child)
				s := regionStackFiles(t, e, tt.named)

				if s.Region() != tt.want || s.NamedRegion() != tt.named {
					t.Errorf("Region() = %q, NamedRegion() = %q, want %q and %q", s.Region(), s.NamedRegion(), tt.want, tt.named)
				}

				plan, diags := e.PlanStack(t.Context(), s, nil)
				if diags.HasErrors() {
					t.Fatal(diags)
				}

				if plan.Region != tt.want {
					t.Errorf("plan.Region = %q, want %q", plan.Region, tt.want)
				}

				want := fmt.Sprintf("[region=%q release_region=%q]", tt.want, tt.want)

				got := make([]string, 0, len(plan.Outputs))
				for _, o := range plan.Outputs {
					got = append(got, o.Name+"="+string(o.Value))
				}

				if g := "[" + strings.Join(got, " ") + "]"; g != want {
					t.Errorf("outputs = %s, want %s", g, want)
				}
			})
		}
	}
}

// The files of regions/ of the tests, and the values of a region file.
const (
	euFile        = "regions/eu.vars.hcl"
	usFile        = "regions/us.vars.hcl"
	globalFile    = "regions/global.vars.hcl"
	threeReplicas = "replicas = 3\n"
)

// regionalStack is a stack in apps: the variables replicas (a number, 1 by
// default) and tier ("basic"), the release web, whose module has the
// variables replicas and size ("s"), and the outputs replicas and size of
// the release and tier of the stack. Its rigger block names the region
// named, none when it is empty. files are more files of the stack
// directory by their path in it, over these.
func regionalStack(named string, files map[string]string) fstest.MapFS {
	region := ""
	if named != "" {
		region = fmt.Sprintf("  region    = %q\n", named)
	}

	fsys := fstest.MapFS{
		stackPath: {Data: []byte("rigger {\n  name      = \"regional\"\n" + region + "  namespace = \"apps\"\n}\n\n" +
			"module \"web\" {\n  source = \"./modules/web\"\n  values = { replicas = var.replicas }\n}\n")},
		"s/variables.hcl": {Data: []byte("variable \"replicas\" {\n  type    = number\n  default = 1\n}\n\n" +
			"variable \"tier\" {\n  default = \"basic\"\n}\n")},
		"s/outputs.hcl": {Data: []byte("output \"replicas\" {\n  value = module.web.replicas\n}\n\n" +
			"output \"size\" {\n  value = module.web.size\n}\n\noutput \"tier\" {\n  value = var.tier\n}\n")},
		"s/modules/web/metadata.hcl":  {Data: []byte("module {\n  name    = \"web\"\n  version = \"1.0.0\"\n}\n")},
		"s/modules/web/variables.hcl": {Data: []byte("variable \"replicas\" {\n  type = number\n}\n\nvariable \"size\" {\n  type    = string\n  default = \"s\"\n}\n")},
		"s/modules/web/web.var.hcl": {Data: []byte("variable \"web\" {\n  path = \"apps/web\"\n\n  items {\n" +
			"    replicas = var.replicas\n    size     = var.size\n  }\n}\n")},
		"s/modules/web/outputs.hcl": {Data: []byte("output \"replicas\" {\n  value = var.replicas\n}\n\noutput \"size\" {\n  value = var.size\n}\n")},
	}

	for name, data := range files {
		fsys["s/"+name] = &fstest.MapFile{Data: []byte(data)}
	}

	return fsys
}

// outputValues are the outputs of a plan as name=value, the value as JSON,
// sorted by name.
func outputValues(plan *rigger.StackPlan) string {
	out := make([]string, 0, len(plan.Outputs))
	for _, o := range plan.Outputs {
		out = append(out, o.Name+"="+string(o.Value))
	}

	slices.Sort(out)

	return strings.Join(out, " ")
}

// webRef is the release web of regionalStack.
var webRef = host.ReleaseRef{Namespace: testNamespace, Name: webName}

// A stack whose rigger block names no region, planned by an engine of eu,
// takes the values of regions/eu.vars.hcl over the defaults of its
// variables, and no other file of regions/: the plan names the file, the
// release records the value given, and a plan after the apply changes
// nothing. In this process and in a child of the evaluations alike.
func TestStack_RegionValuesApplied(t *testing.T) {
	t.Parallel()

	for _, child := range []bool{false, true} {
		t.Run(fmt.Sprintf("child=%t", child), func(t *testing.T) {
			t.Parallel()

			f := newFakeCluster()
			e := regionalEngine(t, f, "eu", child)
			files := regionalStack("", map[string]string{euFile: threeReplicas, usFile: "replicas = 7\n"})

			plan := planOf(t, e, files, nil)
			if plan.Region != "eu" || plan.RegionFile != euFile {
				t.Errorf("plan region %q, region file %q, want eu and regions/eu.vars.hcl", plan.Region, plan.RegionFile)
			}

			if got, want := outputValues(plan), `replicas=3 size="s" tier="basic"`; got != want {
				t.Errorf("outputs = %s, want %s", got, want)
			}

			if _, diags := e.ApplyStack(t.Context(), plan, rigger.ApplyOptions{}); diags.HasErrors() {
				t.Fatal(diags)
			}

			web := f.releases[webRef]
			if len(web) != 1 {
				t.Fatalf("revisions of web = %d, want 1", len(web))
			}

			if data, err := json.Marshal(web[0].Values); err != nil || string(data) != `{"replicas":3}` {
				t.Errorf("values of the revision of web = %s, %v, want {\"replicas\":3}", data, err)
			}

			if again := planOf(t, e, files, nil); actions(again) != "web:unchanged" {
				t.Errorf("plan after the apply = %s, want web:unchanged", actions(again))
			}
		})
	}
}

// The values of the run go over those of the file of the region, a
// variable at a time: replicas given 5 is 5, though regions/eu.vars.hcl
// gives it 3, and tier, which the run does not give, keeps the value of the
// file.
func TestStack_RegionValuesPrecedence(t *testing.T) {
	t.Parallel()

	e := regionalEngine(t, newFakeCluster(), "eu", false)
	files := regionalStack("", map[string]string{euFile: "replicas = 3\ntier     = \"gold\"\n"})

	plan := planOf(t, e, files, rigger.Values{"replicas": {Value: ctyNumber(5)}})
	if got, want := outputValues(plan), `replicas=5 size="s" tier="gold"`; got != want {
		t.Errorf("outputs = %s, want %s", got, want)
	}
}

// A stack without a file of its region takes the defaults of its
// variables, and its plan names no file.
func TestStack_RegionFileMissing(t *testing.T) {
	t.Parallel()

	e := regionalEngine(t, newFakeCluster(), "eu", false)

	plan := planOf(t, e, regionalStack("", map[string]string{usFile: "replicas = 7\n"}), nil)
	if plan.RegionFile != "" {
		t.Errorf("region file = %q, want none", plan.RegionFile)
	}

	if got, want := outputValues(plan), `replicas=1 size="s" tier="basic"`; got != want {
		t.Errorf("outputs = %s, want %s", got, want)
	}

	values, diags := mustLoad(t, e, regionalStack("", nil)).RegionValues("eu")
	if diags.HasErrors() || values != nil {
		t.Errorf("RegionValues(eu) = %v, %v, want none", values, diags)
	}
}

// A value of the file of the region for a variable the stack does not
// declare fails the plan, which names the file and the variable.
func TestStack_RegionFileUndeclared(t *testing.T) {
	t.Parallel()

	e := regionalEngine(t, newFakeCluster(), "eu", false)
	s := mustLoad(t, e, regionalStack("", map[string]string{euFile: "replicas = 3\ncolour   = \"red\"\n"}))

	_, diags := e.PlanStack(t.Context(), s, nil)
	for _, want := range []string{euFile, `"colour"`} {
		if !strings.Contains(diags.Error(), want) {
			t.Errorf("diagnostics = %q, want them to name %s", diags.Error(), want)
		}
	}
}

// regions/ holds a file <region>.vars.hcl for each region and nothing else:
// any other entry fails the load of the stack, which names it. A name that
// starts with a dot is left out, as the digest leaves it out.
func TestStack_RegionsDirBadEntry(t *testing.T) {
	t.Parallel()

	for _, entry := range []string{"regions/notes.md", "regions/eu.hcl", "regions/eu/extra.vars.hcl"} {
		t.Run(entry, func(t *testing.T) {
			t.Parallel()

			_, diags := engine(t).LoadStack(t.Context(), regionalStack("", map[string]string{entry: threeReplicas}), "s")
			if !diags.HasErrors() || !strings.Contains(diags.Error(), strings.TrimSuffix(entry, "/extra.vars.hcl")) {
				t.Errorf("diagnostics = %q, want an error that names %s", diags.Error(), entry)
			}
		})
	}

	s := mustLoad(t, engine(t), regionalStack("", map[string]string{"regions/.keep": "", euFile: threeReplicas}))
	if got, want := s.RegionFiles(), []string{euFile}; !slices.Equal(got, want) {
		t.Errorf("RegionFiles() = %q, want %q", got, want)
	}
}

// A file of regions/ may be named after every region name Norca accepts,
// a dot or a space included: the plan of the stack in such a region takes
// its file.
func TestStack_RegionNamesOfNorca(t *testing.T) {
	t.Parallel()

	files := map[string]string{euFile: threeReplicas}
	regions := []string{"e.u", "eu west", "EU_1-a"}

	for _, region := range regions {
		files["regions/"+region+".vars.hcl"] = threeReplicas
	}

	for _, region := range regions {
		t.Run(region, func(t *testing.T) {
			t.Parallel()

			e := regionalEngine(t, newFakeCluster(), region, false)
			s := mustLoad(t, e, regionalStack("", files))

			if !slices.Contains(s.RegionFiles(), "regions/"+region+".vars.hcl") {
				t.Errorf("RegionFiles() = %q, want the file of %s", s.RegionFiles(), region)
			}

			plan, diags := e.PlanStack(t.Context(), s, nil)
			if diags.HasErrors() {
				t.Fatal(diags)
			}

			if want := "regions/" + region + ".vars.hcl"; plan.RegionFile != want {
				t.Errorf("region file in %s = %q, want %q", region, plan.RegionFile, want)
			}
		})
	}
}

// The file of a region is the one named exactly as the region: on a file
// system that ignores case too, regions/EU.vars.hcl is the file of EU, and
// a stack in eu takes no values from it.
func TestStack_RegionExactName(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	for name, f := range regionalStack("", map[string]string{"regions/EU.vars.hcl": threeReplicas}) {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(p, f.Data, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	for region, want := range map[string]string{"eu": "", "EU": "regions/EU.vars.hcl"} {
		t.Run(region, func(t *testing.T) {
			t.Parallel()

			e := regionalEngine(t, newFakeCluster(), region, false)

			s, diags := e.LoadStack(t.Context(), os.DirFS(dir), "s")
			if diags.HasErrors() {
				t.Fatal(diags)
			}

			plan, diags := e.PlanStack(t.Context(), s, nil)
			if diags.HasErrors() {
				t.Fatal(diags)
			}

			if plan.RegionFile != want {
				t.Errorf("region file in %s = %q, want %q", region, plan.RegionFile, want)
			}
		})
	}
}

// The file of a stack in global, regions/global.vars.hcl, is the file of a
// stack that names no region planned by an engine of no region, as the
// command line plans one without --region; a stack that names its region
// takes the file of that region, whatever the region of the engine.
func TestStack_RegionGlobal(t *testing.T) {
	t.Parallel()

	files := map[string]string{
		globalFile: "replicas = 2\n", euFile: threeReplicas, usFile: "replicas = 4\n",
	}

	tests := []struct {
		name, engine, named string
		wantFile, wantOut   string
	}{
		{name: "no region anywhere", wantFile: globalFile, wantOut: "replicas=2"},
		{name: "the stack names eu", named: "eu", wantFile: euFile, wantOut: "replicas=3"},
		{name: "the stack names eu on an engine of us", engine: "us", named: "eu", wantFile: euFile, wantOut: "replicas=3"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			plan := planOf(t, regionalEngine(t, newFakeCluster(), tt.engine, false), regionalStack(tt.named, files), nil)
			if plan.RegionFile != tt.wantFile || !strings.HasPrefix(outputValues(plan), tt.wantOut+" ") {
				t.Errorf("region file %q, outputs %s, want %q and %s", plan.RegionFile, outputValues(plan), tt.wantFile, tt.wantOut)
			}
		})
	}
}

// ValidateStack evaluates the stack in its region and with the file of
// each other region, each as its own value set: a value of no variable, or
// of the wrong type, in the file of any region fails it, and the error
// names the file.
func TestValidateStack_RegionFiles(t *testing.T) {
	t.Parallel()

	const manyReplicas = "replicas = \"many\"\n"

	// Values given to the validation, as of a value file or a -var: they go
	// over the file of each region, which is still checked on its own.
	given := rigger.Values{"replicas": {Value: cty.NumberIntVal(5)}}

	tests := []struct {
		name     string
		files    map[string]string
		values   rigger.Values
		expected []string // empty for a stack that validates
	}{
		{name: "files that fit", files: map[string]string{euFile: threeReplicas, usFile: "tier = \"gold\"\n"}},
		{name: "files that fit, with values", files: map[string]string{euFile: threeReplicas, usFile: "tier = \"gold\"\n"}, values: given},
		{name: "no variable", files: map[string]string{euFile: threeReplicas, usFile: "colour = \"red\"\n"}, expected: []string{usFile, `"colour"`}},
		{name: "wrong type", files: map[string]string{usFile: manyReplicas}, expected: []string{usFile, "var.replicas"}},
		{name: "wrong type under a value given", files: map[string]string{usFile: manyReplicas}, values: given, expected: []string{usFile, "var.replicas"}},
		{name: "no variable, with values", files: map[string]string{usFile: "shade = \"dark\"\n"}, values: given, expected: []string{usFile, `"shade"`}},
		{
			name: "every region file", files: map[string]string{euFile: manyReplicas, usFile: manyReplicas}, values: given,
			expected: []string{euFile, usFile},
		},
		{name: "of the region of the stack", files: map[string]string{globalFile: manyReplicas}, expected: []string{globalFile}},
		{name: "of the region of the stack, under a value given", files: map[string]string{globalFile: manyReplicas}, values: given, expected: []string{globalFile}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			e := engine(t)

			diags := e.ValidateStack(t.Context(), mustLoad(t, e, regionalStack("", tt.files)), tt.values)
			if len(tt.expected) == 0 {
				if diags.HasErrors() {
					t.Errorf("ValidateStack = %v, want it valid", diags)
				}

				return
			}

			all := make([]string, 0, len(diags))
			for _, d := range diags {
				all = append(all, d.Error())
			}

			for _, want := range tt.expected {
				if !strings.Contains(strings.Join(all, "\n"), want) {
					t.Errorf("ValidateStack = %q, want an error that names %s", all, want)
				}
			}
		})
	}
}

// mustLoad loads the stack s of files with e.
func mustLoad(t *testing.T, e *rigger.Engine, files fstest.MapFS) *rigger.Stack {
	t.Helper()

	s, diags := e.LoadStack(t.Context(), files, "s")
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	return s
}
