// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package rigger_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"path"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/fstest"

	"github.com/hashicorp/hcl/v2"

	rigger "github.com/bacanoo-io/norca/rigger"
	"github.com/bacanoo-io/norca/rigger/resource"
)

// The summaries of the diagnostics of the federation check.
const (
	kindNotAllowed  = "Kind not allowed in a configuration package"
	hookInPackage   = "Hook in a configuration package"
	secretInPackage = "Secret in a configuration package" //nolint:gosec // G101: a summary of a diagnostic, not a credential
	generatedValue  = "Generated value in a configuration package"
	remoteSource    = "Remote source in a configuration package"
	fieldNotAllowed = "Field not allowed in a configuration package"
)

// stackFile is the file of the module blocks of a stack.
const stackFile = "stack.hcl"

// fedModuleDir is the directory of the module cfg of the stacks of the
// federation tests.
const fedModuleDir = "s/modules/cfg/"

// fedFiles is a stack of one release, cfg, of a local module with the files
// of module; values are the values of the release, empty for none.
func fedFiles(values string, module map[string]string) fstest.MapFS {
	stack := "rigger {\n  name      = \"fed\"\n  namespace = \"apps\"\n}\n\nmodule \"cfg\" {\n  source = \"./modules/cfg\"\n"
	if values != "" {
		stack += "  values = " + values + "\n"
	}

	files := fstest.MapFS{
		stackPath:                   {Data: []byte(stack + "}\n")},
		fedModuleDir + metadataFile: {Data: []byte("module {\n  name    = \"cfg\"\n  version = \"1.0.0\"\n}\n")},
	}

	for name, src := range module {
		files[fedModuleDir+name] = &fstest.MapFile{Data: []byte(src)}
	}

	return files
}

// fedJobs is the job decoder of the federation tests.
var fedJobs = specJobs{spec: `{"ID":"web"}`}

// fedEngine is an engine over a cluster in memory that decodes every job.
func fedEngine(t *testing.T, f *fakeCluster) *rigger.Engine {
	t.Helper()

	e, err := rigger.New(rigger.WithReleases(f), rigger.WithSecrets(f), rigger.WithLogger(slog.New(slog.DiscardHandler)),
		rigger.WithJobDecoder(fedJobs))
	if err != nil {
		t.Fatal(err)
	}

	return e
}

// fedChildEngine is fedEngine evaluating in a child, which decodes every
// job too; started counts the children started.
func fedChildEngine(t *testing.T, f *fakeCluster, started *atomic.Int32, opts ...rigger.Option) *rigger.Engine {
	t.Helper()

	serve := func(ctx context.Context, r io.Reader, w io.Writer) error {
		return rigger.ServeEvaluations(ctx, r, w, rigger.WithLogger(slog.New(slog.DiscardHandler)), rigger.WithJobDecoder(fedJobs))
	}

	e, err := rigger.New(append([]rigger.Option{
		rigger.WithReleases(f), rigger.WithSecrets(f), rigger.WithLogger(slog.New(slog.DiscardHandler)),
		rigger.WithJobDecoder(fedJobs), rigger.WithChildEvaluation(childStarter(started, serve)),
	}, opts...)...)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = e.Close() })

	return e
}

// checkFederation loads the stack s of files with e and checks it for a
// configuration package.
func checkFederation(t *testing.T, e *rigger.Engine, files fstest.MapFS, c rigger.FederationCheck) hcl.Diagnostics {
	t.Helper()

	s, diags := e.LoadStack(t.Context(), files, "s")
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	return e.CheckFederationStack(t.Context(), s, nil, c)
}

// errorSummaries are the summaries of the errors of diags, sorted.
func errorSummaries(diags hcl.Diagnostics) []string {
	var out []string

	for _, d := range diags {
		if d.Severity == hcl.DiagError {
			out = append(out, d.Summary)
		}
	}

	slices.Sort(out)

	return out
}

// onlyError fails unless diags have one error, of the summary, whose
// subject is a block of the file named file (stack.hcl, secrets.hcl); it
// returns the error.
func onlyError(t *testing.T, diags hcl.Diagnostics, summary, file string) *hcl.Diagnostic {
	t.Helper()

	if got := errorSummaries(diags); !slices.Equal(got, []string{summary}) {
		t.Fatalf("errors = %q, want one %q:\n%s", got, summary, diagLines(diags))
	}

	i := slices.IndexFunc(diags, func(d *hcl.Diagnostic) bool { return d.Severity == hcl.DiagError })
	d := diags[i]

	if d.Subject == nil || path.Base(d.Subject.Filename) != file {
		t.Errorf("subject of %q = %v, want a block of %s", d.Summary, d.Subject, file)
	}

	return d
}

func TestCheckFederation_Job(t *testing.T) {
	t.Parallel()

	e := fedEngine(t, newFakeCluster())
	diags := checkFederation(t, e, fedFiles("", jobModule), rigger.FederationCheck{})

	d := onlyError(t, diags, kindNotAllowed, stackFile)
	for _, want := range []string{"cfg", string(resource.KindJob)} {
		if !strings.Contains(d.Detail, want) {
			t.Errorf("detail = %q, want it to name %q", d.Detail, want)
		}
	}

	if d.Subject.Start.Line != 6 {
		t.Errorf("subject = %v, want the module block cfg (line 6)", d.Subject)
	}
}

func TestCheckFederation_Hook(t *testing.T) {
	t.Parallel()

	e := fedEngine(t, newFakeCluster())
	files := fedFiles("", map[string]string{"check.norca.hcl": "job \"check\" {\n  hook {\n    on = [\"pre-install\"]\n  }\n}\n"})

	diags := checkFederation(t, e, files, rigger.FederationCheck{})
	if got, want := errorSummaries(diags), []string{hookInPackage, kindNotAllowed}; !slices.Equal(got, want) {
		t.Errorf("errors = %q, want %q:\n%s", got, want, diagLines(diags))
	}
}

// federationKinds are the kinds a configuration package may hold.
var federationKinds = []resource.Kind{
	"namespace", "node-pool", "quota", "acl-policy", "acl-role", "acl-auth-method", "acl-binding-rule",
	"admin-network-policy", "network-policy", "service-intention", "admission-policy", "object-kind",
	"scheduler-config", "object",
}

// kindFile is a module file of a resource: its name and content.
type kindFile struct{ name, src string }

// kindFiles are a module file of each built-in kind.
var kindFiles = map[resource.Kind]kindFile{
	resource.KindSchedulerConfig:    {"x.scheduler.hcl", "scheduler_config {\n}\n"},
	resource.KindAutopilotConfig:    {"x.autopilot.hcl", "autopilot_config {\n}\n"},
	resource.KindQuota:              {"x.quota.hcl", "quota \"x\" {\n}\n"},
	resource.KindNodePool:           {"x.pool.hcl", "node_pool \"x\" {\n}\n"},
	resource.KindNamespace:          {namespaceFile, namespaceX},
	resource.KindACLPolicy:          {"x.acl.hcl", "policy \"x\" {\n}\n"},
	resource.KindACLRole:            {"x.role.hcl", "role \"x\" {\n}\n"},
	resource.KindACLAuthMethod:      {"x.auth.hcl", "auth_method \"x\" {\n  type = \"OIDC\"\n}\n"},
	resource.KindACLBindingRule:     {"x.binding.hcl", "binding_rule \"x\" {\n}\n"},
	resource.KindAdminNetworkPolicy: {"x.admin-network.hcl", "admin_network_policy \"x\" {\n}\n"},
	resource.KindNetworkPolicy:      {"x.network.hcl", "network_policy \"x\" {\n}\n"},
	resource.KindServiceIntention:   {"x.intention.hcl", "intention \"x\" {\n}\n"},
	resource.KindVariable:           {"x.var.hcl", "variable \"x\" {\n  path = \"apps/x\"\n\n  items {\n    a = \"b\"\n  }\n}\n"},
	resource.KindKVEntry:            {"x.kv.hcl", "kv_entry \"x\" {\n  value = \"v\"\n}\n"},
	resource.KindVolume:             {"x.volume.hcl", "volume \"x\" {\n}\n"},
	resource.KindObjectKind:         {"x.kind.hcl", "kind \"x\" {\n}\n"},
	resource.KindAdmissionPolicy:    {"x.admission.hcl", "admission \"x\" {\n}\n"},
	resource.KindExternalService:    {"x.external.hcl", "external \"x\" {\n}\n"},
	resource.KindObject:             {"x.object.hcl", "object \"x\" {\n}\n"},
	resource.KindJob:                {"x.norca.hcl", "job \"x\" {\n}\n"},
}

// sortedKinds is a sorted copy of kinds.
func sortedKinds(kinds []resource.Kind) []resource.Kind {
	out := slices.Clone(kinds)
	slices.Sort(out)

	return out
}

func TestCheckFederation_KindsTable(t *testing.T) {
	t.Parallel()

	if got, want := sortedKinds(rigger.FederationKinds()), sortedKinds(federationKinds); !slices.Equal(got, want) {
		t.Errorf("FederationKinds() = %q, want %q", got, want)
	}

	for _, kind := range resource.Builtin() {
		t.Run(string(kind), func(t *testing.T) {
			t.Parallel()

			file, ok := kindFiles[kind]
			if !ok {
				t.Fatalf("no module file of the kind %s: add one, and say whether a configuration package may hold it", kind)
			}

			e := fedEngine(t, newFakeCluster())
			diags := checkFederation(t, e, fedFiles("", map[string]string{file.name: file.src}), rigger.FederationCheck{})

			if slices.Contains(federationKinds, kind) {
				if diags.HasErrors() {
					t.Errorf("errors of the check:\n%s", diagLines(diags))
				}

				return
			}

			d := onlyError(t, diags, kindNotAllowed, stackFile)
			if !strings.Contains(d.Detail, string(kind)) {
				t.Errorf("detail = %q, want it to name the kind %s", d.Detail, kind)
			}
		})
	}
}

// FederationKinds returns a copy: a change of it changes nothing of the
// check.
func TestFederationKinds_Copy(t *testing.T) {
	t.Parallel()

	kinds := rigger.FederationKinds()
	if len(kinds) == 0 {
		t.Fatal("no kinds")
	}

	kinds[0] = resource.KindJob

	if slices.Contains(rigger.FederationKinds(), resource.KindJob) {
		t.Error("a change of the returned slice changed the kinds")
	}
}

// namespaceModule is a module with one namespace, a kind a configuration
// package may hold.
var namespaceModule = map[string]string{namespaceFile: namespaceX}

// namespaceFile is the name of a module file with the namespace x.
const namespaceFile = "x.namespace.hcl"

// namespaceX is the content of namespaceFile.
const namespaceX = "namespace \"x\" {\n}\n"

// jobModule is a module with the job web.
var jobModule = map[string]string{"web.norca.hcl": "job \"web\" {\n}\n"}

func TestCheckFederation_SecretBlock(t *testing.T) {
	t.Parallel()

	files := fedFiles("", namespaceModule)
	files["s/secrets.hcl"] = &fstest.MapFile{Data: []byte("secret \"apps/x\" {\n  items = { a = \"b\" }\n}\n")}

	d := onlyError(t, checkFederation(t, fedEngine(t, newFakeCluster()), files, rigger.FederationCheck{}), secretInPackage, "secrets.hcl")
	if !strings.Contains(d.Detail, "apps/x") {
		t.Errorf("detail = %q, want it to name the secret apps/x", d.Detail)
	}
}

func TestCheckFederation_GenerateBlock(t *testing.T) {
	t.Parallel()

	module := map[string]string{
		variablesFile: "variable \"token\" {\n  sensitive = true\n}\n",
		namespaceFile: namespaceX,
	}

	diags := checkFederation(t, fedEngine(t, newFakeCluster()), fedFiles(`{ token = "!generate:t" }`, module), rigger.FederationCheck{})

	d := onlyError(t, diags, generatedValue, stackFile)
	if !strings.Contains(d.Detail, `"t"`) {
		t.Errorf("detail = %q, want it to name the generated value t", d.Detail)
	}
}

func TestCheckFederation_ReleaseSecrets(t *testing.T) {
	t.Parallel()

	module := map[string]string{
		"sso.auth.hcl": "auth_method \"sso\" {\n  type = \"OIDC\"\n\n  config {\n" +
			"    oidc_client_id     = \"norca\"\n    oidc_client_secret = \"s3cret\"\n  }\n}\n",
	}

	diags := checkFederation(t, fedEngine(t, newFakeCluster()), fedFiles("", module), rigger.FederationCheck{})

	d := onlyError(t, diags, secretInPackage, stackFile)
	if strings.Contains(d.Detail, "s3cret") {
		t.Errorf("detail = %q, it shows the secret", d.Detail)
	}

	if !strings.Contains(d.Detail, "cfg") {
		t.Errorf("detail = %q, want it to name the release cfg", d.Detail)
	}
}

// cfgTree is a repository with the published stack cfg 1.0.0: a namespace
// of a module of its own.
func cfgTree() fstest.MapFS {
	return fstest.MapFS{
		"stacks/cfg/metadata.hcl":               {Data: []byte("stack {\n  name    = \"cfg\"\n  version = \"1.0.0\"\n}\n")},
		"stacks/cfg/stack.hcl":                  {Data: []byte("rigger {\n  name = \"cfg\"\n}\n\nmodule \"ns\" {\n  source = \"./modules/ns\"\n}\n")},
		"stacks/cfg/modules/ns/metadata.hcl":    {Data: []byte("module {\n  name    = \"ns\"\n  version = \"1.0.0\"\n}\n")},
		"stacks/cfg/modules/ns/x.namespace.hcl": {Data: []byte(namespaceX)},
	}
}

// A stack that is not vendored carries no modules of its sources: a region
// would fetch them, perhaps of another content.
func TestCheckFederation_RemoteSource(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		tree  fstest.MapFS
		block string
	}{
		{
			name:  "git module",
			tree:  webTree(),
			block: "module \"web\" {\n  source  = \"" + webSource + "\"\n  version = \"~> 1.0\"\n}\n",
		},
		{
			name:  "part",
			tree:  cfgTree(),
			block: "stack \"cfg\" {\n  source  = \"acme/cfg\"\n  version = \"~> 1.0\"\n}\n",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			e := newSyncEngine(t, tt.tree)
			files := syncedFiles(t, e, fstest.MapFS{stackPath: {Data: []byte(acmeRegistry + "\n" + tt.block)}})

			d := onlyError(t, checkFederation(t, e, files, rigger.FederationCheck{}), remoteSource, stackFile)
			if !strings.Contains(d.Detail, "vendor") {
				t.Errorf("detail = %q, want it to say to vendor the stack", d.Detail)
			}

			// Vendored, the stack carries the module or the part itself.
			offline := engine(t)

			s, diags := offline.LoadStack(t.Context(), mapFS(vendored(t, e, files).Files), ".")
			if diags.HasErrors() {
				t.Fatal(diags)
			}

			if diags := offline.CheckFederationStack(t.Context(), s, nil, rigger.FederationCheck{}); diags.HasErrors() {
				t.Errorf("errors of the check of the vendored stack:\n%s", diagLines(diags))
			}
		})
	}
}

// refuseObjectX is a field checker that refuses the object x.
type refuseObjectX struct{}

// errFieldOfX is the error of refuseObjectX.
var errFieldOfX = errors.New("the field status of the object x is a record of the cluster")

func (refuseObjectX) CheckFederationFields(r resource.Resource) error {
	if r.Kind == resource.KindObject && r.Name == "x" {
		return errFieldOfX
	}

	return nil
}

func TestCheckFederation_Fields(t *testing.T) {
	t.Parallel()

	module := map[string]string{"x.object.hcl": "object \"x\" {\n}\n", "y.object.hcl": "object \"y\" {\n}\n"}
	c := rigger.FederationCheck{Fields: refuseObjectX{}}

	d := onlyError(t, checkFederation(t, fedEngine(t, newFakeCluster()), fedFiles("", module), c), fieldNotAllowed, stackFile)
	if !strings.Contains(d.Detail, errFieldOfX.Error()) {
		t.Errorf("detail = %q, want the error of the checker", d.Detail)
	}

	// Without a checker, the fields are not checked.
	if diags := checkFederation(t, fedEngine(t, newFakeCluster()), fedFiles("", module), rigger.FederationCheck{}); diags.HasErrors() {
		t.Errorf("errors without a field checker:\n%s", diagLines(diags))
	}
}

// The check of a plan is the check of its stack, and an engine evaluating
// in a child checks as one evaluating in its own process.
func TestCheckFederation_PlanSameAsStack(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		values string
		module map[string]string
	}{
		{name: "a job", module: jobModule},
		{
			name: "generated value", values: `{ token = "!generate:t" }`,
			module: map[string]string{variablesFile: "variable \"token\" {\n  sensitive = true\n}\n", namespaceFile: namespaceX},
		},
		{name: "allowed kinds", module: namespaceModule},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			files := fedFiles(tt.values, tt.module)
			c := rigger.FederationCheck{Fields: refuseObjectX{}}

			here := fedEngine(t, newFakeCluster())
			want := checkFederation(t, here, files, c)

			if got := planOf(t, here, files, nil).CheckFederation(c); diagLines(got) != diagLines(want) {
				t.Errorf("check of the plan:\n%s\nof the stack:\n%s", diagLines(got), diagLines(want))
			}

			child := fedChildEngine(t, newFakeCluster(), &atomic.Int32{})

			if got := checkFederation(t, child, files, c); diagLines(got) != diagLines(want) {
				t.Errorf("check of the stack in a child:\n%s\nin this process:\n%s", diagLines(got), diagLines(want))
			}

			if got := planOf(t, child, files, nil).CheckFederation(c); diagLines(got) != diagLines(want) {
				t.Errorf("check of the plan in a child:\n%s\nof the stack in this process:\n%s", diagLines(got), diagLines(want))
			}
		})
	}
}

// A value generated by an apply before is a generated value of the plan
// too, though the plan does not generate it again.
func TestCheckFederation_PlanGeneratedBefore(t *testing.T) {
	t.Parallel()

	f := newFakeCluster()
	e := fedEngine(t, f)
	files := fedFiles(`{ token = "!generate:t" }`, map[string]string{variablesFile: "variable \"token\" {\n  sensitive = true\n}\n"})

	if _, diags := e.ApplyStack(t.Context(), planOf(t, e, files, nil), rigger.ApplyOptions{}); diags.HasErrors() {
		t.Fatal(diags)
	}

	plan := planOf(t, e, files, nil)
	if len(plan.Generate) != 0 {
		t.Fatalf("the plan generates %q again", plan.Generate)
	}

	_ = onlyError(t, plan.CheckFederation(rigger.FederationCheck{}), generatedValue, stackFile)
}

// A plan made without a stack can't show its sources are local: its check
// fails rather than passes.
func TestCheckFederation_PlanWithoutStack(t *testing.T) {
	t.Parallel()

	diags := (&rigger.StackPlan{}).CheckFederation(rigger.FederationCheck{})
	if got := errorSummaries(diags); !slices.Equal(got, []string{"Plan without a stack"}) {
		t.Errorf("errors = %q, want one Plan without a stack", got)
	}
}

// An engine with a child evaluates the stack it checks there, never in its
// own process: a stack of someone else can't hurt the host.
func TestCheckFederation_ChildEvaluation(t *testing.T) {
	t.Parallel()

	started := &atomic.Int32{}
	e := fedChildEngine(t, newFakeCluster(), started)

	_ = onlyError(t, checkFederation(t, e, fedFiles("", jobModule), rigger.FederationCheck{}), kindNotAllowed, stackFile)

	if n := started.Load(); n != 1 {
		t.Errorf("children started = %d, want 1", n)
	}

	// An evaluation that fails in the child returns its diagnostics.
	files := fedFiles(`{ token = 1 }`, namespaceModule)

	if diags := checkFederation(t, e, files, rigger.FederationCheck{}); !strings.Contains(diags.Error(), "token") {
		t.Errorf("diagnostics = %q, want those of the evaluation", diags.Error())
	}
}

// An engine with a cluster checks the required_version of the stack, as a
// plan does; one without a cluster can't, and leaves it to the regions.
func TestCheckFederation_RequiredVersion(t *testing.T) {
	t.Parallel()

	files := fedFiles("", namespaceModule)
	files[stackPath].Data = []byte(strings.Replace(string(files[stackPath].Data), "rigger {\n", "rigger {\n  required_version = \">= 999.0.0\"\n", 1))

	withCluster := fedChildEngine(t, newFakeCluster(), &atomic.Int32{}, rigger.WithCluster(norcaCluster{}))
	if diags := checkFederation(t, withCluster, files, rigger.FederationCheck{}); !strings.Contains(diags.Error(), norcaVersion) {
		t.Errorf("diagnostics = %q, want the required_version not met by %s", diags.Error(), norcaVersion)
	}

	if diags := checkFederation(t, fedEngine(t, newFakeCluster()), files, rigger.FederationCheck{}); diags.HasErrors() {
		t.Errorf("errors without a cluster:\n%s", diagLines(diags))
	}
}
