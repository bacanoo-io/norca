// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package rigger_test

import (
	"context"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	rigger "github.com/bacanoo-io/norca/rigger"
	"github.com/bacanoo-io/norca/rigger/host"
	"github.com/bacanoo-io/norca/rigger/resource"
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

part "data" {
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

	tree := dataInItsNamespace(true)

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

	// In the namespace of the part the secret of the generated values names
	// the namespace of the stack too: two stacks of one name in two
	// namespaces may each have the part (review of fix/rigger-review-2026-12-01, item B1).
	const (
		generated     = "rigger/stacks/site/generated"
		partGenerated = "rigger/stacks/default/site/generated"
	)

	pw := cluster.secrets[secretKey("data", partGenerated)]["data-pw"].Reveal()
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

// dataInItsNamespace is publishedData whose stack names the namespace data;
// with secret, its secrets.hcl has the secret admin of its generated pw.
func dataInItsNamespace(secret bool) fstest.MapFS {
	tree := publishedData()
	tree["stacks/data/stack.hcl"] = &fstest.MapFile{Data: []byte(strings.Replace(string(tree["stacks/data/stack.hcl"].Data),
		"rigger {\n  name = \"data\"\n", "rigger {\n  name      = \"data\"\n  namespace = \"data\"\n", 1))}

	if secret {
		tree["stacks/data/secrets.hcl"] = &fstest.MapFile{Data: []byte("secret \"admin\" {\n  items = { password = \"!generate:pw\" }\n}\n")}
	}

	return tree
}

// syncedStack is the files of a stack with the lock file its sync writes.
func syncedStack(t *testing.T, e *rigger.Engine, stack string) fstest.MapFS {
	t.Helper()

	files := stackFiles(stack)

	_, lock, diags := e.SyncStack(t.Context(), files, "s", false)
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	files["s/rigger.lock.hcl"] = &fstest.MapFile{Data: lock}

	return files
}

// siteIn is siteStack in another namespace, its part named part.
func siteIn(namespace, part string) string {
	s := strings.Replace(siteStack, "name = \"site\"\n", "name      = \"site\"\n  namespace = \""+namespace+"\"\n", 1)
	s = strings.Replace(s, "part \"data\"", "part \""+part+"\"", 1)

	return strings.Replace(s, "stack.data.service", "stack."+part+".service", 1)
}

// Two stacks of one name in two namespaces, each with the part data in its
// namespace data, do not share its generated values: the stack site of the
// namespace other generates a password of its own instead of reading that
// of the stack site of default (review of fix/rigger-review-2026-12-01, item
// B1).
func TestStack_PartGeneratedValuesOfItsStack(t *testing.T) {
	t.Parallel()

	cluster := newFakeCluster()

	e, err := rigger.New(rigger.WithReleases(cluster), rigger.WithSecrets(cluster), rigger.WithLogger(slog.New(slog.DiscardHandler)),
		rigger.WithFetcher(repoFetcher{tree: dataInItsNamespace(false), version: publishedVersion}))
	if err != nil {
		t.Fatal(err)
	}

	if _, diags := e.ApplyStack(t.Context(), planOf(t, e, syncedStack(t, e, siteStack), nil), rigger.ApplyOptions{}); diags.HasErrors() {
		t.Fatal(diags)
	}

	other := planOf(t, e, syncedStack(t, e, siteIn("other", "data")), nil)
	if !slices.Contains(other.Generate, "data-pw") {
		t.Errorf("the stack other/site generates %v: it reads the password data-pw of the stack default/site", other.Generate)
	}
}

// The generated values of a part that names its own namespace were kept in
// the namespace of the stack before (<part>-<name> in
// rigger/stacks/<stack>/generated): a plan reads them there when its own
// place has none, and the apply carries them over, instead of generating
// another password for a database that has the old one (review of
// fix/rigger-review-2026-12-01, item B2).
func TestStack_PartGeneratedValuesOfBefore(t *testing.T) {
	t.Parallel()

	cluster := newFakeCluster()
	cluster.secrets[secretKey(defaultKey, "rigger/stacks/site/generated")] = map[string]host.Sensitive{
		"data-pw": host.NewSensitive("of before"), "db": host.NewSensitive("of the stack"),
	}

	e, err := rigger.New(rigger.WithReleases(cluster), rigger.WithSecrets(cluster), rigger.WithLogger(slog.New(slog.DiscardHandler)),
		rigger.WithFetcher(repoFetcher{tree: dataInItsNamespace(true), version: publishedVersion}))
	if err != nil {
		t.Fatal(err)
	}

	files := syncedStack(t, e, siteStack)

	plan := planOf(t, e, files, nil)
	if len(plan.Generate) != 0 {
		t.Errorf("the plan generates %v, want the values of before", plan.Generate)
	}

	// The values live in the namespace of the part: their secret is there.
	if got, want := plan.GeneratedSecrets(), []rigger.SecretRef{{Namespace: dataNamespace, Path: "rigger/stacks/default/site/generated"}}; !slices.ContainsFunc(got, func(r rigger.SecretRef) bool { return r == want[0] }) {
		t.Errorf("the secrets of the generated values are %v, want %v among them", got, want)
	}

	if _, diags := e.ApplyStack(t.Context(), plan, rigger.ApplyOptions{}); diags.HasErrors() {
		t.Fatal(diags)
	}

	db := cluster.releases[host.ReleaseRef{Namespace: "data", Name: "data-db"}]
	if len(db) != 1 || db[0].Secrets[host.SecretsKey(resource.KindVariable, "db")]["password"].Reveal() != "of before" {
		t.Errorf("the release data-db was applied without the password of before")
	}

	if got := cluster.secrets[secretKey("data", "admin")]["password"].Reveal(); got != "of before" {
		t.Errorf("the secret data/admin holds %q, want the password of before", got)
	}

	if got := cluster.secrets[secretKey("data", "rigger/stacks/default/site/generated")]["data-pw"].Reveal(); got != "of before" {
		t.Errorf("the apply carried %q over into the namespace of the part, want the password of before", got)
	}

	if again := planOf(t, e, files, nil); again.HasChanges(false) {
		t.Errorf("a plan after the apply has changes: %s, generate %v, secrets %+v", actions(again), again.Generate, again.Secrets)
	}
}

// A secret of a part that another stack holds is refused at the plan, with
// the stack that holds it: the stack site of the namespace other would
// write, or keep, the secret admin of the namespace data that the stack
// site of default made (review of fix/rigger-review-2026-12-01, item B1).
// Adopt does not take a secret over.
func TestStack_PartSecretOfAnotherStack(t *testing.T) {
	t.Parallel()

	cluster := newFakeCluster()

	e, err := rigger.New(rigger.WithReleases(cluster), rigger.WithSecrets(cluster), rigger.WithLogger(slog.New(slog.DiscardHandler)),
		rigger.WithFetcher(repoFetcher{tree: dataInItsNamespace(true), version: publishedVersion}))
	if err != nil {
		t.Fatal(err)
	}

	if _, diags := e.ApplyStack(t.Context(), planOf(t, e, syncedStack(t, e, siteStack), nil), rigger.ApplyOptions{}); diags.HasErrors() {
		t.Fatal(diags)
	}

	before := maps.Clone(cluster.secrets)

	s, diags := e.LoadStack(t.Context(), syncedStack(t, e, siteIn("other", "store")), "s")
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	plan, diags := e.PlanStack(t.Context(), s, nil)
	if !diags.HasErrors() {
		t.Fatalf("plan of other/site plans the secrets %+v; want it refused: the secret data/admin is of the stack default/site", plan.Secrets)
	}

	if !strings.Contains(diags.Error(), "default/site") || !strings.Contains(diags.Error(), "data/admin") {
		t.Errorf("plan of other/site = %v; want it to name the secret data/admin and the stack default/site", diags)
	}

	if !maps.EqualFunc(before, cluster.secrets, func(a, b map[string]host.Sensitive) bool { return len(a) == len(b) }) {
		t.Errorf("the plan wrote secrets")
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
