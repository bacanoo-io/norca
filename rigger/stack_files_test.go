// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package rigger_test

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/fstest"

	"github.com/hashicorp/hcl/v2"

	"github.com/bacanoo-io/norca/rigger"
	"github.com/bacanoo-io/norca/rigger/host"
)

// namespaceJobs decodes a job to the ID of its label and the namespace it
// names, both in its spec too.
type namespaceJobs struct{}

func (namespaceJobs) DecodeJob(_ context.Context, spec host.JobSpec) (host.Job, hcl.Diagnostics) {
	content, _, diags := spec.Block.Body.PartialContent(&hcl.BodySchema{Attributes: []hcl.AttributeSchema{{Name: "namespace"}}})
	job := host.Job{ID: spec.Block.Labels[0]}

	if attr, ok := content.Attributes["namespace"]; ok {
		v, moreDiags := attr.Expr.Value(spec.EvalContext)
		if diags = append(diags, moreDiags...); moreDiags.HasErrors() {
			return host.Job{}, diags
		}

		job.Namespace = v.AsString()
	}

	data, err := json.Marshal(map[string]string{"id": job.ID, "namespace": job.Namespace})
	if err != nil {
		return host.Job{}, append(diags, &hcl.Diagnostic{Severity: hcl.DiagError, Summary: "Job not encoded", Detail: err.Error()})
	}

	job.Spec = data

	return job, diags
}

// plainEngines are an engine over f that evaluates in its own process and
// one that evaluates in a child, both with namespaceJobs.
func plainEngines(t *testing.T, f *fakeCluster) map[string]*rigger.Engine {
	t.Helper()

	here, err := rigger.New(
		rigger.WithReleases(f), rigger.WithSecrets(f), rigger.WithLogger(slog.New(slog.DiscardHandler)),
		rigger.WithJobDecoder(namespaceJobs{}),
	)
	if err != nil {
		t.Fatal(err)
	}

	serve := func(ctx context.Context, r io.Reader, w io.Writer) error {
		return rigger.ServeEvaluations(ctx, r, w, rigger.WithLogger(slog.New(slog.DiscardHandler)), rigger.WithJobDecoder(namespaceJobs{}))
	}

	child, err := rigger.New(
		rigger.WithReleases(f), rigger.WithSecrets(f), rigger.WithLogger(slog.New(slog.DiscardHandler)),
		rigger.WithJobDecoder(namespaceJobs{}), rigger.WithChildEvaluation(childStarter(&atomic.Int32{}, serve)),
	)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = child.Close() })

	return map[string]*rigger.Engine{"here": here, "child": child}
}

// plainStack is the stack shop of namespace apps with the plain files given
// by their names in the stack directory.
func plainStack(stack string, files map[string]string) fstest.MapFS {
	fsys := fstest.MapFS{stackPath: {Data: []byte(stack)}}
	for name, data := range files {
		fsys["s/"+name] = &fstest.MapFile{Data: []byte(data)}
	}

	return fsys
}

// shopStack is the rigger block of the stack shop of the tests of plain
// files.
const shopStack = "rigger {\n  name      = \"shop\"\n  region    = \"eu\"\n  namespace = \"apps\"\n}\n"

// The plain files of the tests.
const (
	readerFile   = "reader.acl.hcl"
	readerPolicy = "policy \"reader\" {\n  rules = \"namespace \\\"default\\\" { policy = \\\"read\\\" }\"\n}\n"
	workerFile   = "worker.norca.hcl"
	workerJob    = "job \"worker\" {\n}\n"
	plainRelease = "shop"
	plainInstall = "shop:install"
	emptyModule  = "module {\n  name    = \"m\"\n  version = \"1.0.0\"\n}\n"
	// moduleM is the metadata of the module m of a stack.
	moduleM = "modules/m/metadata.hcl"
	// fleetStack is the stack.hcl of the part fleet of a stack, fleetStackM
	// the same with the module m of the part.
	fleetStack = "parts/fleet/stack.hcl"
	// fleetModuleM is the metadata of the module m of the part fleet.
	fleetModuleM = "parts/fleet/modules/m/metadata.hcl"
	fleetStackM  = "rigger {\n  name = \"fleet\"\n}\n\nmodule \"m\" {\n  source = \"./modules/m\"\n}\n"
	fleetRigger  = "rigger {\n  name = \"fleet\"\n}\n"
)

// evaluations are the engines of plainEngines: in this process and in a
// child.
var evaluations = []string{"here", "child"}

// The plain files of a stack form the release named after the stack, with
// one resource each. A plan without one of them, applied with prune,
// removes its object and keeps the release; it travels through a child
// evaluation as a release of a module does.
func TestPlanStack_PlainRelease(t *testing.T) {
	t.Parallel()

	for _, name := range evaluations {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newFakeCluster()
			e := plainEngines(t, f)[name]

			both := plainStack(shopStack, map[string]string{readerFile: readerPolicy, workerFile: workerJob})

			plan := planOf(t, e, both, nil)
			if got := actions(plan); got != plainInstall {
				t.Fatalf("plan = %s, want %s", got, plainInstall)
			}

			if _, diags := e.ApplyStack(t.Context(), plan, rigger.ApplyOptions{}); diags.HasErrors() {
				t.Fatal(diags)
			}

			ref := host.ReleaseRef{Namespace: testNamespace, Name: plainRelease}
			if revs := f.releases[ref]; len(revs) != 1 || len(revs[0].Resources) != 2 || revs[0].Owner != "apps/shop" {
				t.Fatalf("releases = %+v, want shop with two resources, of the stack", f.releases)
			}

			onlyReader := plainStack(shopStack, map[string]string{readerFile: readerPolicy})

			plan = planOf(t, e, onlyReader, nil)
			if got := actions(plan); got != "shop:upgrade" {
				t.Fatalf("plan without the job = %s, want shop:upgrade", got)
			}

			if _, diags := e.ApplyStack(t.Context(), plan, rigger.ApplyOptions{Prune: true}); diags.HasErrors() {
				t.Fatal(diags)
			}

			revs := f.releases[ref]
			if len(f.removed) != 0 || len(revs) != 2 || len(revs[1].Resources) != 1 || revs[1].Resources[0].Name != "reader" {
				t.Errorf("after the prune: removed %v, revisions %+v; want the release with the policy alone", f.removed, revs)
			}
		})
	}
}

// A module, or a part, named like the release of plain files is refused:
// the two would be one release.
func TestPlanStack_PlainReleaseNameCollision(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		stack    string
		files    map[string]string
		expected string
	}{
		{
			name:     "a module named as the stack",
			stack:    shopStack + "\nmodule \"shop\" {\n  source = \"./modules/m\"\n}\n",
			files:    map[string]string{readerFile: readerPolicy, moduleM: emptyModule},
			expected: `module "shop": the plain files of the stack form the release "shop"; rename the module`,
		},
		{
			name: "a module named as a part",
			stack: shopStack + "\nmodule \"fleet\" {\n  source = \"./modules/m\"\n}\n" +
				"\npart \"fleet\" {\n  source = \"./parts/fleet\"\n}\n",
			files: map[string]string{
				moduleM: emptyModule, fleetStack: fleetRigger,
				"parts/fleet/" + readerFile: readerPolicy,
			},
			expected: `module "fleet": the plain files of the part form the release "fleet"; rename the module`,
		},
		{
			name:  "a part named as the stack",
			stack: shopStack + "\npart \"shop\" {\n  source = \"./parts/fleet\"\n}\n",
			files: map[string]string{
				readerFile: readerPolicy, fleetStack: fleetRigger,
			},
			expected: `part "shop": the plain files of the stack form the release "shop"; rename the part`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			e := plainEngines(t, newFakeCluster())["here"]

			s, diags := e.LoadStack(t.Context(), plainStack(tt.stack, tt.files), "s")
			if diags.HasErrors() {
				t.Fatal(diags)
			}

			_, diags = e.PlanStack(t.Context(), s, nil)
			if !strings.Contains(diags.Error(), tt.expected) {
				t.Errorf("PlanStack() = %q, want %q", diags.Error(), tt.expected)
			}
		})
	}
}

// The plain files of a part form the release named after the part, before
// the releases of its modules: a part's plain files form the release named
// after the part.
func TestPlanStack_PartPlainRelease(t *testing.T) {
	t.Parallel()

	stack := shopStack + "\npart \"fleet\" {\n  source = \"./parts/fleet\"\n}\n"
	files := map[string]string{
		fleetStack:                  fleetStackM,
		fleetModuleM:                emptyModule,
		"parts/fleet/" + readerFile: readerPolicy,
	}

	for name, e := range plainEngines(t, newFakeCluster()) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			plan := planOf(t, e, plainStack(stack, files), nil)
			if got := actions(plan); got != "fleet:install fleet-m:install" {
				t.Errorf("plan = %s, want the release fleet, then fleet-m", got)
			}
		})
	}
}

// A plain job that names its namespace is applied there; one that names
// none goes to the namespace of the stack. The release is in the namespace
// of the stack, as the release of a module is.
func TestPlanStack_PlainJobNamespace(t *testing.T) {
	t.Parallel()

	stack := strings.Replace(shopStack, `"apps"`, `"ops"`, 1)

	for _, name := range evaluations {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newFakeCluster()
			e := plainEngines(t, f)[name]

			plan := planOf(t, e, plainStack(stack, map[string]string{
				"api.norca.hcl": "job \"api\" {\n  namespace = \"apps\"\n}\n",
				workerFile:      workerJob,
			}), nil)

			if _, diags := e.ApplyStack(t.Context(), plan, rigger.ApplyOptions{}); diags.HasErrors() {
				t.Fatal(diags)
			}

			revs := f.releases[host.ReleaseRef{Namespace: "ops", Name: plainRelease}]
			if len(revs) != 1 {
				t.Fatalf("releases = %v, want shop in ops", slices.Collect(maps.Keys(f.releases)))
			}

			specs := map[string]string{}
			for _, r := range revs[0].Resources {
				specs[r.Name] = string(r.Spec)
			}

			if specs["api"] != `{"id":"api","namespace":"apps"}` || specs["worker"] != `{"id":"worker","namespace":""}` {
				t.Errorf("jobs = %v, want api in apps and worker in the namespace of the release", specs)
			}
		})
	}
}

// A module and a part may name the release of the plain files of the stack
// in depends_on: they come after it.
func TestPlanStack_PlainReleaseDependsOn(t *testing.T) {
	t.Parallel()

	stack := shopStack + "\nmodule \"m\" {\n  source     = \"./modules/m\"\n  depends_on = [module.shop]\n}\n" +
		"\npart \"fleet\" {\n  source     = \"./parts/fleet\"\n  depends_on = [module.shop]\n}\n"
	files := map[string]string{
		readerFile: readerPolicy, moduleM: emptyModule,
		fleetStack:   fleetStackM,
		fleetModuleM: emptyModule,
	}

	plan := planOf(t, plainEngines(t, newFakeCluster())["here"], plainStack(stack, files), nil)
	if got := actions(plan); got != "shop:install m:install fleet-m:install" {
		t.Fatalf("plan = %s, want shop first", got)
	}

	for _, rp := range plan.Releases[1:] {
		if !slices.Equal(rp.DependsOn, []string{plainRelease}) {
			t.Errorf("%s depends on %v, want shop", rp.Release.Name, rp.DependsOn)
		}
	}
}

// The digest of the release of the plain files is of the plain files and of
// files/, which they read with file(): a change of a module of the stack
// leaves the release unchanged, one of a file it reads upgrades it.
func TestPlanStack_PlainReleaseDigest(t *testing.T) {
	t.Parallel()

	stack := shopStack + "\nmodule \"m\" {\n  source = \"./modules/m\"\n}\n"
	files := func(version, rules string) map[string]string {
		return map[string]string{
			readerFile:           "policy \"reader\" {\n  rules = file(\"files/reader.rules\")\n}\n",
			"files/reader.rules": rules,
			moduleM:              strings.Replace(emptyModule, "1.0.0", version, 1),
		}
	}

	f := newFakeCluster()
	e := plainEngines(t, f)["here"]

	plan := planOf(t, e, plainStack(stack, files("1.0.0", "namespace \"default\" { policy = \"read\" }")), nil)
	if _, diags := e.ApplyStack(t.Context(), plan, rigger.ApplyOptions{}); diags.HasErrors() {
		t.Fatal(diags)
	}

	if got := actions(planOf(t, e, plainStack(stack, files("1.0.1", "namespace \"default\" { policy = \"read\" }")), nil)); got != "shop:unchanged m:upgrade" {
		t.Errorf("plan with another module = %s, want shop unchanged", got)
	}

	if got := actions(planOf(t, e, plainStack(stack, files("1.0.0", "namespace \"default\" { policy = \"write\" }")), nil)); got != "shop:upgrade m:unchanged" {
		t.Errorf("plan with other rules = %s, want shop upgraded", got)
	}
}
