// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package rigger_test

import (
	"context"
	"log/slog"
	"strings"
	"testing"
	"testing/fstest"

	rigger "github.com/bacanoo-io/norca/rigger"
	"github.com/bacanoo-io/norca/rigger/host"
	"github.com/bacanoo-io/norca/rigger/source"
)

// defaultKey is the attribute and the key of a default.
const defaultKey = "default"

// repoFetcher serves one tagged version of a repository tree: every git
// request reads the tree.
type repoFetcher struct {
	tree    fstest.MapFS
	version string
}

const partCommit = "0123456789abcdef0123456789abcdef01234567"

func (f repoFetcher) Versions(_ context.Context, req source.Request) ([]source.Available, error) {
	return []source.Available{{Version: f.version, Ref: req.TagPrefix + f.version, Commit: partCommit}}, nil
}

func (f repoFetcher) Fetch(_ context.Context, req source.Request) (source.Fetched, error) {
	return source.Fetched{
		FS: f.tree, Dir: req.Path,
		Origin: source.Origin{Source: req.Source, Version: req.Version, Ref: req.TagPrefix + req.Version, Commit: partCommit},
	}, nil
}

// publishedVersion is the version of what the test repositories publish.
const publishedVersion = "1.0.0"

// publishedData is a repository with the published stack data 1.0.0: a
// database of its own module, its service as an output.
func publishedData() fstest.MapFS {
	files := stackFiles("")
	tree := fstest.MapFS{
		"stacks/data/metadata.hcl":  {Data: []byte("stack {\n  name    = \"data\"\n  version = \"1.0.0\"\n}\n")},
		"stacks/data/stack.hcl":     {Data: []byte("rigger {\n  name = \"data\"\n}\n\nmodule \"db\" {\n  source = \"./modules/db\"\n  values = { size = var.size, password = \"!generate:pw\" }\n}\n")},
		"stacks/data/variables.hcl": {Data: []byte("variable \"size\" {\n  default = 1\n}\n")},
		"stacks/data/outputs.hcl":   {Data: []byte("output \"service\" {\n  value = module.db.service\n}\n")},
	}

	for name, f := range files {
		if rest, ok := strings.CutPrefix(name, "s/modules/db/"); ok {
			tree["stacks/data/modules/db/"+rest] = f
		}
	}

	return tree
}

// siteStack is a local stack over the part data.
const siteStack = `rigger {
  name = "site"

  registry "acme" {
    source = "github.com/acme/rigger"
  }
}

stack "data" {
  source  = "acme/data"
  version = "~> 1.0"
  values  = { size = 2 }
}

module "app" {
  source = "./modules/app"
  values = { db = stack.data.service }
}
`

func TestStack_Parts(t *testing.T) {
	t.Parallel()

	cluster := newFakeCluster()

	e, err := rigger.New(rigger.WithReleases(cluster), rigger.WithSecrets(cluster), rigger.WithLogger(slog.New(slog.DiscardHandler)),
		rigger.WithFetcher(repoFetcher{tree: publishedData(), version: publishedVersion}))
	if err != nil {
		t.Fatal(err)
	}

	files := stackFiles(siteStack)
	files["s/outputs.hcl"] = &fstest.MapFile{Data: []byte("output \"db\" {\n  value = stack.data.service\n}\n")}

	_, lock, diags := e.SyncStack(t.Context(), files, "s", false)
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	for _, want := range []string{`stack "acme/data"`, `version    = "1.0.0"`, `path       = "stacks/data"`, `digest`} {
		if !strings.Contains(string(lock), want) {
			t.Fatalf("lock does not hold %s:\n%s", want, lock)
		}
	}

	files["s/rigger.lock.hcl"] = &fstest.MapFile{Data: lock}

	plan := planOf(t, e, files, nil)

	if got := actions(plan); got != "data-db:install app:install" {
		t.Fatalf("actions = %s", got)
	}

	if deps := plan.Releases[1].DependsOn; len(deps) != 1 || deps[0] != "data-db" {
		t.Fatalf("app depends on %v", deps)
	}

	if len(plan.Generate) != 2 || plan.Generate[0] != "data-pw" {
		t.Fatalf("generate = %v", plan.Generate)
	}

	if len(plan.Outputs) != 1 || string(plan.Outputs[0].Value) != `"data-db-svc"` {
		t.Fatalf("outputs = %+v", plan.Outputs)
	}

	// The part is pinned: other content than the lock records is refused.
	tampered := publishedData()
	tampered["stacks/data/outputs.hcl"] = &fstest.MapFile{Data: []byte("output \"service\" {\n  value = \"x\"\n}\n")}

	e2, _ := rigger.New(rigger.WithLogger(slog.New(slog.DiscardHandler)), rigger.WithFetcher(repoFetcher{tree: tampered, version: publishedVersion}))
	if _, diags := e2.LoadStack(t.Context(), files, "s"); !strings.Contains(diags.Error(), "is not what the lock file records") {
		t.Fatalf("a changed part: %v", diags)
	}
}

// The values of a part may be sensitive as a whole, as those of a release.
func TestPlanStack_SensitivePartValues(t *testing.T) {
	t.Parallel()

	noPanic(t, func() {
		f := newFakeCluster()

		e, err := rigger.New(rigger.WithReleases(f), rigger.WithSecrets(f), rigger.WithLogger(slog.New(slog.DiscardHandler)),
			rigger.WithFetcher(repoFetcher{tree: publishedData(), version: publishedVersion}))
		if err != nil {
			t.Fatal(err)
		}

		files := stackFiles(strings.Replace(siteStack, "values  = { size = 2 }", "values  = var.part", 1))
		files["s/variables.hcl"] = &fstest.MapFile{Data: []byte(
			"variable \"size\" {\n  default = 1\n}\n\nvariable \"part\" {\n  sensitive = true\n  default   = { size = 2 }\n}\n")}

		_, lock, diags := e.SyncStack(t.Context(), files, "s", false)
		if diags.HasErrors() {
			t.Fatal(diags)
		}

		files["s/rigger.lock.hcl"] = &fstest.MapFile{Data: lock}

		if got := actions(planOf(t, e, files, nil)); got != "data-db:install app:install" {
			t.Errorf("actions = %s", got)
		}
	})
}

// The secrets and generated values of a part that names its namespace live
// in it, as when the part is applied on its own: the stack site (namespace
// default) writes the secret admin and the generated value data-pw of its
// part data into the namespace data, its own into default (review
// 2026-11-28 R16, decided 2026-12-01). A plan after the apply reads them
// there and has nothing to do.
func TestStack_PartSecretsInItsNamespace(t *testing.T) {
	t.Parallel()

	tree := publishedData()
	tree["stacks/data/stack.hcl"] = &fstest.MapFile{Data: []byte(strings.Replace(string(tree["stacks/data/stack.hcl"].Data),
		"rigger {\n  name = \"data\"\n", "rigger {\n  name      = \"data\"\n  namespace = \"data\"\n", 1))}
	tree["stacks/data/secrets.hcl"] = &fstest.MapFile{Data: []byte("secret \"admin\" {\n  items = { password = \"!generate:pw\" }\n}\n")}

	cluster := newFakeCluster()

	e, err := rigger.New(rigger.WithReleases(cluster), rigger.WithSecrets(cluster), rigger.WithLogger(slog.New(slog.DiscardHandler)),
		rigger.WithFetcher(repoFetcher{tree: tree, version: publishedVersion}))
	if err != nil {
		t.Fatal(err)
	}

	files := stackFiles(siteStack)

	_, lock, diags := e.SyncStack(t.Context(), files, "s", false)
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	files["s/rigger.lock.hcl"] = &fstest.MapFile{Data: lock}

	plan := planOf(t, e, files, nil)
	if _, diags := e.ApplyStack(t.Context(), plan, rigger.ApplyOptions{}); diags.HasErrors() {
		t.Fatal(diags)
	}

	const generated = "rigger/stacks/site/generated"

	pw := cluster.secrets[secretKey("data", generated)]["data-pw"].Reveal()
	if len(pw) != 32 || cluster.secrets[secretKey("data", "admin")]["password"].Reveal() != pw {
		t.Errorf("namespace data: generated %q, secret admin %v; want one value in both", pw, cluster.secrets[secretKey("data", "admin")])
	}

	if _, ok := cluster.secrets[secretKey(defaultKey, generated)]["data-pw"]; ok {
		t.Error("the generated value of the part is in the namespace of the stack")
	}

	if _, ok := cluster.secrets[secretKey(defaultKey, generated)]["db"]; !ok {
		t.Error("the generated value of the stack is not in its namespace")
	}

	again := planOf(t, e, files, nil)
	if got := actions(again); again.HasChanges(false) || len(again.Generate) != 0 {
		t.Errorf("plan after the apply = %s, generate %v, secrets %+v; want nothing to do", got, again.Generate, again.Secrets)
	}

	for _, s := range again.Secrets {
		if want := map[string]string{"admin": "data", "apps/db": defaultKey}[s.Path]; s.Namespace != want {
			t.Errorf("the secret %s is planned in the namespace %q, want %q", s.Path, s.Namespace, want)
		}
	}
}

// A release of a module of the part's own directory records the commit the
// part was fetched at, which its lock pins; the stack's own modules record
// the commit of the stack (review 2026-11-28 R37).
func TestStack_PartReleaseCommit(t *testing.T) {
	t.Parallel()

	cluster := newFakeCluster()

	e, err := rigger.New(rigger.WithReleases(cluster), rigger.WithSecrets(cluster), rigger.WithLogger(slog.New(slog.DiscardHandler)),
		rigger.WithFetcher(repoFetcher{tree: publishedData(), version: publishedVersion}))
	if err != nil {
		t.Fatal(err)
	}

	files := stackFiles(siteStack)

	_, lock, diags := e.SyncStack(t.Context(), files, "s", false)
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	files["s/rigger.lock.hcl"] = &fstest.MapFile{Data: lock}

	s, diags := e.LoadStack(t.Context(), files, "s")
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	stackCommit := strings.Repeat("1", 40)
	s.SetCommit(stackCommit)

	plan, diags := e.PlanStack(t.Context(), s, nil)
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	if _, diags := e.ApplyStack(t.Context(), plan, rigger.ApplyOptions{}); diags.HasErrors() {
		t.Fatal(diags)
	}

	for name, want := range map[string]string{"data-db": partCommit, appRelease: stackCommit} {
		reqs := cluster.releases[host.ReleaseRef{Namespace: defaultKey, Name: name}]
		if len(reqs) != 1 || reqs[0].Module.Commit != want {
			t.Errorf("the release %s records %+v, want the commit %s", name, reqs, want)
		}
	}
}

// The generated value pw of the part data is data-pw; a stack that
// generates data-pw itself would share one value with it, so a validation
// refuses it (review 2026-11-28 R35, decided 2026-12-01: the separator
// stays -).
func TestValidateStack_PartGeneratedNameCollision(t *testing.T) {
	t.Parallel()

	e, err := rigger.New(rigger.WithLogger(slog.New(slog.DiscardHandler)),
		rigger.WithFetcher(repoFetcher{tree: publishedData(), version: publishedVersion}))
	if err != nil {
		t.Fatal(err)
	}

	files := stackFiles(siteStack)

	_, lock, diags := e.SyncStack(t.Context(), files, "s", false)
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	files["s/rigger.lock.hcl"] = &fstest.MapFile{Data: lock}

	for _, tt := range []struct {
		name, generated, expected string
	}{
		{name: "a name of its own", generated: "data-pwd"},
		{name: "the name of the part's value", generated: "data-pw", expected: "Generated value used twice"},
	} {
		files["s/secrets.hcl"] = &fstest.MapFile{Data: []byte("secret \"apps/db\" {\n  items = { password = \"!generate:" + tt.generated + "\" }\n}\n")}

		s, diags := e.LoadStack(t.Context(), files, "s")
		if diags.HasErrors() {
			t.Fatal(diags)
		}

		diags = e.ValidateStack(t.Context(), s, nil)

		switch {
		case tt.expected == "" && diags.HasErrors():
			t.Errorf("%s: %v, want none", tt.name, diags)
		case tt.expected != "" && !strings.Contains(diags.Error(), tt.expected):
			t.Errorf("%s: %v, want %q", tt.name, diags, tt.expected)
		}
	}
}
