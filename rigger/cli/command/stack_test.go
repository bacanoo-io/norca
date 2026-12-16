// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package command

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	rigger "github.com/bacanoo-io/norca/rigger"
	"github.com/bacanoo-io/norca/rigger/host"
	"github.com/bacanoo-io/norca/rigger/resource"
)

// siteStack is the name of a stack of the tests.
const siteStack = "site"

// permissionDenied is the refusal of the servers in the tests of a plan.
const permissionDenied = "Permission denied"

// A -var of a stack is the value of its variable by the type of the
// variable, as a -var of a module is.
func TestRun_StackValidate_VarByType(t *testing.T) {
	t.Setenv("RIGGER_CACHE_DIR", t.TempDir())

	dir := writeTree(t, map[string]string{
		stackFile: "rigger {\n  name = \"typed\"\n}\n",
		variablesFile: "variable \"tag\" {\n  type = string\n\n  validation {\n    pattern = \"^1[.]20$\"\n  }\n}\n\n" +
			"variable \"replicas\" {\n  type = number\n\n  validation {\n    min = 1000\n    max = 1000\n  }\n}\n",
	})

	riggerRun(t, exitOK, []string{isValid}, "stack", "validate", dir, flagVar, "tag=1.20", flagVar, "replicas=1e3")
	riggerRunErr(t, "var.tag", "stack", "validate", dir, flagVar, "tag=1.2", flagVar, "replicas=1e3")
}

// stack validate checks the file of each region of regions/ on its own: a
// value file of the stack or a -var that sets the same variable does not
// hide a value of the wrong type, and the error names the file.
func TestRun_StackValidate_RegionFiles(t *testing.T) {
	t.Setenv("RIGGER_CACHE_DIR", t.TempDir())

	files := regionalFiles("")
	files["regions/us.vars.hcl"] = "replicas = \"many\"\n"
	dir := writeTree(t, files)

	riggerRunErr(t, "regions/us.vars.hcl", "stack", "validate", dir, flagVar, "replicas=5")

	files["values/dev.vars.hcl"] = "replicas = 5\n"
	dir = writeTree(t, files)

	riggerRunErr(t, "regions/us.vars.hcl", "stack", "validate", dir)
}

// The plan of a disabled release the stack installed before says that it
// stays installed, and at which revision; one never installed is only
// disabled.
func TestWritePlan_DisabledInstalled(t *testing.T) {
	t.Parallel()

	plan := &rigger.StackPlan{Stack: siteStack, Region: "eu", Releases: []rigger.ReleasePlan{
		{
			Release: host.ReleaseRef{Namespace: appsNamespace, Name: "app"}, Action: rigger.ActionDisabled, Revision: 3,
			Module: host.ModuleRef{Name: "app", Version: bundledVersion},
		},
		{Release: host.ReleaseRef{Namespace: appsNamespace, Name: "worker"}, Action: rigger.ActionDisabled},
	}}

	var out bytes.Buffer
	if err := writePlan(&out, plan, false, true); err != nil {
		t.Fatal(err)
	}

	lines := strings.Split(out.String(), "\n")
	if len(lines) < 3 {
		t.Fatalf("the plan: %s", out.String())
	}

	if !strings.Contains(lines[1], "app") || !strings.Contains(lines[1], "disabled (stays installed, revision 3)") || !strings.Contains(lines[1], "app 1.0.0") {
		t.Errorf("the line of app = %q, want disabled (stays installed, revision 3) and its module", lines[1])
	}

	if !strings.Contains(lines[2], "worker") || strings.Contains(lines[2], "stays installed") {
		t.Errorf("the line of worker = %q, want disabled and no more", lines[2])
	}
}

// The plan of a release that drifted says so, with what drifted, and
// upgrades it (review 2026-11-28 R17).
func TestWritePlan_Drifted(t *testing.T) {
	t.Parallel()

	plan := &rigger.StackPlan{Stack: siteStack, Region: "eu", Releases: []rigger.ReleasePlan{{
		Release: host.ReleaseRef{Namespace: appsNamespace, Name: "db"}, Action: rigger.ActionUpgrade, Revision: 2,
		Module: host.ModuleRef{Name: "db", Version: bundledVersion},
		Drift:  []host.DriftEntry{{Kind: "job", Name: "db", Detail: "the job was stopped"}},
	}}}

	var out bytes.Buffer
	if err := writePlan(&out, plan, false, false); err != nil {
		t.Fatal(err)
	}

	got := out.String()
	if !strings.Contains(got, "upgrade (drifted)") || !strings.Contains(got, "drifted job db: the job was stopped") || strings.Contains(got, "nothing to do") {
		t.Errorf("the plan:\n%s\nwant db upgraded as drifted, with what drifted", got)
	}
}

// The variables of a stack take RIGGER_VAR_<name> as those of a module do.
func TestRun_StackValidate_EnvVar(t *testing.T) {
	dir := writeTree(t, map[string]string{
		stackFile:     "rigger {\n  name = \"typed\"\n}\n",
		variablesFile: "variable \"tag\" {\n  type = string\n\n  validation {\n    pattern = \"^1[.]20$\"\n  }\n}\n",
	})

	riggerRunErr(t, `The variable "tag" has no default`, "stack", "validate", dir)

	t.Setenv(envTag, "1.20")
	riggerRun(t, exitOK, []string{isValid}, "stack", "validate", dir)
	riggerRunErr(t, "var.tag", "stack", "validate", dir, flagVar, "tag=1.2")
}

// A plan shows what the servers say of a release: their warnings, the
// namespace of a resource outside that of the release, the release a
// resource is taken from, a resource no release owns, what the apply takes
// over, and why they would refuse a change.
func TestWritePlan_ServerNotes(t *testing.T) {
	t.Parallel()

	plan := &rigger.StackPlan{Stack: siteStack, Region: "eu", Releases: []rigger.ReleasePlan{{
		Release: host.ReleaseRef{Namespace: appsNamespace, Name: "db"}, Action: rigger.ActionInstall, TakesOver: "the stack apps/shop",
		Module:   host.ModuleRef{Name: "db", Version: bundledVersion},
		Warnings: []string{`the namespace "data" does not exist yet: its resources are not checked`},
		Changes: []host.Change{
			{Kind: resource.KindJob, Namespace: "data", Name: "db", Action: host.ActionUpdate, Owner: "data/old-db"},
			{Kind: resource.KindJob, Namespace: appsNamespace, Name: riggerRelease, Action: host.ActionCreate, Error: permissionDenied},
			{Kind: resource.KindACLPolicy, Name: "db-read", Action: host.ActionCreate, NotChecked: "the token may not write acl-policy"},
			{Kind: resource.KindACLPolicy, Name: "reader", Action: host.ActionUpdate, Owner: host.Unowned},
		},
	}}}

	var out bytes.Buffer
	if err := writePlan(&out, plan, false, true); err != nil {
		t.Fatal(err)
	}

	for _, want := range []string{
		`warning: the namespace "data" does not exist yet`,
		"install (takes it over from the stack apps/shop, with --adopt)",
		"job db in data: update (taken over from release data/old-db, with --adopt)",
		"job web: create",
		"refused: Permission denied",
		"not checked: the token may not write acl-policy",
		"reader: update (exists and no release owns it: taken over with --adopt)",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("the plan does not say %q:\n%s", want, out.String())
		}
	}
}

// A plan the servers would refuse a change of exits with 1, before the
// exit code 2 of a plan with changes.
func TestPlanResult(t *testing.T) {
	t.Parallel()

	release := func(c ...host.Change) rigger.ReleasePlan {
		return rigger.ReleasePlan{Release: host.ReleaseRef{Namespace: appsNamespace, Name: "db"}, Action: rigger.ActionInstall, Changes: c}
	}

	tests := []struct {
		name     string
		plan     *rigger.StackPlan
		expected int
	}{
		{name: "nothing to do", plan: &rigger.StackPlan{}, expected: exitOK},
		{name: "changes", plan: &rigger.StackPlan{Releases: []rigger.ReleasePlan{release(host.Change{Kind: resource.KindJob, Name: "db"})}}, expected: exitChanges},
		{
			name:     "refused",
			plan:     &rigger.StackPlan{Releases: []rigger.ReleasePlan{release(host.Change{Kind: resource.KindJob, Name: "db", Error: permissionDenied})}},
			expected: exitError,
		},
		{
			// A token that may only read plans (review of
			// fix/rigger-review-2026-12-01, item B6).
			name: "not checked",
			plan: &rigger.StackPlan{Releases: []rigger.ReleasePlan{release(host.Change{
				Kind: resource.KindJob, Name: "db", NotChecked: "the token may not write job",
			})}},
			expected: exitChanges,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var stderr bytes.Buffer

			a := &app{stderr: &stderr}
			if got := a.exitCode(planResult(tt.plan, false)); got != tt.expected {
				t.Errorf("exit code %d, want %d (%s)", got, tt.expected, stderr.String())
			}
		})
	}
}

// An argument is a path when it exists, starts with ./, ../ or /, or is
// absolute; else one that reads as an address is an address, also when its
// first part is a directory here (norca rigger install norca/redis beside a
// directory norca/, review 2026-12-01 round 2 C2); a path that is not there
// and no address is a missing directory, and nothing is fetched or sent.
// An install of an address goes to the servers, which fetch it: the
// cluster of NORCA_ADDR is asked, not the global registry.
func TestPathOrAddress(t *testing.T) {
	t.Setenv("RIGGER_CACHE_DIR", t.TempDir())
	t.Setenv("RIGGER_GLOBAL_REGISTRY", "https://registry.invalid/never-fetched")
	t.Setenv("NORCA_ADDR", "http://127.0.0.1:1")
	t.Chdir(writeTree(t, map[string]string{
		"stacks/platform/stack.hcl": "rigger {\n  name = \"p\"\n}\n",
		"norca/README.md":           "a directory named as a namespace\n",
	}))

	// noSuch is no directory here and no address.
	const noSuch = "stacks/no/such"

	tests := []struct {
		args []string
		// fetched is set for an argument taken as an address: the global
		// registry is asked for it, or the servers are.
		fetched bool
		// missing is what the error names, of a directory that is not there.
		missing string
	}{
		{args: []string{cmdInstall, "norca/redis", flagName, "x"}, fetched: true},
		{args: []string{cmdStack, cmdValidate, "norca/platform"}, fetched: true},
		{args: []string{cmdStack, cmdValidate, "stacks/nosuch"}, fetched: true},
		{args: []string{cmdInstall, "./norca/redis", flagName, "x"}, missing: "norca/redis"},
		{args: []string{cmdStack, cmdValidate, "./stacks/nosuch"}, missing: "stacks/nosuch"},
		{args: []string{cmdStack, cmdValidate, noSuch}, missing: noSuch},
		{args: []string{cmdInstall, noSuch, flagName, "x"}, missing: noSuch},
	}

	//nolint:paralleltest // the subtests share the environment and the working directory (t.Setenv, t.Chdir)
	for _, tt := range tests {
		t.Run(strings.Join(tt.args, " "), func(t *testing.T) {
			prog := Program{Name: "rigger"}
			if tt.args[0] == cmdInstall {
				prog = clusterProgram
			}

			var out, errOut bytes.Buffer

			code := RunProgram(t.Context(), prog, append([]string{flagLogLevel, levelOfTheTests}, tt.args...), &out, &errOut)
			stdout, stderr := out.String(), errOut.String()
			fetched := strings.Contains(stderr, "registry.invalid") || strings.Contains(stderr, "127.0.0.1:1")

			switch {
			case code != exitError:
				t.Errorf("exit %d, want an error", code)
			case fetched != tt.fetched:
				t.Errorf("fetched %v, want %v", fetched, tt.fetched)
			case !strings.Contains(filepath.ToSlash(stderr), tt.missing):
				t.Errorf("the error does not name %s", tt.missing)
			default:
				return
			}

			t.Logf("stdout:\n%s\nstderr:\n%s", stdout, stderr)
		})
	}
}

// A plan names the file of the values of the region it took, and a plan
// that took none names none.
func TestWritePlan_RegionValues(t *testing.T) {
	t.Parallel()

	for file, want := range map[string]bool{"regions/eu.vars.hcl": true, "": false} {
		var out bytes.Buffer
		if err := writePlan(&out, &rigger.StackPlan{Stack: siteStack, Region: "eu", RegionFile: file}, false, false); err != nil {
			t.Fatal(err)
		}

		if got := strings.Contains(out.String(), "Region values: regions/eu.vars.hcl\n"); got != want {
			t.Errorf("plan of the region file %q:\n%s", file, out.String())
		}

		if strings.Contains(out.String(), "Region values:") != want {
			t.Errorf("plan of the region file %q has a line of region values:\n%s", file, out.String())
		}
	}
}

// regionalFiles are the files of a stack in apps whose rigger block names
// the region named, none when it is empty: the variable replicas, 1 by
// default and 3 in regions/eu.vars.hcl, and the release web of a Variable
// of it.
func regionalFiles(named string) map[string]string {
	region := ""
	if named != "" {
		region = fmt.Sprintf("  region    = %q\n", named)
	}

	return map[string]string{
		stackFile: "rigger {\n  name      = \"regional\"\n" + region + "  namespace = \"apps\"\n}\n\n" +
			"module \"web\" {\n  source = \"./modules/web\"\n  values = { replicas = var.replicas }\n}\n",
		variablesFile:                 "variable \"replicas\" {\n  type    = number\n  default = 1\n}\n",
		"regions/eu.vars.hcl":         "replicas = 3\n",
		"modules/web/" + metadataFile: "module {\n  name    = \"web\"\n  version = \"1.0.0\"\n}\n",
		"modules/web/variables.hcl":   "variable \"replicas\" {\n  type = number\n}\n",
		"modules/web/web.var.hcl":     "variable \"web\" {\n  path = \"apps/web\"\n\n  items {\n    replicas = \"${var.replicas}\"\n  }\n}\n",
	}
}

// regionAPI is the API of a cluster whose servers are of the region agent
// (/v1/regions): it plans a stack on the servers, and answers what a plan
// here reads with no release and no secret, and the plan of a release with
// no change. The token of the commands holds no agent:read, so
// /v1/agent/self is refused. It records the region each request names, by
// path: none for the region of the servers.
type regionAPI struct {
	agent string

	mu      sync.Mutex
	regions map[string][]string
}

func (a *regionAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	a.regions[r.URL.Path] = append(a.regions[r.URL.Path], r.URL.Query().Get("region"))
	a.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")

	switch {
	case r.URL.Path == "/v1/regions":
		_, _ = fmt.Fprintf(w, `[%q]`, a.agent)
	case r.URL.Path == "/v1/agent/self":
		http.Error(w, "Permission denied", http.StatusForbidden)
	case r.URL.Path == "/v1/rigger/stack/plan":
		_, _ = w.Write([]byte(`{"Plan":{"stack":"regional","region":"eu","region_file":"regions/eu.vars.hcl","releases":[],"outputs":[]}}`))
	case r.URL.Path == "/v1/releases":
		_, _ = w.Write([]byte(`[]`))
	case strings.HasPrefix(r.URL.Path, "/v1/release/") && strings.HasSuffix(r.URL.Path, "/plan"):
		_, _ = w.Write([]byte(`{}`))
	default:
		http.NotFound(w, r)
	}
}

// requested are the regions the requests of the API named, of every path
// or, given one, of that path.
func (a *regionAPI) requested(paths ...string) []string {
	a.mu.Lock()
	defer a.mu.Unlock()

	var out []string

	for p, regions := range a.regions {
		if len(paths) == 0 || slices.Contains(paths, p) {
			out = append(out, regions...)
		}
	}

	return slices.Compact(slices.Sorted(slices.Values(out)))
}

// startRegionAPI serves a regionAPI of the region agent and points the
// environment of the commands at it, with NORCA_REGION env.
func startRegionAPI(t *testing.T, agent, env string) *regionAPI {
	t.Helper()

	fake := &regionAPI{agent: agent, regions: map[string][]string{}}

	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)

	t.Setenv("NORCA_ADDR", srv.URL)
	t.Setenv("NORCA_REGION", env)
	t.Setenv("NORCA_NAMESPACE", "")
	t.Setenv("RIGGER_CACHE_DIR", t.TempDir())

	return fake
}

// A stack command talks to the region the stack names, else to that of
// --region, else of NORCA_REGION, else to none: the agent the command talks
// to answers for its own region; never to global, unless one of them names
// it. That is the region of the request, whose servers evaluate the stack.
//
//nolint:paralleltest // the API and the region are of the environment (t.Setenv)
func TestStackCommand_RegionRouting(t *testing.T) {
	const agent = "agent-region"

	tests := []struct {
		name, named, flag, env string
		// want is the region the requests name.
		want string
	}{
		{name: "the stack names eu", named: "eu", flag: "us", env: "ap", want: "eu"},
		{name: "--region", flag: "us", env: "ap", want: "us"},
		{name: "NORCA_REGION", env: "ap", want: "ap"},
		{name: "none", want: ""},
	}

	logger := slog.New(slog.DiscardHandler)

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fake := startRegionAPI(t, agent, tt.env)
			dir := writeTree(t, regionalFiles(tt.named))

			var stdout, stderr bytes.Buffer
			if err := serverPlan(t.Context(), logger, &stdout, &stderr, &stackFlags{dir: dir, region: tt.flag}); err != nil {
				t.Fatalf("serverPlan() = %v\nstderr:\n%s", err, stderr.String())
			}

			if got := fake.requested("/v1/rigger/stack/plan"); !slices.Equal(got, []string{tt.want}) {
				t.Errorf("the plan went to the regions %q, want %q", got, tt.want)
			}

			if !strings.Contains(stdout.String(), "Region values: regions/eu.vars.hcl") {
				t.Errorf("the plan of the servers does not name their region file:\n%s", stdout.String())
			}
		})
	}
}

// stack vendor writes the modules of sources of a synced stack into it,
// rewrites their sources to the local copies and removes the lock file,
// which pins nothing any more; the stack then validates without the
// registry. Vendored again, it changes nothing: its digest is the same.
func TestStackCommand_Vendor(t *testing.T) {
	_, reg, _, _ := publishedRegistry(t)
	t.Setenv("RIGGER_GLOBAL_REGISTRY", reg)

	stack := writeTree(t, map[string]string{stackFile: "rigger {\n  name = \"greet\"\n}\n\nmodule \"hello\" {\n  source  = \"acme/greeter\"\n  version = \"~> 1.0\"\n}\n"})
	riggerRun(t, exitOK, []string{wroteLock}, "stack", "sync", stack)

	const local = "./vendor/modules/acme_greeter_1.0.0/modules/greeter"

	riggerRun(t, exitOK, []string{"vendored hello (acme/greeter 1.0.0) into " + local}, "stack", "vendor", stack)

	src, err := os.ReadFile(filepath.Join(stack, stackFile))
	if err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(string(src), `source = "`+local+`"`) || strings.Contains(string(src), "version") {
		t.Errorf("the vendored stack.hcl:\n%s", src)
	}

	if _, err := os.Stat(filepath.Join(stack, lockFile)); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the lock file of the vendored stack: %v", err)
	}

	digest := func() string {
		t.Helper()

		eng, err := offlineEngine(slog.New(slog.DiscardHandler))
		if err != nil {
			t.Fatal(err)
		}

		s, diags := eng.LoadStack(t.Context(), os.DirFS(stack), ".")
		if diags.HasErrors() {
			t.Fatal(diags)
		}

		d, err := s.Digest()
		if err != nil {
			t.Fatal(err)
		}

		return d
	}

	before := digest()

	riggerRun(t, exitOK, []string{"nothing to vendor"}, "stack", "vendor", stack)

	if after := digest(); after != before {
		t.Errorf("the digest of the stack vendored again is %s, was %s", after, before)
	}

	// Nothing is fetched any more.
	t.Setenv("RIGGER_GLOBAL_REGISTRY", filepath.Join(t.TempDir(), "none"))
	riggerRun(t, exitOK, []string{isValid}, "stack", "validate", stack)
}
