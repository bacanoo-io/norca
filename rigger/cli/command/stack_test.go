// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package command

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"strings"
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
// resource is taken from, what the apply takes over, and why they would
// refuse a change.
func TestWritePlan_ServerNotes(t *testing.T) {
	t.Parallel()

	plan := &rigger.StackPlan{Stack: siteStack, Region: "eu", Releases: []rigger.ReleasePlan{{
		Release: host.ReleaseRef{Namespace: appsNamespace, Name: "db"}, Action: rigger.ActionInstall, TakesOver: "the stack apps/shop; resources no release owns: namespace/team",
		Module:   host.ModuleRef{Name: "db", Version: bundledVersion},
		Warnings: []string{`the namespace "data" does not exist yet: its resources are not checked`},
		Changes: []host.Change{
			{Kind: resource.KindJob, Namespace: "data", Name: "db", Action: host.ActionUpdate, Owner: "data/old-db"},
			{Kind: resource.KindJob, Namespace: appsNamespace, Name: riggerRelease, Action: host.ActionCreate, Error: permissionDenied},
			{Kind: resource.KindACLPolicy, Name: "db-read", Action: host.ActionCreate, NotChecked: "the token may not write acl-policy"},
		},
	}}}

	var out bytes.Buffer
	if err := writePlan(&out, plan, false, true); err != nil {
		t.Fatal(err)
	}

	for _, want := range []string{
		`warning: the namespace "data" does not exist yet`,
		"install (takes over: the stack apps/shop; resources no release owns: namespace/team; with --adopt)",
		"job db in data: update (taken over from release data/old-db, with --adopt)",
		"job web: create",
		"refused: Permission denied",
		"not checked: the token may not write acl-policy",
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

// stack apply --json writes one document, also when the servers would
// refuse a change and nothing is applied: the plan, with the lines that
// are refused, and no outcomes. Otherwise the document comes after the
// apply, and the plan is written before it only as text or by stack plan.
func TestWriteStackPlan(t *testing.T) {
	t.Parallel()

	refused := &rigger.StackPlan{Stack: siteStack, Region: "eu", Releases: []rigger.ReleasePlan{{
		Release: host.ReleaseRef{Namespace: appsNamespace, Name: "db"}, Action: rigger.ActionInstall,
		Changes: []host.Change{{Kind: resource.KindJob, Name: "db", Action: host.ActionCreate, Error: permissionDenied}},
	}}}
	accepted := &rigger.StackPlan{Stack: siteStack, Region: "eu"}

	tests := []struct {
		name     string
		plan     *rigger.StackPlan
		json     bool
		apply    bool
		expected []string
	}{
		{name: "apply --json refused", plan: refused, json: true, apply: true, expected: []string{`"plan"`, `"outcomes": []`, permissionDenied}},
		{name: "apply --json accepted", plan: accepted, json: true, apply: true},
		{name: "plan --json", plan: refused, json: true, expected: []string{`"stack": "site"`, permissionDenied}},
		{name: "apply", plan: refused, apply: true, expected: []string{"stack site, region eu", "refused: Permission denied"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var out bytes.Buffer
			if err := writeStackPlan(&out, tt.plan, &stackFlags{json: tt.json}, tt.apply); err != nil {
				t.Fatal(err)
			}

			if len(tt.expected) == 0 && out.Len() != 0 {
				t.Errorf("wrote %q, want nothing before the apply", out.String())
			}

			for _, want := range tt.expected {
				if !strings.Contains(out.String(), want) {
					t.Errorf("the output does not have %q:\n%s", want, out.String())
				}
			}

			if tt.json && out.Len() > 0 {
				dec := json.NewDecoder(&out)

				var doc map[string]any
				if err := dec.Decode(&doc); err != nil || dec.More() {
					t.Errorf("not one JSON document (%v)", err)
				}
			}
		})
	}
}

// An argument is a path when it exists, starts with ./, ../ or /, or is
// absolute; else one that reads as an address is an address, also when its
// first part is a directory here (rigger install norca/redis beside a
// directory norca/, review 2026-12-01 round 2 C2); a path that is not there
// and no address is a missing directory, and nothing is fetched.
func TestPathOrAddress(t *testing.T) {
	t.Setenv("RIGGER_CACHE_DIR", t.TempDir())
	t.Setenv("RIGGER_GLOBAL_REGISTRY", "https://registry.invalid/never-fetched")
	t.Setenv("NORCA_ADDR", "http://127.0.0.1:1")
	t.Setenv(serverEnv, "")
	t.Chdir(writeTree(t, map[string]string{
		"stacks/platform/stack.hcl": "rigger {\n  name = \"p\"\n}\n",
		"norca/README.md":           "a directory named as a namespace\n",
	}))

	// noSuch is no directory here and no address.
	const noSuch = "stacks/no/such"

	tests := []struct {
		args []string
		// fetched is set for an argument taken as an address: the global
		// registry is asked for it.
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
			code, stdout, stderr := riggerRunAll(t, tt.args...)
			fetched := strings.Contains(stderr, "registry.invalid")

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
