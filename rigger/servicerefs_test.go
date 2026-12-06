// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package rigger_test

import (
	"context"
	"encoding/json"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/hashicorp/hcl/v2"

	rigger "github.com/bacanoo-io/norca/rigger"
	"github.com/bacanoo-io/norca/rigger/host"
)

// The service checks of the plan (design service-lookups 7.3).

const (
	// svcName is the service the cache module exposes with service_ref().
	svcName = "cache-sentinel"
	// svcStack is a stack of a cache that exposes svcName and a web
	// application.
	svcStack = `rigger {
  name      = "shop"
  region    = "eu"
  namespace = "apps"
}

module "cache" {
  source = "./modules/cache"
}

module "web" {
  source = "./modules/web"
}
`
	refOutput    = "output \"sentinel\" {\n  value = service_ref(\"" + svcName + "\")\n}\n"
	sharedOutput = "output \"sentinel\" {\n  value = service_ref(\"" + svcName + "\", { shared = true })\n}\n"
	cacheJob     = "cache"
	oldCacheJob  = "old-cache"
	dc1          = "dc-1"
	dc2          = "dc-2"
	// noNative is the error of check 1 for the output of refOutput.
	noNative = `output "sentinel": service_ref("cache-sentinel") names no native service of this module's jobs in namespace "apps"`
)

// svcFiles is svcStack with the outputs of the cache module.
func svcFiles(outputs string) fstest.MapFS {
	return fstest.MapFS{
		stackPath:                         {Data: []byte(svcStack)},
		"s/modules/cache/metadata.hcl":    {Data: []byte("module {\n  name    = \"cache\"\n  version = \"1.0.0\"\n}\n")},
		"s/modules/cache/cache.norca.hcl": {Data: []byte("job \"cache\" {\n}\n")},
		"s/modules/cache/outputs.hcl":     {Data: []byte(outputs)},
		"s/modules/web/metadata.hcl":      {Data: []byte("module {\n  name    = \"web\"\n  version = \"1.0.0\"\n}\n")},
		"s/modules/web/web.norca.hcl":     {Data: []byte("job \"web\" {\n}\n")},
	}
}

// labelJobs decodes a job to the ID of its label.
type labelJobs struct{}

func (labelJobs) DecodeJob(_ context.Context, spec host.JobSpec) (host.Job, hcl.Diagnostics) {
	return host.Job{ID: spec.Block.Labels[0], Spec: json.RawMessage(`{}`)}, nil
}

// fakeServices is a host.ServiceInspector over fixed jobs and owners.
type fakeServices struct {
	// jobs are the services of the jobs by ID.
	jobs map[string]host.JobServices
	// owners are the owners of the names by "<namespace>/<name>".
	owners map[string][]host.ServiceOwner
	err    error
}

func (f fakeServices) JobServices(_ context.Context, job host.Job) (host.JobServices, error) {
	return f.jobs[job.ID], nil
}

func (f fakeServices) ServiceOwners(_ context.Context, namespace, name string) ([]host.ServiceOwner, error) {
	return f.owners[namespace+"/"+name], f.err
}

// native is a group of one native service of name.
func native(name string) []host.GroupServices {
	return []host.GroupServices{{Name: "g", Services: []host.ServiceDecl{{Name: name, Provider: "nomad"}}}}
}

// consumer is a job in dcs that looks svcName up, with the filter given.
func consumer(dcs []string, filter ...string) host.JobServices {
	return host.JobServices{
		Datacenters: dcs,
		Lookups:     []host.LookupDecl{{Task: "main", Service: svcName, Datacenters: filter}},
	}
}

// producer is a job in dcs that registers svcName natively.
func producer(dcs ...string) host.JobServices {
	return host.JobServices{Datacenters: dcs, Groups: native(svcName)}
}

func svcEngine(t *testing.T, f *fakeCluster, insp host.ServiceInspector) *rigger.Engine {
	t.Helper()

	opts := []rigger.Option{
		rigger.WithReleases(f), rigger.WithSecrets(f), rigger.WithLogger(slog.New(slog.DiscardHandler)),
		rigger.WithJobDecoder(labelJobs{}),
	}
	if insp != nil {
		opts = append(opts, rigger.WithServiceInspector(insp))
	}

	e, err := rigger.New(opts...)
	if err != nil {
		t.Fatal(err)
	}

	return e
}

// svcDiagLines are the severity and detail of each diagnostic, in order.
func svcDiagLines(diags hcl.Diagnostics) []string {
	out := make([]string, 0, len(diags))

	for _, d := range diags {
		sev := "error: "
		if d.Severity == hcl.DiagWarning {
			sev = "warning: "
		}

		out = append(out, sev+d.Detail)
	}

	return out
}

// svcCase is a case of TestPlanStack_ServiceRefChecks: the outputs of the
// cache module, the services of the jobs and the owners of svcName.
type svcCase struct {
	name     string
	outputs  string
	jobs     map[string]host.JobServices
	owners   []host.ServiceOwner
	noInsp   bool
	expected []string
}

func svcCases() []svcCase {
	appsCache := host.ReleaseRef{Namespace: testNamespace, Name: cacheJob}
	legacy := host.ReleaseRef{Namespace: testNamespace, Name: "legacy"}

	return []svcCase{
		{
			name:    "clean",
			outputs: refOutput,
			jobs:    map[string]host.JobServices{cacheJob: producer(dc1), webName: consumer([]string{dc1, dc2})},
			// The producing release itself is no collision.
			owners: []host.ServiceOwner{{JobID: cacheJob, Release: &appsCache}},
		},
		{
			name:     "no native service",
			outputs:  refOutput,
			jobs:     map[string]host.JobServices{cacheJob: {Datacenters: []string{dc1}, Groups: []host.GroupServices{{Name: "g", Services: []host.ServiceDecl{{Name: svcName, Provider: "consul"}}}}}},
			expected: []string{"error: " + noNative},
		},
		{
			name:     "service in another namespace",
			outputs:  refOutput,
			jobs:     map[string]host.JobServices{cacheJob: {Namespace: "other", Groups: native(svcName)}},
			expected: []string{"error: " + noNative},
		},
		{
			name:     "job of the release's namespace written out",
			outputs:  refOutput,
			jobs:     map[string]host.JobServices{cacheJob: {Namespace: testNamespace, Groups: native(svcName)}},
			expected: nil,
		},
		{
			name:    "another release of the stack",
			outputs: refOutput,
			jobs:    map[string]host.JobServices{cacheJob: producer(dc1), webName: producer(dc1)},
			expected: []string{
				`error: service "cache-sentinel" in namespace "apps" is also registered by release apps/web`,
			},
		},
		{
			name:    "another release in the cluster",
			outputs: refOutput,
			jobs:    map[string]host.JobServices{cacheJob: producer(dc1)},
			owners: []host.ServiceOwner{
				{JobID: cacheJob, Release: &appsCache},
				{JobID: oldCacheJob, Release: &legacy},
				{JobID: "old-cache-2", Release: &legacy},
			},
			expected: []string{
				`error: service "cache-sentinel" in namespace "apps" is also registered by release apps/legacy`,
			},
		},
		{
			name:    "a job of no release",
			outputs: refOutput,
			jobs:    map[string]host.JobServices{cacheJob: producer(dc1)},
			owners:  []host.ServiceOwner{{JobID: "adhoc"}},
			expected: []string{
				`warning: service "cache-sentinel" in namespace "apps" is also registered by job adhoc, which no release owns`,
			},
		},
		{
			name:    "a job of the stack not owned yet",
			outputs: refOutput,
			jobs:    map[string]host.JobServices{cacheJob: producer(dc1)},
			owners:  []host.ServiceOwner{{JobID: cacheJob}},
		},
		{
			name:    "shared",
			outputs: sharedOutput,
			jobs:    map[string]host.JobServices{cacheJob: producer(dc1), webName: producer(dc1)},
			owners:  []host.ServiceOwner{{JobID: oldCacheJob, Release: &legacy}, {JobID: "adhoc"}},
		},
		{
			name:    "datacenters apart",
			outputs: refOutput,
			jobs:    map[string]host.JobServices{cacheJob: producer(dc1, "dc-3"), webName: consumer([]string{dc2})},
			expected: []string{
				`warning: job web runs in dc-2; service "cache-sentinel" runs in dc-1, dc-3`,
			},
		},
		{
			name:    "the filter misses the producer",
			outputs: refOutput,
			jobs:    map[string]host.JobServices{cacheJob: producer(dc1, "dc-3"), webName: consumer([]string{dc1}, dc2)},
			expected: []string{
				`warning: job web: the datacenters filter dc-2 of service "cache-sentinel" matches none of its datacenters dc-1, dc-3`,
			},
		},
		{
			// A consumer may look across datacenters on purpose.
			name:    "the filter meets the producer, the consumer elsewhere",
			outputs: refOutput,
			jobs:    map[string]host.JobServices{cacheJob: producer(dc1), webName: consumer([]string{dc2}, dc1)},
		},
		{
			name:    "a pattern in the filter is not compared",
			outputs: refOutput,
			jobs:    map[string]host.JobServices{cacheJob: producer(dc1), webName: consumer([]string{dc1}, "dc-[23]")},
		},
		{
			name:    "a pattern is not compared",
			outputs: refOutput,
			jobs:    map[string]host.JobServices{cacheJob: producer(dc1), webName: consumer([]string{"dc-[23]"})},
		},
		{
			name:    "a producer only in the catalog is not compared",
			outputs: "",
			jobs: map[string]host.JobServices{webName: {
				Datacenters: []string{dc2},
				Lookups:     []host.LookupDecl{{Task: "main", Service: "elsewhere"}},
			}},
		},
		{
			name:    "no inspector",
			outputs: refOutput,
			noInsp:  true,
		},
	}
}

func TestPlanStack_ServiceRefChecks(t *testing.T) {
	t.Parallel()

	tests := svcCases()

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var insp host.ServiceInspector
			if !tt.noInsp {
				insp = fakeServices{jobs: tt.jobs, owners: map[string][]host.ServiceOwner{testNamespace + "/" + svcName: tt.owners}}
			}

			e := svcEngine(t, newFakeCluster(), insp)

			s, diags := e.LoadStack(t.Context(), svcFiles(tt.outputs), "s")
			if diags.HasErrors() {
				t.Fatal(diags)
			}

			_, diags = e.PlanStack(t.Context(), s, nil)
			if got := svcDiagLines(diags); !slices.Equal(got, tt.expected) {
				t.Errorf("plan diagnostics =\n%q\nwant\n%q", got, tt.expected)
			}
		})
	}
}

// An error of check 1 points at the output, and a plan with errors is none.
func TestPlanStack_ServiceRefErrorAtOutput(t *testing.T) {
	t.Parallel()

	e := svcEngine(t, newFakeCluster(), fakeServices{})

	s, diags := e.LoadStack(t.Context(), svcFiles(refOutput), "s")
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	plan, diags := e.PlanStack(t.Context(), s, nil)
	if plan != nil || !diags.HasErrors() {
		t.Fatalf("plan = %v, %v; want an error", plan, diags)
	}

	d := diags[0]
	if d.Subject == nil || d.Subject.Filename != "modules/cache/outputs.hcl" || d.Subject.Start.Line != 1 {
		t.Errorf("subject = %v, want the output block", d.Subject)
	}
}

// Diagnostics come in one order, whatever the order of the findings.
func TestPlanStack_ServiceRefOrder(t *testing.T) {
	t.Parallel()

	outputs := "output \"b\" {\n  value = service_ref(\"beta\")\n}\n\n" +
		"output \"a\" {\n  value = { x = service_ref(\"alpha\"), y = [service_ref(\"" + svcName + "\")] }\n}\n"
	insp := fakeServices{
		jobs: map[string]host.JobServices{cacheJob: producer(dc1), webName: consumer([]string{"dc-9"})},
		owners: map[string][]host.ServiceOwner{
			testNamespace + "/" + svcName: {{JobID: "zeta"}, {JobID: "adhoc"}},
		},
	}

	expected := []string{
		`error: output "a": service_ref("alpha") names no native service of this module's jobs in namespace "apps"`,
		`error: output "b": service_ref("beta") names no native service of this module's jobs in namespace "apps"`,
		`warning: service "cache-sentinel" in namespace "apps" is also registered by job adhoc, which no release owns`,
		`warning: service "cache-sentinel" in namespace "apps" is also registered by job zeta, which no release owns`,
		`warning: job web runs in dc-9; service "cache-sentinel" runs in dc-1`,
	}

	for range 3 {
		e := svcEngine(t, newFakeCluster(), insp)

		s, diags := e.LoadStack(t.Context(), svcFiles(outputs), "s")
		if diags.HasErrors() {
			t.Fatal(diags)
		}

		_, diags = e.PlanStack(t.Context(), s, nil)
		if got := svcDiagLines(diags); !slices.Equal(got, expected) {
			t.Fatalf("plan diagnostics =\n%q\nwant\n%q", got, expected)
		}
	}
}

// sentenceError is an error of a host whose text ends with a period, as
// some API errors do: the diagnostic must not double it.
type sentenceError struct{}

func (sentenceError) Error() string { return "catalog down." }

// A failure of the host is an error of the plan.
func TestPlanStack_ServiceRefHostError(t *testing.T) {
	t.Parallel()

	insp := fakeServices{jobs: map[string]host.JobServices{cacheJob: producer(dc1)}, err: sentenceError{}}
	e := svcEngine(t, newFakeCluster(), insp)

	s, diags := e.LoadStack(t.Context(), svcFiles(refOutput), "s")
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	if _, diags := e.PlanStack(t.Context(), s, nil); !diags.HasErrors() || !slices.ContainsFunc(diags, func(d *hcl.Diagnostic) bool {
		return d.Severity == hcl.DiagError && d.Summary == "Service references not checked" &&
			strings.HasSuffix(d.Detail, "catalog down.")
	}) {
		t.Errorf("plan = %v, want the host's error", diags)
	}
}

// An install alone checks its own references against its jobs and the
// cluster, and its lookups against its own services.
func TestPlanInstall_ServiceRefChecks(t *testing.T) {
	t.Parallel()

	files := fstest.MapFS{
		metadataFile:      {Data: []byte("module {\n  name    = \"cache\"\n  version = \"1.0.0\"\n}\n")},
		"cache.norca.hcl": {Data: []byte("job \"cache\" {\n}\n")},
		"web.norca.hcl":   {Data: []byte("job \"web\" {\n}\n")},
		"outputs.hcl":     {Data: []byte(refOutput)},
	}

	self := host.ReleaseRef{Namespace: testNamespace, Name: cacheJob}
	legacy := host.ReleaseRef{Namespace: testNamespace, Name: "legacy"}

	tests := []struct {
		name     string
		jobs     map[string]host.JobServices
		owners   []host.ServiceOwner
		expected []string
	}{
		{
			name:   "clean",
			jobs:   map[string]host.JobServices{cacheJob: producer(dc1), webName: consumer([]string{dc1})},
			owners: []host.ServiceOwner{{JobID: cacheJob, Release: &self}},
		},
		{
			name:     "no native service",
			jobs:     map[string]host.JobServices{webName: consumer([]string{dc1})},
			expected: []string{"error: " + noNative},
		},
		{
			name:   "another release in the cluster",
			jobs:   map[string]host.JobServices{cacheJob: producer(dc1)},
			owners: []host.ServiceOwner{{JobID: oldCacheJob, Release: &legacy}},
			expected: []string{
				`error: service "cache-sentinel" in namespace "apps" is also registered by release apps/legacy`,
			},
		},
		{
			name: "datacenters apart",
			jobs: map[string]host.JobServices{cacheJob: producer(dc1), webName: consumer([]string{dc2})},
			expected: []string{
				`warning: job web runs in dc-2; service "cache-sentinel" runs in dc-1`,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			insp := fakeServices{jobs: tt.jobs, owners: map[string][]host.ServiceOwner{testNamespace + "/" + svcName: tt.owners}}
			e := svcEngine(t, newFakeCluster(), insp)

			m, diags := e.LoadModule(t.Context(), files)
			if diags.HasErrors() {
				t.Fatal(diags)
			}

			in := rigger.Install{Release: cacheJob, Namespace: testNamespace, Region: "eu"}

			_, diags = e.PlanInstall(t.Context(), m, in, host.Settings{})
			if got := svcDiagLines(diags); !slices.Equal(got, tt.expected) {
				t.Errorf("plan diagnostics =\n%q\nwant\n%q", got, tt.expected)
			}
		})
	}
}

// A release the plan removes still registers the name after the apply,
// unless the apply prunes, and then only after the installs: a warning.
func TestPlanStack_ServiceRefRemovedRelease(t *testing.T) {
	t.Parallel()

	old := host.ReleaseRef{Namespace: testNamespace, Name: oldRelease}
	f := newFakeCluster()

	if _, err := f.Apply(t.Context(), host.ApplyRequest{Release: old, Owner: host.StackOwner(testNamespace, "shop")}); err != nil {
		t.Fatal(err)
	}

	insp := fakeServices{
		jobs:   map[string]host.JobServices{cacheJob: producer(dc1)},
		owners: map[string][]host.ServiceOwner{testNamespace + "/" + svcName: {{JobID: oldCacheJob, Release: &old}}},
	}
	e := svcEngine(t, f, insp)

	s, diags := e.LoadStack(t.Context(), svcFiles(refOutput), "s")
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	plan, diags := e.PlanStack(t.Context(), s, nil)

	expected := []string{
		`warning: service "cache-sentinel" in namespace "apps" is also registered by release apps/old, which only an apply with prune removes`,
	}
	if got := svcDiagLines(diags); !slices.Equal(got, expected) {
		t.Fatalf("plan diagnostics =\n%q\nwant\n%q", got, expected)
	}

	if !slices.ContainsFunc(plan.Releases, func(rp rigger.ReleasePlan) bool {
		return rp.Release == old && rp.Action == rigger.ActionRemove
	}) {
		t.Fatalf("plan = %+v, want %s removed", plan.Releases, oldRelease)
	}
}

// A module that passes on in an output a reference it was given is not
// checked for it: the module it came from is. One of its own still is.
func TestPlanStack_ServiceRefPassedOn(t *testing.T) {
	t.Parallel()

	const stack = `rigger {
  name      = "shop"
  region    = "eu"
  namespace = "apps"
}

module "cache" {
  source = "./modules/cache"
}

module "web" {
  source = "./modules/web"
  values = { redis = module.cache.sentinel }
}
`

	tests := []struct {
		name, outputs string
		expected      []string
	}{
		{name: "passed on", outputs: "output \"redis\" {\n  value = { inner = var.redis }\n}\n"},
		{
			name:     "its own",
			outputs:  "output \"redis\" {\n  value = service_ref(\"web-own\")\n}\n",
			expected: []string{`error: output "redis": service_ref("web-own") names no native service of this module's jobs in namespace "apps"`},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			files := svcFiles(refOutput)
			files[stackPath] = &fstest.MapFile{Data: []byte(stack)}
			files["s/modules/web/variables.hcl"] = &fstest.MapFile{Data: []byte("variable \"redis\" {\n  type = service_ref\n}\n")}
			files["s/modules/web/outputs.hcl"] = &fstest.MapFile{Data: []byte(tt.outputs)}

			// The cache's registration is in the cluster, of another
			// release: the web module would collide if it were checked.
			legacy := host.ReleaseRef{Namespace: testNamespace, Name: "legacy"}
			insp := fakeServices{
				jobs:   map[string]host.JobServices{cacheJob: producer(dc1)},
				owners: map[string][]host.ServiceOwner{testNamespace + "/" + svcName: {{JobID: oldCacheJob, Release: &legacy}}},
			}
			e := svcEngine(t, newFakeCluster(), insp)

			s, diags := e.LoadStack(t.Context(), files, "s")
			if diags.HasErrors() {
				t.Fatal(diags)
			}

			_, diags = e.PlanStack(t.Context(), s, nil)

			// The cache's own collision is reported once, for the cache.
			expected := append([]string{
				`error: service "cache-sentinel" in namespace "apps" is also registered by release apps/legacy`,
			}, tt.expected...)
			slices.Sort(expected)

			got := svcDiagLines(diags)
			slices.Sort(got)

			if !slices.Equal(got, expected) {
				t.Errorf("plan diagnostics =\n%q\nwant\n%q", got, expected)
			}

			for _, d := range diags {
				if strings.Contains(d.Detail, "legacy") && (d.Subject == nil || !strings.HasPrefix(d.Subject.Filename, "modules/cache/")) {
					t.Errorf("collision at %v, want the cache's output", d.Subject)
				}
			}
		})
	}
}
