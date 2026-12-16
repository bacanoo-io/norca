// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	msgpackrpc "github.com/hashicorp/net-rpc-msgpackrpc"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	rigger "github.com/bacanoo-io/norca/rigger"
	"github.com/bacanoo-io/norca/rigger/fetch"
	"github.com/bacanoo-io/norca/rigger/index"
	"github.com/bacanoo-io/norca/rigger/sign"
	"github.com/bacanoo-io/norca/rigger/source"
)

// upsertAdmission writes an admission policy of one rule on the releases
// of the namespace default.
func (p *riggerPackageTest) upsertAdmission(name, expression, message string) {
	p.t.Helper()

	var out structs.GenericResponse
	must.NoError(p.t, p.r.s.RPC("AdmissionPolicy.UpsertAdmissionPolicies", &structs.AdmissionPolicyUpsertRequest{
		AdmissionPolicies: []*structs.AdmissionPolicy{{
			Name:  name,
			Match: &structs.AdmissionPolicyMatch{Namespaces: []string{"default"}, Resources: []string{structs.AdmissionResourceRelease}},
			Rules: []*structs.AdmissionPolicyRule{{Expression: expression, Message: message}},
		}},
		WriteRequest: structs.WriteRequest{Region: "global", AuthToken: p.r.token},
	}, &out))
}

// What the servers evaluate of a package is rendered by them, and an
// admission rule sees the sources they checked (release.sources): a rule
// that takes only signed sources of registries admits a stack of a signed
// module of the global registry and refuses one that also has a module of
// a git repository. A release a client renders has no sources: the rule
// refuses it.
func TestRiggerPackage_ServerRendered(t *testing.T) {
	ci.Parallel(t)

	p := newRiggerPackageTest(t)

	registryOnly := p.pack(redisStack, nil)
	withGit := p.pack(redisStack+"\nmodule \"web\" {\n  source = \""+p.modules.url()+"//modules/web\"\n}\n", nil)

	p.planReady(RiggerStackRequest{Files: registryOnly})

	p.upsertAdmission("server-rendered", "release.pack.serverRendered", "only packs the server rendered are allowed")
	p.upsertAdmission("signed-registries", `release.sources.all(s, s.kind == "registry" && s.signed)`,
		"only signed sources of registries are allowed")

	plan, err := p.plan(RiggerStackRequest{Files: registryOnly})
	must.NoError(t, err)
	must.NoError(t, plan.Plan.CheckRefused())

	plan, err = p.plan(RiggerStackRequest{Files: withGit})
	if err == nil {
		err = plan.Plan.CheckRefused()
	}

	must.ErrorContains(t, err, "only signed sources of registries are allowed")
	must.StrNotContains(t, err.Error(), "only packs the server rendered are allowed")

	var resp structs.ReleaseApplyResponse
	err = p.r.s.RPC("Release.Apply", &structs.ReleaseApplyRequest{
		Name:         "app",
		Pack:         &structs.ReleasePack{Name: "app", ServerRendered: true},
		Resources:    []*structs.ReleaseResource{{Type: structs.ReleaseResourceJob, Job: testReleaseJob("app")}},
		WriteRequest: structs.WriteRequest{Region: "global", Namespace: "default", AuthToken: p.r.token},
	}, &resp)
	must.Error(t, err, must.Sprint("a release a client renders has no sources a rule could admit"))
}

// The plain files of a stack are a local source of its releases: a rule
// that takes only signed sources of registries refuses a stack of plain
// files only and one of plain files beside a signed module of the global
// registry, and a trust of the stack that requires a signature refuses
// them as it refuses a local module.
func TestRiggerPackage_PlainFiles(t *testing.T) {
	ci.Parallel(t)

	p := newRiggerPackageTest(t)

	const site = "rigger {\n  name      = \"site\"\n  region    = \"global\"\n  namespace = \"default\"\n}\n"
	plain := fstest.MapFS{"s/cache.var.hcl": {Data: []byte(redisVariable)}}

	plainOnly := p.pack(site, plain)
	withRedis := p.pack(redisStack, plain)

	p.planReady(RiggerStackRequest{Files: plainOnly})
	p.upsertAdmission("signed-registries", `release.sources.all(s, s.kind == "registry" && s.signed)`,
		"only signed sources of registries are allowed")

	for name, archive := range map[string][]byte{"plain files only": plainOnly, "beside a signed module": withRedis} {
		plan, err := p.plan(RiggerStackRequest{Files: archive})
		if err == nil {
			err = plan.Plan.CheckRefused()
		}

		must.ErrorContains(t, err, "only signed sources of registries are allowed", must.Sprint(name))
	}

	trust := "  trust {\n    require_signature = true\n    public_keys = [<<EOT\n" + publicKey(t, p.key) + "EOT\n    ]\n  }\n"
	required := p.pack(strings.Replace(site, "rigger {\n", "rigger {\n"+trust, 1), plain)

	_, err := p.plan(RiggerStackRequest{Files: required})
	must.ErrorContains(t, err, "a local source cannot be signed")
}

// packFleet packs the region stack region, which takes the stack of the
// fleet two directories up as a local part. The fleet takes redis of the
// global registry, pinned by its own lock file, written by a sync in its
// directory.
func (p *riggerPackageTest) packFleet(region string) []byte {
	p.t.Helper()

	files := fstest.MapFS{
		"r/eu/stack.hcl": {Data: []byte(region)},
		"fleet/stack.hcl": {Data: []byte("rigger {\n  name = \"fleet\"\n}\n\n" +
			"module \"redis\" {\n  source  = \"norca/redis\"\n  version = \"0.4.3\"\n}\n")},
	}

	_, lock, diags := p.eng.SyncStack(p.t.Context(), files, "fleet", false)
	must.False(p.t, diags.HasErrors(), must.Sprint(diags))

	files["fleet/rigger.lock.hcl"] = &fstest.MapFile{Data: lock}

	pkg, diags := p.eng.Package(p.t.Context(), files, "r/eu")
	must.False(p.t, diags.HasErrors(), must.Sprint(diags))

	return pkg.Archive
}

// A region stack whose fleet part, local, takes a signed module of the
// global registry by its own lock file is taken where only signed sources
// of registries are, and under a trust of the stack that requires a
// signature: the module keeps its kind and its signature. Without the lock
// file of the part, or with a digest of it changed, it is refused.
func TestRiggerPackage_FleetPartLocksItsModules(t *testing.T) {
	ci.Parallel(t)

	p := newRiggerPackageTest(t)

	const region = "rigger {\n  name      = \"eu\"\n  region    = \"global\"\n  namespace = \"default\"\n}\n\n" +
		"part \"fleet\" {\n  source = \"../../fleet\"\n}\n"

	archive := p.packFleet(region)

	p.planReady(RiggerStackRequest{Files: archive})
	p.upsertAdmission("signed-registries", `release.sources.all(s, s.kind == "registry" && s.signed)`,
		"only signed sources of registries are allowed")

	trust := "  trust {\n    require_signature = true\n    public_keys = [<<EOT\n" + publicKey(t, p.key) + "EOT\n    ]\n  }\n"

	for name, archive := range map[string][]byte{
		"no trust":                          archive,
		"a trust that requires a signature": p.packFleet(strings.Replace(region, "rigger {\n", "rigger {\n"+trust, 1)),
	} {
		plan, err := p.plan(RiggerStackRequest{Files: archive})
		must.NoError(t, err, must.Sprint(name))
		must.NoError(t, plan.Plan.CheckRefused(), must.Sprint(name))
	}

	_, err := p.plan(RiggerStackRequest{Files: rewritePackage(t, archive, "fleet/rigger.lock.hcl", nil)})
	must.ErrorContains(t, err, `In the part "fleet": norca/redis has no entry in ../../fleet/rigger.lock.hcl`)
	must.ErrorContains(t, err, "run rigger stack sync in the part's directory (../../fleet)")

	_, data := packageFile(t, archive, "fleet/rigger.lock.hcl")
	lock := string(data)
	_, after, _ := strings.Cut(lock, "sha256:")
	digest, _, _ := strings.Cut(after, `"`)
	tampered := strings.Replace(lock, digest, strings.Repeat("0", len(digest)), 1)

	_, err = p.plan(RiggerStackRequest{Files: rewritePackage(t, archive, "fleet/rigger.lock.hcl", []byte(tampered))})
	must.ErrorContains(t, err, `In the part "fleet"`)
	must.ErrorContains(t, err, "is not what the lock file records")
}

// The kind of a source is the servers' to say: a module of a registry
// block of the stack is of a registry only when its repository is a
// registry the servers have, and of git otherwise, whatever the stack
// calls it.
func TestRiggerPackage_SourceKind(t *testing.T) {
	ci.Parallel(t)

	p := newRiggerPackageTest(t)

	stack := "rigger {\n  name      = \"site\"\n  region    = \"global\"\n  namespace = \"default\"\n\n" +
		"  registry \"acme\" {\n    source = \"" + p.modules.url() + "\"\n  }\n}\n\n" +
		"module \"web\" {\n  source  = \"acme/web\"\n  version = \"1.0.0\"\n}\n"
	archive := p.pack(stack, nil)

	p.planReady(RiggerStackRequest{Files: archive})
	p.upsertAdmission("registries", `release.sources.all(s, s.kind == "registry")`, "only sources of registries are allowed")

	plan, err := p.plan(RiggerStackRequest{Files: archive})
	if err == nil {
		err = plan.Plan.CheckRefused()
	}

	must.ErrorContains(t, err, "only sources of registries are allowed")

	p.syncedRegistry("mods", p.modules.url())

	plan, err = p.plan(RiggerStackRequest{Files: archive})
	must.NoError(t, err)
	must.NoError(t, plan.Plan.CheckRefused())
}

// A caller that may not read the registries learns of a version the index
// of the servers refuses only that it is refused: not the reason of the
// index. One that may read them learns the reason.
func TestRiggerPackage_RefusalWithoutRead(t *testing.T) {
	ci.Parallel(t)

	p := newRiggerPackageTest(t)
	archive := p.pack(redisStack, nil)

	p.planReady(RiggerStackRequest{Files: archive})

	const reason = "the cache leaks its keys"

	advisories, err := json.Marshal(index.Advisories{Advisories: []index.Advisory{{
		Kind: index.KindModule, Namespace: "norca", Name: "redis", Version: "0.4.3",
		Level: index.LevelBlocked, Reason: reason, Decision: "https://example.com/decisions/1",
	}}})
	must.NoError(t, err)

	p.list(p.key, map[string]string{redisKeyFile: publicKey(t, p.key), index.AdvisoriesFile: string(advisories)})

	_, err = p.r.sync(structs.RiggerGlobalRegistry)
	must.NoError(t, err)

	_, err = p.plan(RiggerStackRequest{Files: archive})
	must.ErrorContains(t, err, reason)

	planner := mock.CreatePolicyAndToken(t, p.r.s.State(), 1001, "planner",
		`namespace "default" { object "rigger.norca.io/Release" { capabilities = ["read"] } }`)
	p.r = p.r.as(planner.SecretID)

	_, err = p.plan(RiggerStackRequest{Files: archive})
	must.ErrorContains(t, err, "norca/redis 0.4.3: the global registry refuses the version")
	must.StrNotContains(t, err.Error(), reason)
}

// The sources the servers checked are kept with the revision, and a
// rollback to it is admitted by them: a rule on release.sources holds for
// a rollback to a revision of signed sources of registries and not for
// one to a revision of a git source, nor for one to a revision without
// sources, which presents none, as a direct apply.
func TestRelease_RollbackSources(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := newReleaseTestClient(t)
	defer cleanup()

	request := func(count int) *structs.ReleaseApplyRequest {
		job := testReleaseJob("app")
		job.TaskGroups[0].Count = count

		return &structs.ReleaseApplyRequest{
			Name:         "app",
			Pack:         &structs.ReleasePack{Name: "app"},
			Resources:    []*structs.ReleaseResource{{Type: structs.ReleaseResourceJob, Job: job}},
			WriteRequest: structs.WriteRequest{Region: "global", Namespace: "default", AuthToken: c.token},
		}
	}

	registry := []rigger.CheckedSource{{Release: "app", Kind: rigger.SourceRegistry, Source: "norca/redis", Version: "0.4.3", Signed: true}}
	git := []rigger.CheckedSource{{Release: "app", Kind: rigger.SourceGit, Source: "example.com/acme/modules//web", Version: "1.0.0"}}

	endpoint := NewReleaseEndpoint(c.srv, nil)
	for i, sources := range [][]rigger.CheckedSource{registry, git, nil} {
		var resp structs.ReleaseApplyResponse
		must.NoError(t, endpoint.applyInternal(request(i+1), &resp, true, sources, ""))
	}

	must.Nil(t, c.revision("default", "app", 3).Spec.Sources)

	must.Eq(t, []*structs.ReleaseSource{{Kind: rigger.SourceRegistry, Source: "norca/redis", Version: "0.4.3", Signed: true}},
		c.revision("default", "app", 1).Spec.Sources)

	var out structs.GenericResponse
	must.NoError(t, msgpackrpc.CallWithCodec(c.codec, "AdmissionPolicy.UpsertAdmissionPolicies", &structs.AdmissionPolicyUpsertRequest{
		AdmissionPolicies: []*structs.AdmissionPolicy{{
			Name:  "signed-registries",
			Match: &structs.AdmissionPolicyMatch{Namespaces: []string{"default"}, Resources: []string{structs.AdmissionResourceRelease}},
			Rules: []*structs.AdmissionPolicyRule{{
				Expression: `release.sources.all(s, s.kind == "registry" && s.signed)`, Message: "only signed sources of registries are allowed",
			}},
		}},
		WriteRequest: structs.WriteRequest{Region: "global", AuthToken: c.token},
	}, &out))

	resp, err := c.rollback("default", "app", 1)
	must.NoError(t, err)
	must.Eq(t, c.revision("default", "app", 1).Spec.Sources, c.revision("default", "app", resp.Release.Status.Revision).Spec.Sources)

	_, err = c.rollback("default", "app", 2)
	must.ErrorContains(t, err, "only signed sources of registries are allowed")

	_, err = c.rollback("default", "app", 3)
	must.ErrorContains(t, err, "no such key: sources")

	// A client that applies a release has no sources: the rule fails, and
	// the policy refuses it.
	_, err = c.apply("default", "app", request(4))
	must.ErrorContains(t, err, "release denied by admission control")
	must.ErrorContains(t, err, "no such key: sources")
}

// Without a good sync of the global registry the servers can't tell a
// version it blocks: they refuse a package with a source of the global
// registry until the registry is synced, and say so to a caller that may
// read the registries; another caller gets the refusal that names only the
// source.
func TestRiggerPackage_IndexNotSynced(t *testing.T) {
	ci.Parallel(t)

	p := newRiggerPackageTestUnsynced(t)
	archive := p.pack(redisStack, nil)

	must.Wait(t, wait.InitialSuccess(wait.ErrorFunc(p.r.s.releases.ensureKinds),
		wait.Timeout(30*time.Second), wait.Gap(100*time.Millisecond)))

	_, err := p.plan(RiggerStackRequest{Files: archive})
	must.ErrorContains(t, err, "the global registry has no good sync yet; run norca rigger registry sync global")

	planner := mock.CreatePolicyAndToken(t, p.r.s.State(), 1001, "planner",
		`namespace "default" { object "rigger.norca.io/Release" { capabilities = ["read"] } }`)
	root := p.r
	p.r = root.as(planner.SecretID)

	_, err = p.plan(RiggerStackRequest{Files: archive})
	must.ErrorContains(t, err, "norca/redis 0.4.3: the global registry refuses the version")
	must.StrNotContains(t, err.Error(), "not synced")

	p.r = root

	_, err = p.r.sync(structs.RiggerGlobalRegistry)
	must.NoError(t, err)

	plan, err := p.plan(RiggerStackRequest{Files: archive})
	must.NoError(t, err)
	must.NoError(t, plan.Plan.CheckRefused())
}

// A version of the global registry that the index of the servers does not
// list is refused, as a fetch of it by its name is: with what the index
// says to a caller that may read the registries, with the refusal that
// names only the source to another.
func TestRiggerPackage_Unlisted(t *testing.T) {
	ci.Parallel(t)

	p := newRiggerPackageTest(t)
	archive := p.pack(redisStack, nil)

	p.planReady(RiggerStackRequest{Files: archive})

	id, err := sign.KeyID(&p.key.PublicKey)
	must.NoError(t, err)

	sig, err := sign.Sign(p.key, p.digest, "redis", "0.4.2")
	must.NoError(t, err)

	// The index lists another version of the module only.
	entry, err := index.Marshal(index.Entry{Namespace: "norca", Name: "redis", Versions: []index.Version{{
		Version: "0.4.2", Repository: p.modules.url(), Path: "modules/redis", Tag: "redis/v0.4.3",
		Commit: p.commit.String(), Digest: p.digest,
		Signatures: []index.Signature{{KeyID: id, Signature: sig.Signature}}, Listed: "2026-12-15",
	}}})
	must.NoError(t, err)

	p.idx.commit(map[string]string{index.EntryPath(index.KindModule, "norca", "redis"): string(entry)})

	_, err = p.r.sync(structs.RiggerGlobalRegistry)
	must.NoError(t, err)

	_, err = p.plan(RiggerStackRequest{Files: archive})
	must.ErrorContains(t, err, "the global registry at its last sync lists no version 0.4.3 of norca/redis")

	planner := mock.CreatePolicyAndToken(t, p.r.s.State(), 1001, "planner",
		`namespace "default" { object "rigger.norca.io/Release" { capabilities = ["read"] } }`)
	p.r = p.r.as(planner.SecretID)

	_, err = p.plan(RiggerStackRequest{Files: archive})
	must.ErrorContains(t, err, "norca/redis 0.4.3: the global registry refuses the version")
	must.StrNotContains(t, err.Error(), "lists no version")
}

// webOfAcme is a stack of the module web of the registry acme, a git
// repository at the address repository.
func webOfAcme(repository string) string {
	return "rigger {\n  name      = \"site\"\n  region    = \"global\"\n  namespace = \"default\"\n\n" +
		"  registry \"acme\" {\n    source = \"" + repository + "\"\n  }\n}\n\n" +
		"module \"web\" {\n  source  = \"acme/web\"\n  version = \"1.0.0\"\n}\n"
}

// libNotes is a file of the module lib of webWithLibFiles.
const libNotes = "modules/lib/files/notes.txt"

// webWithLibFiles are the files of a module web that calls a local child
// module lib outside its directory.
var webWithLibFiles = map[string]string{
	"modules/web/metadata.hcl": "module {\n  name    = \"web\"\n  version = \"1.0.0\"\n}\n",
	"modules/web/modules.hcl":  "module \"lib\" {\n  source = \"../lib\"\n}\n",
	"modules/lib/metadata.hcl": "module {\n  name    = \"lib\"\n  version = \"0.1.0\"\n}\n",
	libNotes:                   "lib a\n",
}

// webWithLib is a repository of webWithLibFiles whose tag of web 1.0.0
// names their commit, which it returns.
func webWithLib(t *testing.T) (*gitRepo, plumbing.Hash) {
	t.Helper()

	repo := newGitRepo(t)
	commit := repo.commit(webWithLibFiles)
	repo.tag("web/v1.0.0", commit)

	return repo, commit
}

// packageFile is the content of the file of a package whose name ends in
// suffix, and its name.
func packageFile(t *testing.T, archive []byte, suffix string) (string, []byte) {
	t.Helper()

	gz, err := gzip.NewReader(bytes.NewReader(archive))
	must.NoError(t, err)

	tr := tar.NewReader(gz)

	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}

		must.NoError(t, err)

		if strings.HasSuffix(h.Name, suffix) {
			data, err := io.ReadAll(tr)
			must.NoError(t, err)

			return h.Name, data
		}
	}

	t.Fatalf("the package has no file %s", suffix)

	return "", nil
}

// A registered git repository without trusted keys vouches for a source of
// a package only by the copy of the servers: the files of the commit the
// lock file records as their copy has them are of a registry; files of
// another digest are refused; a commit the copy does not have leaves the
// source of git, and the package loads.
func TestRiggerPackage_RegistryCopy(t *testing.T) {
	ci.Parallel(t)

	only := func(p *riggerPackageTest, kind string) {
		p.upsertAdmission("kind", `release.sources.all(s, s.kind == "`+kind+`")`, "only sources of the kind "+kind+" are allowed")
	}

	t.Run("the copy has the commit", func(t *testing.T) {
		ci.Parallel(t)

		p := newRiggerPackageTest(t)
		archive := p.pack(webOfAcme(p.modules.url()), nil)

		p.planReady(RiggerStackRequest{Files: archive})
		p.syncedRegistry("mods", p.modules.url())
		only(p, rigger.SourceRegistry)

		plan, err := p.plan(RiggerStackRequest{Files: archive})
		must.NoError(t, err)
		must.NoError(t, plan.Plan.CheckRefused())
	})

	// A version tagged after the last sync of the registry is not of the
	// copy, though the repository (read in place here, as a mirror that
	// fetched it since would) has the tag: the server that synced would
	// not take it.
	t.Run("a tag made after the last sync", func(t *testing.T) {
		ci.Parallel(t)

		p := newRiggerPackageTest(t)
		archive := p.pack(webOfAcme(p.modules.url()), nil)

		p.planReady(RiggerStackRequest{Files: archive})
		p.syncedRegistry("mods", p.modules.url())
		only(p, rigger.SourceRegistry)

		plan, err := p.plan(RiggerStackRequest{Files: archive})
		must.NoError(t, err)
		must.NoError(t, plan.Plan.CheckRefused(), must.Sprint("the version of the sync"))

		later := p.modules.commit(map[string]string{"README.md": "after the sync\n"})
		must.NoError(t, p.modules.r.DeleteTag("web/v1.0.0"))
		p.modules.tag("web/v1.0.0", later)

		_, lock := packageFile(t, archive, "rigger.lock.hcl")
		archive = rewritePackage(t, archive, "rigger.lock.hcl", []byte(strings.ReplaceAll(string(lock), p.commit.String(), later.String())))

		plan, err = p.plan(RiggerStackRequest{Files: archive})
		if err == nil {
			err = plan.Plan.CheckRefused()
		}

		must.ErrorContains(t, err, "only sources of the kind registry are allowed")
	})

	t.Run("files of another digest", func(t *testing.T) {
		ci.Parallel(t)

		p := newRiggerPackageTest(t)
		archive := p.pack(webOfAcme(p.modules.url()), nil)

		p.planReady(RiggerStackRequest{Files: archive})
		p.syncedRegistry("mods", p.modules.url())

		name, data := packageFile(t, archive, "modules/web/web.var.hcl")
		changed := append(append([]byte{}, data...), []byte("\n# changed\n")...)

		old, err := p.eng.ModuleDigest(t.Context(), os.DirFS(p.modules.dir), "modules/web")
		must.NoError(t, err)

		now, err := p.eng.ModuleDigest(t.Context(), fstest.MapFS{
			"modules/web/metadata.hcl": {Data: []byte("module {\n  name    = \"web\"\n  version = \"1.0.0\"\n}\n")},
			"modules/web/web.var.hcl":  {Data: changed},
		}, "modules/web")
		must.NoError(t, err)

		// The files, the manifest and the lock file agree; the copy of the
		// servers does not.
		archive = rewritePackage(t, archive, name, changed)
		for _, file := range []string{rigger.PackageManifestFile, "rigger.lock.hcl"} {
			_, data := packageFile(t, archive, file)
			archive = rewritePackage(t, archive, file, []byte(strings.ReplaceAll(string(data), old, now)))
		}

		_, err = p.plan(RiggerStackRequest{Files: archive})
		must.ErrorContains(t, err, "module web: the files of acme/web 1.0.0 differ from the registry's copy at "+p.commit.String())
	})

	// The tag of the version names the commit of the copy, or the source
	// is of git: the mirror has every ref and keeps objects, and a commit
	// of it is not a version.
	for _, tt := range []struct {
		name   string
		change func(t *testing.T, p *riggerPackageTest, archive []byte) []byte
	}{
		{name: "a commit of a branch", change: func(t *testing.T, p *riggerPackageTest, archive []byte) []byte {
			// The same module at a commit no tag names.
			branch := p.modules.commit(map[string]string{"README.md": "a branch\n"})
			_, lock := packageFile(t, archive, "rigger.lock.hcl")

			return rewritePackage(t, archive, "rigger.lock.hcl", []byte(strings.ReplaceAll(string(lock), p.commit.String(), branch.String())))
		}},
		{name: "a withdrawn tag", change: func(t *testing.T, p *riggerPackageTest, archive []byte) []byte {
			must.NoError(t, p.modules.r.DeleteTag("web/v1.0.0"))

			return archive
		}},
		{name: "a moved tag", change: func(t *testing.T, p *riggerPackageTest, archive []byte) []byte {
			moved := p.modules.commit(map[string]string{"README.md": "moved\n"})
			must.NoError(t, p.modules.r.DeleteTag("web/v1.0.0"))
			p.modules.tag("web/v1.0.0", moved)

			return archive
		}},
		{name: "a tag of a tag", change: func(t *testing.T, p *riggerPackageTest, archive []byte) []byte {
			// A fetch of the version by its name takes no tag of a tag.
			tagger := &object.Signature{Name: "t", Email: "t@example.com", When: time.Unix(1700000000, 0)}

			must.NoError(t, p.modules.r.DeleteTag("web/v1.0.0"))
			inner, err := p.modules.r.CreateTag("web/inner", p.commit, &git.CreateTagOptions{Tagger: tagger, Message: "inner"})
			must.NoError(t, err)
			_, err = p.modules.r.CreateTag("web/v1.0.0", inner.Hash(), &git.CreateTagOptions{Tagger: tagger, Message: "outer"})
			must.NoError(t, err)

			return archive
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ci.Parallel(t)

			p := newRiggerPackageTest(t)
			archive := tt.change(t, p, p.pack(webOfAcme(p.modules.url()), nil))

			p.planReady(RiggerStackRequest{Files: p.pack(redisStack, nil)})
			p.syncedRegistry("mods", p.modules.url())
			only(p, rigger.SourceGit)

			plan, err := p.plan(RiggerStackRequest{Files: archive})
			must.NoError(t, err)
			must.NoError(t, plan.Plan.CheckRefused())
		})
	}

	// A module may call a local child outside its directory: the copy
	// has every directory of the commit the module reads, as a fetch of
	// the version by its name has them, and a byte of the child that
	// differs from it is refused.
	t.Run("a child outside the directory", func(t *testing.T) {
		ci.Parallel(t)

		p := newRiggerPackageTest(t)
		lib, _ := webWithLib(t)
		archive := p.pack(webOfAcme(lib.url()), nil)

		p.planReady(RiggerStackRequest{Files: p.pack(redisStack, nil)})
		p.syncedRegistry("mods", lib.url())
		only(p, rigger.SourceRegistry)

		plan, err := p.plan(RiggerStackRequest{Files: archive})
		must.NoError(t, err)
		must.NoError(t, plan.Plan.CheckRefused())
	})

	t.Run("a child of another digest", func(t *testing.T) {
		ci.Parallel(t)

		p := newRiggerPackageTest(t)
		lib, commit := webWithLib(t)
		archive := p.pack(webOfAcme(lib.url()), nil)

		p.planReady(RiggerStackRequest{Files: p.pack(redisStack, nil)})
		p.syncedRegistry("mods", lib.url())

		name, data := packageFile(t, archive, libNotes)
		changed := bytes.Replace(data, []byte("a"), []byte("b"), 1)

		old, err := p.eng.ModuleDigest(t.Context(), os.DirFS(lib.dir), "modules/web")
		must.NoError(t, err)

		files := fstest.MapFS{}
		for file, content := range webWithLibFiles {
			files[file] = &fstest.MapFile{Data: []byte(content)}
		}

		files[libNotes] = &fstest.MapFile{Data: changed}

		now, err := p.eng.ModuleDigest(t.Context(), files, "modules/web")
		must.NoError(t, err)
		must.NotEq(t, old, now)

		// The files, the manifest and the lock file agree; the copy of the
		// servers does not.
		archive = rewritePackage(t, archive, name, changed)
		for _, file := range []string{rigger.PackageManifestFile, "rigger.lock.hcl"} {
			_, data := packageFile(t, archive, file)
			archive = rewritePackage(t, archive, file, []byte(strings.ReplaceAll(string(data), old, now)))
		}

		_, err = p.plan(RiggerStackRequest{Files: archive})
		must.ErrorContains(t, err, "module web: the files of acme/web 1.0.0 differ from the registry's copy at "+commit.String())
	})

	t.Run("the copy lacks the commit", func(t *testing.T) {
		ci.Parallel(t)

		p := newRiggerPackageTest(t)
		other := newGitRepo(t)
		tagged := other.commit(map[string]string{
			"modules/web/metadata.hcl": "module {\n  name    = \"web\"\n  version = \"1.0.0\"\n}\n",
		})
		other.tag("web/v1.0.0", tagged)

		archive := p.pack(webOfAcme(other.url()), nil)

		// The repository at the address now has another history: the
		// commit the lock file records is not in it.
		must.NoError(t, os.RemoveAll(other.dir))
		r, err := git.PlainInit(other.dir, false)
		must.NoError(t, err)
		other.r = r
		other.commit(map[string]string{"README.md": "another history\n"})

		p.planReady(RiggerStackRequest{Files: p.pack(redisStack, nil)})
		p.syncedRegistry("mods", other.url())
		only(p, rigger.SourceGit)

		plan, err := p.plan(RiggerStackRequest{Files: archive})
		must.NoError(t, err)
		must.NoError(t, plan.Plan.CheckRefused())
	})
}

// A request checks at most riggerMaxCopyChecks sources by the copy of the
// servers: a source past it is of git, and the request is told of the cap
// once.
func TestRiggerSources_CopyCheckCap(t *testing.T) {
	ci.Parallel(t)

	const repository = "example.com/acme/modules"

	src := &riggerSources{
		repos:      map[string][]*RiggerRegistry{fetch.CanonicalRepository(repository): {{}}},
		copyChecks: riggerMaxCopyChecks,
	}

	req := source.Request{
		Kind: source.KindGit, Source: "acme/web", Repository: repository, Path: "modules/web", TagPrefix: "web/v",
		Version: "1.0.0", Commit: "0123456789abcdef0123456789abcdef01234567",
	}

	for range 2 {
		trust, err := src.PackageTrust(t.Context(), req)
		must.NoError(t, err)
		must.False(t, trust.Registry)
		must.Nil(t, trust.Copy)
	}

	warnings := src.sourceWarnings()
	must.Len(t, 1, warnings)
	must.StrContains(t, warnings[0], "at most 64 sources of git registries")
}
