// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package rigger_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/hashicorp/hcl/v2"
	"github.com/zclconf/go-cty/cty"

	"github.com/bacanoo-io/norca/rigger"
	"github.com/bacanoo-io/norca/rigger/host"
	"github.com/bacanoo-io/norca/rigger/internal/eval"
	"github.com/bacanoo-io/norca/rigger/resource"
)

// pipeProcess is a child of the evaluations in this process: a goroutine
// that serves them over two pipes.
type pipeProcess struct {
	*io.PipeReader // its answers
	in             *io.PipeWriter
	done           chan error
}

func (p *pipeProcess) Write(b []byte) (int, error) { return p.in.Write(b) }

func (p *pipeProcess) Close() error {
	_ = p.in.Close()

	return p.PipeReader.Close()
}

func (p *pipeProcess) Wait() error { return <-p.done }

// childStarter starts children that serve the evaluations with serve, and
// counts them.
func childStarter(started *atomic.Int32, serve func(ctx context.Context, r io.Reader, w io.Writer) error) rigger.ProcessStarter {
	return func(ctx context.Context) (rigger.EvaluationProcess, error) {
		started.Add(1)

		reqR, reqW := io.Pipe()
		respR, respW := io.Pipe()
		p := &pipeProcess{PipeReader: respR, in: reqW, done: make(chan error, 1)}

		go func() {
			err := serve(context.WithoutCancel(ctx), reqR, respW)
			_ = respW.CloseWithError(err)
			_ = reqR.Close()

			p.done <- err
		}()

		return p, nil
	}
}

// serveEvaluations is the child of the tests: ServeEvaluations with an
// engine of the defaults.
func serveEvaluations(ctx context.Context, r io.Reader, w io.Writer) error {
	return rigger.ServeEvaluations(ctx, r, w, rigger.WithLogger(slog.New(slog.DiscardHandler)))
}

// childEngine is an engine over f that evaluates its plans in a child.
func childEngine(t *testing.T, f *fakeCluster, started *atomic.Int32, opts ...rigger.Option) *rigger.Engine {
	t.Helper()

	if started == nil {
		started = &atomic.Int32{}
	}

	e, err := rigger.New(append([]rigger.Option{
		rigger.WithReleases(f), rigger.WithSecrets(f), rigger.WithLogger(slog.New(slog.DiscardHandler)),
		rigger.WithChildEvaluation(childStarter(started, serveEvaluations)),
	}, opts...)...)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = e.Close() })

	return e
}

// A stack planned and applied with its evaluation in a child is the stack
// of an engine that evaluates in its own process: after the apply, a plan
// of that engine changes nothing, generated values and digests included.
// One child serves all the plans of the engine.
func TestChildEvaluation_StackPlanApply(t *testing.T) {
	t.Parallel()

	f := newFakeCluster()
	started := &atomic.Int32{}
	e := childEngine(t, f, started)
	fsys := stackFiles(twoReleases)

	plan := planOf(t, e, fsys, nil)
	if got := actions(plan); got != bothInstalled {
		t.Fatalf("plan = %s, want db then app installed", got)
	}

	if strings.Join(plan.Generate, ",") != "db" || plan.Secrets[0].Action != "create" {
		t.Errorf("plan generates %v, secrets %+v", plan.Generate, plan.Secrets)
	}

	if _, diags := e.ApplyStack(t.Context(), plan, rigger.ApplyOptions{}); diags.HasErrors() {
		t.Fatal(diags)
	}

	checkApplied(t, f)

	here := stackEngine(t, f)
	if again := planOf(t, here, fsys, nil); actions(again) != bothUnchanged || again.HasChanges(false) {
		t.Errorf("a plan in this process after the child's apply = %s, generate %v", actions(again), again.Generate)
	}

	bigger := planOf(t, e, fsys, rigger.Values{sizeVariable: {Value: ctyNumber(3)}})
	if got := actions(bigger); got != "db:upgrade app:unchanged" {
		t.Errorf("plan with another size in the child = %s", got)
	}

	if n := started.Load(); n != 1 {
		t.Errorf("%d children started for three plans, want one", n)
	}
}

// Sensitive values cross to the child and back marked: the revision records
// none of them, and the secret items hold them.
func TestChildEvaluation_Sensitive(t *testing.T) {
	t.Parallel()

	fsys := sensitiveStack(
		"module \"db\" {\n  source = \"./modules/db\"\n  values = var.db\n}\n",
		"variable \"db\" {\n  sensitive = true\n  default   = { size = 2, password = \"pw\" }\n}\n",
		"secret \"apps/db\" {\n  items = var.db\n}\n",
	)

	f := newFakeCluster()
	e := childEngine(t, f, nil)

	if _, diags := e.ApplyStack(t.Context(), planOf(t, e, fsys, nil), rigger.ApplyOptions{}); diags.HasErrors() {
		t.Fatal(diags)
	}

	db := f.releases[host.ReleaseRef{Namespace: testNamespace, Name: "db"}][0]
	if len(db.Values) != 0 {
		t.Errorf("the revision records %v, want none of a sensitive object", db.Values)
	}

	if size, password := db.Secrets[host.SecretsKey(resource.KindVariable, "db")]["size"], db.Secrets[host.SecretsKey(resource.KindVariable, "db")]["password"]; size.Reveal() != "2" || password.Reveal() != "pw" {
		t.Errorf("secret items = %q, %q, want 2 and pw", size.Reveal(), password.Reveal())
	}

	if got := f.secrets[secretKey(testNamespace, "apps/db")]["password"]; got.Reveal() != "pw" {
		t.Errorf("the secret holds %q, want pw", got.Reveal())
	}
}

// The parts of a stack and the modules of a registry go to the child with
// the files the engine fetched; the plan is the plan in this process.
func TestChildEvaluation_PartsAndRegistryModules(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name, stack string
		tree        fstest.MapFS
		expected    string
	}{
		{name: "a part", stack: siteStack, tree: publishedData(), expected: "data-db:install app:install"},
		{
			name: "two releases of a registry module",
			stack: acmeRegistry +
				"\nmodule \"one\" {\n  source  = \"acme/web\"\n  version = \"~> 1.0\"\n}\n" +
				"\nmodule \"two\" {\n  source  = \"acme/web\"\n  version = \"~> 1.0\"\n}\n",
			tree:     webTree(),
			expected: "one:install two:install",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			f := newFakeCluster()
			fetch := rigger.WithFetcher(repoFetcher{tree: tt.tree, version: publishedVersion})
			e := childEngine(t, f, nil, fetch)

			files := stackFiles(tt.stack)

			_, lock, diags := e.SyncStack(t.Context(), files, "s", false)
			if diags.HasErrors() {
				t.Fatal(diags)
			}

			files[lockPath] = &fstest.MapFile{Data: lock}

			plan := planOf(t, e, files, nil)
			if got := actions(plan); got != tt.expected {
				t.Fatalf("plan in the child = %s, want %s", got, tt.expected)
			}

			if _, diags := e.ApplyStack(t.Context(), plan, rigger.ApplyOptions{}); diags.HasErrors() {
				t.Fatal(diags)
			}

			here, err := rigger.New(rigger.WithReleases(f), rigger.WithSecrets(f), rigger.WithLogger(slog.New(slog.DiscardHandler)), fetch)
			if err != nil {
				t.Fatal(err)
			}

			if again := planOf(t, here, files, nil); again.HasChanges(false) {
				t.Errorf("a plan in this process after the child's apply = %s", actions(again))
			}
		})
	}
}

// A diagnostic of an evaluation in the child comes back as the engine in
// this process gives it: its message, its file and its line.
func TestChildEvaluation_Diagnostics(t *testing.T) {
	t.Parallel()

	e := childEngine(t, newFakeCluster(), nil)
	fsys := stackFiles(twoReleases)
	fsys["s/outputs.hcl"] = &fstest.MapFile{Data: []byte("output \"x\" {\n  value = local.missing\n}\n")}

	s, diags := e.LoadStack(t.Context(), fsys, "s")
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	_, diags = e.PlanStack(t.Context(), s, nil)
	if !diags.HasErrors() {
		t.Fatal("a reference to no local planned")
	}

	here := stackEngine(t, newFakeCluster())

	hs, _ := here.LoadStack(t.Context(), fsys, "s")
	_, hereDiags := here.PlanStack(t.Context(), hs, nil)

	if got, want := diags.Error(), hereDiags.Error(); got != want || !strings.Contains(got, "outputs.hcl:2,") {
		t.Errorf("diagnostics of the child = %q, in this process %q", got, want)
	}
}

// A module installed on its own is evaluated in the child too.
func TestChildEvaluation_PlanInstall(t *testing.T) {
	t.Parallel()

	e := childEngine(t, newFakeCluster(), nil)

	m, diags := e.LoadModule(t.Context(), fstest.MapFS{
		metadataFile: {Data: []byte("module {\n  name    = \"app\"\n  version = \"1.0.0\"\n}\n")},
		outputsFile:  {Data: []byte("output \"next_steps\" {\n  value = \"${rigger.release} runs in ${rigger.namespace}.\"\n}\n")},
	})
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	rp, diags := e.PlanInstall(t.Context(), m, rigger.Install{Release: appRelease, Namespace: testNamespace, Region: "eu"}, host.Settings{})
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	if got := rp.NextSteps(); got != "app runs in apps." {
		t.Errorf("NextSteps() = %q", got)
	}
}

// A child that ends before it answers fails the plan with
// ErrEvaluationProcess and how it ended; the next plan starts another.
func TestChildEvaluation_ChildEnds(t *testing.T) {
	t.Parallel()

	started := &atomic.Int32{}
	crash := errors.New("fatal error: stack overflow")

	var calls atomic.Int32

	serve := func(ctx context.Context, r io.Reader, w io.Writer) error {
		if calls.Add(1) == 1 {
			return crash
		}

		return serveEvaluations(ctx, r, w)
	}

	f := newFakeCluster()

	e, err := rigger.New(rigger.WithReleases(f), rigger.WithSecrets(f), rigger.WithLogger(slog.New(slog.DiscardHandler)),
		rigger.WithChildEvaluation(childStarter(started, serve)))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = e.Close() })

	s, diags := e.LoadStack(t.Context(), stackFiles(twoReleases), "s")
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	_, diags = e.PlanStack(t.Context(), s, nil)
	if got := diags.Error(); !strings.Contains(got, "the evaluation process ended") || !strings.Contains(got, "stack overflow") {
		t.Fatalf("diagnostics = %q, want the end of the process", got)
	}

	if _, diags := e.PlanStack(t.Context(), s, nil); diags.HasErrors() {
		t.Fatalf("the plan after it: %v", diags)
	}

	if n := started.Load(); n != 2 {
		t.Errorf("%d children started, want 2", n)
	}
}

// The names of the part data of the tests: the namespace it names, its
// generated password, that password as a stack kept it before, and the
// password of the stack.
const (
	dataNamespace = "data"
	partPassword  = "data-pw"
	ofBefore      = "of before"
	ofTheStack    = "of the stack"
)

// refuseChecker refuses the resources of a name, as a host refuses what it
// can't take into a release.
type refuseChecker struct{ name string }

func (c refuseChecker) CheckResource(_ context.Context, _ string, r resource.Resource, _ []string) error {
	if r.Name == c.name {
		return errors.New("the host takes no resource " + c.name)
	}

	return nil
}

// sameCase is a stack planned in a child and in this process.
type sameCase struct {
	name  string
	files fstest.MapFS
	// tree is the repository the parts and modules of other sources are
	// fetched from; the stack is synced with it.
	tree   fstest.MapFS
	values rigger.Values
	// existing are the generated values the cluster has, by namespace.
	existing map[string]map[string]string
	// limits are those of the engine only: the child evaluates with the
	// limits of the request.
	limits *rigger.Limits
	// eval are the options of the engine and of the child: the host gives
	// its child its decoders and checks.
	eval []rigger.Option
	// expected is a text of the diagnostics; empty for a plan without
	// errors.
	expected string
}

// sameStackCases are stacks whose plans in a child and in this process are
// compared.
func sameStackCases() []sameCase {
	forStack := sensitiveStack(
		"module \"db\" {\n  source = \"./modules/db\"\n  values = { size = length(local.names), password = local.mode }\n}\n\n"+
			"module \"app\" {\n  source = \"./modules/app\"\n  values = { db = jsonencode({ names = local.names, keyed = local.keyed }) }\n}\n",
		"variable \"names\" {\n  sensitive = true\n  default   = [\"a\", \"b\"]\n}\n\n"+
			"variable \"token\" {\n  sensitive = true\n  default   = \"abc\"\n}\n",
		"secret \"apps/db\" {\n  items = { mode = local.mode }\n}\n",
	)
	forStack["s/locals.hcl"] = &fstest.MapFile{Data: []byte("locals {\n  names = [for n in var.names : upper(n)]\n" +
		"  keyed = { for i, n in var.names : n => i }\n  mode  = var.token == \"abc\" ? \"on\" : \"off\"\n}\n")}
	forStack["s/outputs.hcl"] = &fstest.MapFile{Data: []byte("output \"mode\" {\n  value     = local.mode\n  sensitive = true\n}\n")}

	typed := stackFiles(twoReleases)
	typed["s/modules/db/variables.hcl"] = &fstest.MapFile{Data: []byte(
		"variable \"size\" {\n  type = number\n}\n\nvariable \"password\" {\n  sensitive = true\n}\n")}

	runtime := stackFiles(twoReleases)
	runtime["s/modules/db/outputs.hcl"] = &fstest.MapFile{Data: []byte(
		"output \"service\" {\n  value = \"${runtime_env(\"NORCA_ALLOC_ID\")}-${rigger.release}\"\n}\n")}
	runtime["s/modules/db/x.object.hcl"] = &fstest.MapFile{Data: []byte("object \"x\" {\n  spec {\n" +
		"    home = runtime_env(\"HOME\")\n" +
		"    conf = yamlencode({ home = runtime_env(\"HOME\"), del = \"a\\u007fb\", big = 123456789012345678901234567890 })\n" +
		"    toml = tomlencode({ home = runtime_env(\"HOME\") })\n  }\n}\n")}

	steps := rigger.DefaultLimits()
	steps.Steps, steps.Settings.Steps = 500, "steps of the test"

	heavy := stackFiles(twoReleases)
	heavy["s/locals.hcl"] = &fstest.MapFile{Data: []byte("locals {\n  many = [for a in range(100) : [for b in range(100) : a + b]]\n}\n")}

	shop := map[string]map[string]string{testNamespace: {"db": "the password of db"}}

	return []sameCase{
		{name: "two releases", files: stackFiles(twoReleases), existing: shop},
		{name: "a value to generate", files: stackFiles(twoReleases)},
		{name: "values given", files: stackFiles(twoReleases), existing: shop, values: rigger.Values{sizeVariable: {Value: cty.NumberIntVal(3)}}},
		{name: "typed values", files: typed, existing: shop, values: rigger.Values{sizeVariable: {Value: cty.StringVal("3")}}},
		{
			name: "a value of the wrong type", files: typed, existing: shop, values: rigger.Values{sizeVariable: {Value: cty.StringVal("three")}},
			expected: "Invalid value",
		},
		{name: "sensitive values through for and conditionals", files: forStack, existing: shop},
		{name: "runtime values", files: runtime, existing: shop},
		{name: "steps exceeded", files: heavy, existing: shop, limits: &steps, expected: "more than 500 steps, the limit of the engine (the setting steps of the test)"},
		{
			name: "a resource the host refuses", files: stackFiles(twoReleases), existing: shop,
			eval: []rigger.Option{rigger.WithResourceChecker(refuseChecker{name: "app"})}, expected: "the host takes no resource app",
		},
		{
			name: "a part", files: stackFiles(siteStack), tree: publishedData(),
			existing: map[string]map[string]string{defaultKey: {"db": ofTheStack, partPassword: "of the part"}},
		},
		{
			name: "a part in its own namespace", files: stackFiles(siteStack), tree: dataInItsNamespace(true),
			existing: map[string]map[string]string{defaultKey: {"db": ofTheStack}, dataNamespace: {partPassword: "of the part"}},
		},
		{
			name: "a value of a part kept in the namespace of the stack", files: stackFiles(siteStack), tree: dataInItsNamespace(true),
			existing: map[string]map[string]string{defaultKey: {"db": ofTheStack, partPassword: ofBefore}},
		},
		{
			name: "modules of a registry", tree: webTree(), files: stackFiles(acmeRegistry +
				"\nmodule \"one\" {\n  source  = \"acme/web\"\n  version = \"~> 1.0\"\n}\n" +
				"\nmodule \"two\" {\n  source  = \"acme/web\"\n  version = \"~> 1.0\"\n}\n"),
			existing: map[string]map[string]string{defaultKey: {"db": ofTheStack}},
		},
	}
}

// generatedOf puts the generated values of a stack of a namespace into the
// secrets of f, where the engine keeps them.
func generatedOf(f *fakeCluster, stackNamespace, stack string, existing map[string]map[string]string) {
	for ns, values := range existing {
		path := "rigger/stacks/" + stack + "/generated"
		if ns != stackNamespace {
			path = "rigger/stacks/" + stackNamespace + "/" + stack + "/generated"
		}

		items := map[string]host.Sensitive{}
		for name, v := range values {
			items[name] = host.NewSensitive(v)
		}

		f.secrets[secretKey(ns, path)] = items
	}
}

// The evaluation of a plan in the child gives what the evaluation in this
// process gives: the releases with their values and marks, their resources
// and their digests, the secrets, the outputs, the generated values and the
// diagnostics; an apply of either writes the same. The child has the
// options of the host's evaluation (its checks) and the limits of the
// request.
func TestChildEvaluation_SameAsInProcess(t *testing.T) {
	t.Parallel()

	for _, tt := range sameStackCases() {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			fHere, fChild := newFakeCluster(), newFakeCluster()
			here, child := sameEngines(t, tt, fHere, fChild)

			files := maps.Clone(tt.files)
			if tt.tree != nil {
				files = syncedFiles(t, here, files)
			}

			s, diags := here.LoadStack(t.Context(), files, "s")
			if diags.HasErrors() {
				t.Fatal(diags)
			}

			compareEvaluations(t, here, child, s, tt)

			generatedOf(fHere, s.Namespace(), s.Name(), tt.existing)
			generatedOf(fChild, s.Namespace(), s.Name(), tt.existing)

			planHere, diagsHere := here.PlanStack(t.Context(), s, tt.values)
			planChild, diagsChild := child.PlanStack(t.Context(), s, tt.values)

			if got, want := diagLines(diagsChild), diagLines(diagsHere); got != want {
				t.Fatalf("the diagnostics of the plan in the child:\n%s\nin this process:\n%s", got, want)
			}

			if tt.expected != "" {
				if !strings.Contains(diagsHere.Error(), tt.expected) {
					t.Fatalf("diagnostics = %q, want %q", diagsHere.Error(), tt.expected)
				}

				return
			}

			if diagsHere.HasErrors() {
				t.Fatal(diagsHere)
			}

			comparePlans(t, planHere, planChild)

			if _, diags := here.ApplyStack(t.Context(), planHere, rigger.ApplyOptions{}); diags.HasErrors() {
				t.Fatal(diags)
			}

			if _, diags := child.ApplyStack(t.Context(), planChild, rigger.ApplyOptions{}); diags.HasErrors() {
				t.Fatal(diags)
			}

			compareClusters(t, fHere, fChild, len(planHere.Generate) > 0)
		})
	}
}

// sameEngines are an engine over fHere that evaluates in this process and
// one over fChild that evaluates in a child, with the options of tt.
func sameEngines(t *testing.T, tt sameCase, fHere, fChild *fakeCluster) (here, child *rigger.Engine) {
	t.Helper()

	opts := func(f *fakeCluster) []rigger.Option {
		o := append([]rigger.Option{rigger.WithReleases(f), rigger.WithSecrets(f), rigger.WithLogger(slog.New(slog.DiscardHandler))}, tt.eval...)
		if tt.tree != nil {
			o = append(o, rigger.WithFetcher(repoFetcher{tree: tt.tree, version: publishedVersion}))
		}

		if tt.limits != nil {
			o = append(o, rigger.WithLimits(*tt.limits))
		}

		return o
	}

	here, err := rigger.New(opts(fHere)...)
	if err != nil {
		t.Fatal(err)
	}

	serve := func(ctx context.Context, r io.Reader, w io.Writer) error {
		return rigger.ServeEvaluations(ctx, r, w, append([]rigger.Option{rigger.WithLogger(slog.New(slog.DiscardHandler))}, tt.eval...)...)
	}

	child, err = rigger.New(append(opts(fChild), rigger.WithChildEvaluation(childStarter(&atomic.Int32{}, serve)))...)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = child.Close() })

	return here, child
}

// syncedFiles is files with the lock file a sync of e writes.
func syncedFiles(t *testing.T, e *rigger.Engine, files fstest.MapFS) fstest.MapFS {
	t.Helper()

	_, lock, diags := e.SyncStack(t.Context(), files, "s", false)
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	files[lockPath] = &fstest.MapFile{Data: lock}

	return files
}

// compareEvaluations evaluates s in the child and in this process and
// fails where they differ.
func compareEvaluations(t *testing.T, here, child *rigger.Engine, s *rigger.Stack, tt sameCase) {
	t.Helper()

	resHere, genHere, carryHere, diagsHere := rigger.EvaluateStackForTest(t.Context(), here, s, tt.values, tt.existing)
	resChild, genChild, carryChild, diagsChild := rigger.EvaluateStackForTest(t.Context(), child, s, tt.values, tt.existing)

	if got, want := diagLines(diagsChild), diagLines(diagsHere); got != want {
		t.Fatalf("the diagnostics of the evaluation in the child:\n%s\nin this process:\n%s", got, want)
	}

	if diagsHere.HasErrors() {
		return
	}

	// A value generated now is random: where the stack has one, only the
	// names compare.
	fresh := len(resHere.Missing) > 0
	if fresh {
		if !slices.Equal(resHere.Missing, resChild.Missing) || len(resHere.Releases) != len(resChild.Releases) {
			t.Errorf("the child misses %v and evaluates %d releases, this process %v and %d",
				resChild.Missing, len(resChild.Releases), resHere.Missing, len(resHere.Releases))
		}
	} else {
		for _, d := range diffStackResults(resHere, resChild) {
			t.Error(d)
		}
	}

	if !slices.Equal(slices.Sorted(maps.Keys(genHere)), slices.Sorted(maps.Keys(genChild))) || (!fresh && !maps.Equal(genHere, genChild)) {
		t.Errorf("the plan in the child generates %v, in this process %v", genChild, genHere)
	}

	if !slices.Equal(carryHere, carryChild) {
		t.Errorf("the plan in the child carries %v over, in this process %v", carryChild, carryHere)
	}
}

// diagLines are diagnostics as text, each with its place.
func diagLines(diags hcl.Diagnostics) string {
	var b strings.Builder

	for _, d := range diags {
		fmt.Fprintf(&b, "%d %s; %s; %v; %v\n", d.Severity, d.Summary, d.Detail, d.Subject, d.Context)
	}

	return b.String()
}

// comparePlans fails where two plans differ.
func comparePlans(t *testing.T, here, child *rigger.StackPlan) {
	t.Helper()

	if len(here.Generate) > 0 {
		// The digests of the releases of a value generated now differ.
		if got, want := actions(child), actions(here); got != want || !slices.Equal(here.Generate, child.Generate) {
			t.Errorf("the plan in the child = %s, generate %v; in this process %s, generate %v", got, child.Generate, want, here.Generate)
		}

		return
	}

	a, err := json.Marshal(here)
	if err != nil {
		t.Fatal(err)
	}

	b, err := json.Marshal(child)
	if err != nil {
		t.Fatal(err)
	}

	if !bytes.Equal(a, b) {
		t.Errorf("the plan in the child:\n%s\nin this process:\n%s", b, a)
	}
}

// compareClusters fails where two clusters an apply wrote differ; with
// fresh, the values generated differ, so only the releases written are
// compared by their names.
func compareClusters(t *testing.T, here, child *fakeCluster, fresh bool) {
	t.Helper()

	if fresh {
		names := func(f *fakeCluster) []string {
			var out []string
			for ref := range f.releases {
				out = append(out, ref.Namespace+"/"+ref.Name)
			}

			return slices.Sorted(slices.Values(out))
		}

		if got, want := names(child), names(here); !slices.Equal(got, want) {
			t.Errorf("the apply of the child's plan wrote the releases %v, of this process's %v", got, want)
		}

		return
	}

	if !reflect.DeepEqual(here.releases, child.releases) {
		t.Errorf("the apply of the child's plan wrote\n%+v\nof this process's\n%+v", child.releases, here.releases)
	}

	reveal := func(f *fakeCluster) map[string]map[string]string {
		out := map[string]map[string]string{}

		for key, items := range f.secrets {
			out[key] = map[string]string{}
			for k, v := range items {
				out[key][k] = v.Reveal()
			}
		}

		return out
	}

	if got, want := reveal(child), reveal(here); !reflect.DeepEqual(got, want) {
		t.Errorf("the secrets after the apply of the child's plan = %v, of this process's %v", got, want)
	}
}

// sameValue reports whether a and b are one value with the same marks,
// deep in it.
func sameValue(a, b cty.Value) bool {
	if a == cty.NilVal || b == cty.NilVal {
		return a == cty.NilVal && b == cty.NilVal
	}

	return a.RawEquals(b)
}

// diffStackResults are the differences of two evaluated stacks of one
// loaded stack: their releases point at the same blocks and parts.
func diffStackResults(here, child *eval.StackResult) []string {
	var out []string

	differ := func(what string, a, b any) {
		out = append(out, fmt.Sprintf("%s: the child gives %v, this process %v", what, b, a))
	}

	if !slices.Equal(here.Generated, child.Generated) {
		differ("generated", here.Generated, child.Generated)
	}

	if !slices.Equal(here.Missing, child.Missing) {
		differ("missing", here.Missing, child.Missing)
	}

	if !maps.Equal(here.Namespaces, child.Namespaces) {
		differ("namespaces", here.Namespaces, child.Namespaces)
	}

	if !reflect.DeepEqual(here.Secrets, child.Secrets) {
		differ("secrets", here.Secrets, child.Secrets)
	}

	if !reflect.DeepEqual(here.Outputs, child.Outputs) {
		differ("outputs", here.Outputs, child.Outputs)
	}

	if len(here.Releases) != len(child.Releases) {
		differ("releases", len(here.Releases), len(child.Releases))

		return out
	}

	for i, a := range here.Releases {
		out = append(out, diffReleases(a, child.Releases[i])...)
	}

	return out
}

// diffReleases are the differences of two evaluated releases of one loaded
// stack.
func diffReleases(here, child *eval.ReleaseResult) []string {
	var out []string

	differ := func(what string, a, b any) {
		out = append(out, fmt.Sprintf("%s: %s: the child gives %v, this process %v", here.Name, what, b, a))
	}

	switch {
	case here.Release != child.Release || here.Part != child.Part:
		differ("block or part", here.Release, child.Release)
	case here.Name != child.Name || here.Enabled != child.Enabled || here.Namespace != child.Namespace || here.Pending != child.Pending:
		differ("release", *here, *child)
	case !slices.Equal(here.DependsOn, child.DependsOn):
		differ("depends on", here.DependsOn, child.DependsOn)
	case !sameValue(here.Values, child.Values):
		differ("values", here.Values.GoString(), child.Values.GoString())
	case !sameValue(here.Vars, child.Vars):
		differ("variables", here.Vars.GoString(), child.Vars.GoString())
	}

	return append(out, diffResults(here.Name, here.Result, child.Result)...)
}

// diffResults are the differences of two evaluated modules.
func diffResults(name string, here, child *eval.Result) []string {
	if here == nil || child == nil {
		if here != child {
			return []string{fmt.Sprintf("%s: the child gives the result %v, this process %v", name, child, here)}
		}

		return nil
	}

	var out []string

	if !sameValue(here.OutputValues, child.OutputValues) {
		out = append(out, fmt.Sprintf("%s: the child gives the outputs %#v, this process %#v", name, child.OutputValues, here.OutputValues))
	}

	if !reflect.DeepEqual(here.Outputs, child.Outputs) {
		out = append(out, fmt.Sprintf("%s: the child gives the outputs %+v, this process %+v", name, child.Outputs, here.Outputs))
	}

	if len(here.Resources) != len(child.Resources) {
		return append(out, fmt.Sprintf("%s: the child gives %d resources, this process %d", name, len(child.Resources), len(here.Resources)))
	}

	for i := range here.Resources {
		if a, b := &here.Resources[i], &child.Resources[i]; !sameResource(a, b) {
			out = append(out, fmt.Sprintf("%s: the child gives the resource %+v (%s), this process %+v (%s)", name, *b, b.Spec, *a, a.Spec))
		}
	}

	return out
}

// sameResource reports whether two evaluated resources are one.
func sameResource(a, b *eval.Resource) bool {
	reveal := func(s map[string]host.Sensitive) map[string]string {
		out := map[string]string{}
		for k, v := range s {
			out[k] = v.Reveal()
		}

		return out
	}

	return a.Kind == b.Kind && a.Name == b.Name && bytes.Equal(a.Spec, b.Spec) && maps.Equal(reveal(a.Secrets), reveal(b.Secrets)) &&
		reflect.DeepEqual(a.Hook, b.Hook) && a.JobID == b.JobID && a.JobNamespace == b.JobNamespace &&
		a.Block == b.Block && a.Base == b.Base && sameValue(a.Key, b.Key) && sameValue(a.Value, b.Value)
}

// sameModule is a module of an install whose evaluation in the child is
// compared with that in this process: its variables, a sensitive list
// through for expressions and a conditional, typed values, runtime values
// in a resource and its encodings, an object of a count, and a Variable
// with a secret item.
func sameModule() fstest.MapFS {
	return fstest.MapFS{
		metadataFile: {Data: []byte("module {\n  name    = \"app\"\n  version = \"1.0.0\"\n}\n")},
		variablesFile: {Data: []byte("variable \"size\" {\n  type    = number\n  default = 1\n}\n\n" +
			"variable \"names\" {\n  sensitive = true\n  default   = [\"a\", \"b\"]\n}\n\n" +
			"variable \"token\" {\n  sensitive = true\n  default   = \"abc\"\n}\n\n" +
			"rule \"small\" {\n  condition     = var.size < 10\n  error_message = \"The size is below 10.\"\n}\n")},
		localsFile: {Data: []byte("locals {\n  names = [for n in var.names : upper(n)]\n" +
			"  keyed = { for i, n in var.names : n => i }\n  mode  = var.token == \"abc\" ? \"on\" : \"off\"\n" +
			"  set   = { for n in toset(var.names) : n => \"${n}-${var.token == \"x\" ? 1 : 2}\" }\n}\n")},
		"app.var.hcl": {Data: []byte("variable \"app\" {\n  path = \"apps/app\"\n\n  items {\n    size  = var.size\n" +
			"    mode  = local.mode\n    names = jsonencode(local.names)\n    keyed = jsonencode(local.keyed)\n" +
			"    set   = jsonencode(local.set)\n  }\n}\n")},
		"x.object.hcl": {Data: []byte("object \"x\" {\n  count = var.size\n\n  spec {\n    home = runtime_env(\"HOME\")\n" +
			"    conf = yamlencode({ home = runtime_env(\"HOME\"), del = \"a\\u007fb\", big = 123456789012345678901234567890 })\n" +
			"    toml = tomlencode({ home = runtime_env(\"HOME\") })\n    n    = count.index\n  }\n}\n")},
		outputsFile: {Data: []byte("output \"mode\" {\n  value     = local.mode\n  sensitive = true\n}\n\n" +
			"output \"next_steps\" {\n  value = \"${rigger.release} runs in ${rigger.namespace}.\"\n}\n")},
	}
}

// A module of an install evaluated in the child gives what it gives in this
// process: the object of its variables and its result, or the same
// diagnostics.
func TestChildEvaluation_SameModuleAsInProcess(t *testing.T) {
	t.Parallel()

	steps := rigger.DefaultLimits()
	steps.Steps, steps.Settings.Steps = 20, "steps of the test"

	// The time ends within a slow output: 10,000,000 steps take longer than
	// 20 milliseconds on any machine.
	short := rigger.DefaultLimits()
	short.Duration, short.Steps = 20*time.Millisecond, 1<<40

	tests := []struct {
		name     string
		values   rigger.Values
		limits   *rigger.Limits
		eval     []rigger.Option
		expected string
		timing   bool
	}{
		{name: "the defaults"},
		{name: "typed values", values: rigger.Values{sizeVariable: {Value: cty.StringVal("3")}}},
		{name: "a broken rule", values: rigger.Values{sizeVariable: {Value: cty.NumberIntVal(12)}}, expected: "The size is below 10."},
		{name: "steps exceeded", limits: &steps, expected: "more than 20 steps, the limit of the engine (the setting steps of the test)"},
		// Where the time ends differs from one run to the next, in one
		// process too: both stop, that is all that compares.
		{name: "time exceeded", limits: &short, expected: "context deadline exceeded", timing: true},
		{
			name: "a resource the host refuses", eval: []rigger.Option{rigger.WithResourceChecker(refuseChecker{name: "x[0]"})},
			expected: "the host takes no resource x[0]",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			here, child := sameEngines(t, sameCase{limits: tt.limits, eval: tt.eval}, newFakeCluster(), newFakeCluster())

			files := sameModule()
			if tt.timing {
				files[outputsFile] = &fstest.MapFile{Data: append(slices.Clip(files[outputsFile].Data),
					"\noutput \"slow\" {\n  value = length([for a in range(1000) : length([for b in range(1000) : length([for c in range(10) : c])])])\n}\n"...)}
			}

			m, diags := here.LoadModule(t.Context(), files)
			if diags.HasErrors() {
				t.Fatal(diags)
			}

			facts := eval.Facts{Release: appRelease, Namespace: testNamespace, Region: "eu", ModuleName: "app", ModuleVersion: "1.0.0"}

			varsHere, resHere, diagsHere := rigger.EvaluateModuleForTest(t.Context(), here, m, tt.values, facts)
			varsChild, resChild, diagsChild := rigger.EvaluateModuleForTest(t.Context(), child, m, tt.values, facts)

			if tt.timing {
				if !strings.Contains(diagsHere.Error(), tt.expected) || !strings.Contains(diagsChild.Error(), tt.expected) {
					t.Fatalf("diagnostics in the child = %q, in this process %q; want both %q", diagsChild.Error(), diagsHere.Error(), tt.expected)
				}

				return
			}

			if got, want := diagLines(diagsChild), diagLines(diagsHere); got != want {
				t.Fatalf("the diagnostics of the evaluation in the child:\n%s\nin this process:\n%s", got, want)
			}

			if tt.expected != "" {
				if !strings.Contains(diagsHere.Error(), tt.expected) {
					t.Fatalf("diagnostics = %q, want %q", diagsHere.Error(), tt.expected)
				}

				return
			}

			if diagsHere.HasErrors() {
				t.Fatal(diagsHere)
			}

			if !sameValue(varsHere, varsChild) {
				t.Errorf("the variables in the child = %#v, in this process %#v", varsChild, varsHere)
			}

			for _, d := range diffResults(appRelease, resHere, resChild) {
				t.Error(d)
			}
		})
	}
}
