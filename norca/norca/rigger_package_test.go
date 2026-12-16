// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/ecdsa"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path"
	"path/filepath"
	"testing"
	"testing/fstest"
	"time"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	rigger "github.com/bacanoo-io/norca/rigger"
	"github.com/bacanoo-io/norca/rigger/fetch"
	"github.com/bacanoo-io/norca/rigger/index"
	"github.com/bacanoo-io/norca/rigger/sign"
)

// riggerPackageTest is a server with ACLs whose global registry lists the
// module norca/redis 0.4.3, signed by the key of its namespace, from a
// repository that also holds the module web at 1.0.0; and the engine of a
// client that packs stacks of them.
type riggerPackageTest struct {
	t       *testing.T
	r       *registryTest
	modules *gitRepo
	idx     *gitRepo
	commit  plumbing.Hash
	digest  string
	key     *ecdsa.PrivateKey
	eng     *rigger.Engine
}

const (
	// redisPackageDir is where a package holds the module norca/redis.
	redisPackageDir = ".rigger-sources/modules/norca_redis_0.4.3/modules/redis"

	redisMetadata = "module {\n  name    = \"redis\"\n  version = \"0.4.3\"\n}\n"
	redisVariable = "variable \"cache\" {\n  path = \"pkg/${rigger.release}\"\n\n  items {\n    size = \"small\"\n  }\n}\n"
)

func newRiggerPackageTest(t *testing.T) *riggerPackageTest {
	t.Helper()

	p := newRiggerPackageTestUnsynced(t)

	_, err := p.r.sync(structs.RiggerGlobalRegistry)
	must.NoError(t, err)

	return p
}

// newRiggerPackageTestUnsynced is newRiggerPackageTest with the global
// registry registered on the server and never synced.
func newRiggerPackageTestUnsynced(t *testing.T) *riggerPackageTest {
	t.Helper()

	p := &riggerPackageTest{t: t, modules: newGitRepo(t), idx: newGitRepo(t)}

	p.commit = p.modules.commit(map[string]string{
		"modules/redis/metadata.hcl":  redisMetadata,
		"modules/redis/cache.var.hcl": redisVariable,
		"modules/web/metadata.hcl":    "module {\n  name    = \"web\"\n  version = \"1.0.0\"\n}\n",
		"modules/web/web.var.hcl":     "variable \"web\" {\n  path = \"pkg/${rigger.release}\"\n\n  items {\n    port = \"80\"\n  }\n}\n",
	})
	p.modules.tag("redis/v0.4.3", p.commit)
	p.modules.tag("web/v1.0.0", p.commit)

	eng, err := rigger.New()
	must.NoError(t, err)

	p.digest, err = eng.ModuleDigest(t.Context(), os.DirFS(p.modules.dir), "modules/redis")
	must.NoError(t, err)

	p.key, err = sign.GenerateKey()
	must.NoError(t, err)

	p.list(p.key, map[string]string{redisKeyFile: publicKey(t, p.key)})

	p.eng, err = rigger.New(rigger.WithFetcher(fetch.New(t.TempDir()).WithGlobalRegistry(p.idx.url())))
	must.NoError(t, err)

	p.r = newRegistryTestWith(t, func(c *Config) { c.ReleaseFromRendered = releaseFromRenderedJSON })
	must.NoError(t, p.r.apply(structs.RiggerGlobalRegistry, map[string]any{"type": "global", "source": p.idx.url()}))

	return p
}

// releaseFromRenderedJSON converts a release request of Rigger as the
// agent does, for releases without jobs: the fields are those of the
// request of the servers.
func releaseFromRenderedJSON(name string, rendered *api.ReleaseApplyRequest, _ string) (*structs.ReleaseApplyRequest, error) {
	data, err := json.Marshal(rendered)
	if err != nil {
		return nil, err
	}

	var out structs.ReleaseApplyRequest
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, err
	}

	out.Name = name

	return &out, nil
}

// redisKeyFile is the file of the key of the namespace norca in the index.
var redisKeyFile = path.Join(index.KeysDir("norca"), "norca.pub")

// publicKey is the PEM of the public key of key.
func publicKey(t *testing.T, key *ecdsa.PrivateKey) string {
	t.Helper()

	pub, err := sign.MarshalPublicKey(&key.PublicKey)
	must.NoError(t, err)

	return string(pub)
}

// url is the address of a repository of the test.
func (g *gitRepo) url() string { return "file://" + filepath.ToSlash(g.dir) }

// list commits the entry of norca/redis to the index, with the signature
// of key, and the files more.
func (p *riggerPackageTest) list(key *ecdsa.PrivateKey, more map[string]string) {
	p.t.Helper()

	id, err := sign.KeyID(&key.PublicKey)
	must.NoError(p.t, err)

	sig, err := sign.Sign(key, p.digest, "redis", "0.4.3")
	must.NoError(p.t, err)

	entry, err := index.Marshal(index.Entry{Namespace: "norca", Name: "redis", Versions: []index.Version{{
		Version: "0.4.3", Repository: p.modules.url(), Path: "modules/redis", Tag: "redis/v0.4.3",
		Commit: p.commit.String(), Digest: p.digest,
		Signatures: []index.Signature{{KeyID: id, Signature: sig.Signature}}, Listed: "2026-12-15",
	}}})
	must.NoError(p.t, err)

	files := map[string]string{index.EntryPath(index.KindModule, "norca", "redis"): string(entry)}
	for name, data := range more {
		files[name] = data
	}

	p.idx.commit(files)
}

// pack packs the stack of the modules: the text of its stack.hcl, with
// the files more beside it in the directory s.
func (p *riggerPackageTest) pack(stack string, more fstest.MapFS) []byte {
	p.t.Helper()

	files := fstest.MapFS{"s/stack.hcl": {Data: []byte(stack)}}
	for name, f := range more {
		files[name] = f
	}

	_, lock, diags := p.eng.SyncStack(p.t.Context(), files, "s", false)
	must.False(p.t, diags.HasErrors(), must.Sprint(diags))

	files["s/rigger.lock.hcl"] = &fstest.MapFile{Data: lock}

	st, diags := p.eng.LoadStack(p.t.Context(), files, "s")
	must.False(p.t, diags.HasErrors(), must.Sprint(diags))

	pkg, diags := st.Package()
	must.False(p.t, diags.HasErrors(), must.Sprint(diags))

	return pkg.Archive
}

// syncedRegistry makes the git registry name of the repository source and
// syncs it: the copy of the servers is the registry at its last sync.
func (p *riggerPackageTest) syncedRegistry(name, source string) {
	p.t.Helper()

	must.NoError(p.t, p.r.apply(name, map[string]any{"type": "git", "source": source}))

	_, err := p.r.sync(name)
	must.NoError(p.t, err)
}

// plan plans a stack request on the server.
func (p *riggerPackageTest) plan(req RiggerStackRequest) (*RiggerStackPlanResponse, error) {
	req.WriteRequest = structs.WriteRequest{Region: "global", Namespace: structs.DefaultNamespace, AuthToken: p.r.token}

	var resp RiggerStackPlanResponse
	err := p.r.s.RPC("Rigger.StackPlan", &req, &resp)

	return &resp, err
}

// planReady plans a request that the server takes once the kinds of the
// releases are registered, which the leader does after its election.
func (p *riggerPackageTest) planReady(req RiggerStackRequest) *RiggerStackPlanResponse {
	p.t.Helper()

	var resp *RiggerStackPlanResponse

	must.Wait(p.t, wait.InitialSuccess(wait.ErrorFunc(func() error {
		var err error
		resp, err = p.plan(req)

		return err
	}), wait.Timeout(30*time.Second), wait.Gap(100*time.Millisecond)))

	return resp
}

// redisStack is the stack cache of the module norca/redis.
const redisStack = "rigger {\n  name      = \"cache\"\n  region    = \"global\"\n  namespace = \"default\"\n}\n\n" +
	"module \"redis\" {\n  source  = \"norca/redis\"\n  version = \"0.4.3\"\n}\n"

// rewritePackage is archive with the file name replaced by data, or left
// out when data is nil.
func rewritePackage(t *testing.T, archive []byte, name string, data []byte) []byte {
	t.Helper()

	gz, err := gzip.NewReader(bytes.NewReader(archive))
	must.NoError(t, err)

	var out bytes.Buffer

	zw := gzip.NewWriter(&out)
	tw := tar.NewWriter(zw)
	tr := tar.NewReader(gz)
	found := false

	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}

		must.NoError(t, err)

		content, err := io.ReadAll(tr)
		must.NoError(t, err)

		if h.Name == name {
			found = true

			if data == nil {
				continue
			}

			content = data
			h.Size = int64(len(data))
		}

		must.NoError(t, tw.WriteHeader(h))

		_, err = tw.Write(content)
		must.NoError(t, err)
	}

	must.True(t, found, must.Sprintf("the package has no file %s", name))
	must.NoError(t, tw.Close())
	must.NoError(t, zw.Close())

	return out.Bytes()
}

// The servers take a stack only as a package: the archive of a stack
// alone is refused, with what to send instead.
func TestRiggerPackage_NotAPackage(t *testing.T) {
	ci.Parallel(t)

	p := newRiggerPackageTest(t)
	archive := p.pack(redisStack, nil)

	p.planReady(RiggerStackRequest{Files: archive})

	_, err := p.plan(RiggerStackRequest{Files: rewritePackage(t, archive, rigger.PackageManifestFile, nil)})
	must.ErrorContains(t, err, errRiggerNotPackage)
	must.ErrorContains(t, err, "400")
}

// The servers recompute the digest of every source a package holds: a
// file changed after the pack is refused, whatever the manifest says.
func TestRiggerPackage_DigestMismatch(t *testing.T) {
	ci.Parallel(t)

	p := newRiggerPackageTest(t)
	archive := p.pack(redisStack, nil)

	p.planReady(RiggerStackRequest{Files: archive})

	changed := rewritePackage(t, archive, redisPackageDir+"/cache.var.hcl", []byte(redisVariable+"\n# changed\n"))

	_, err := p.plan(RiggerStackRequest{Files: changed})
	must.ErrorContains(t, err, "module redis: the files of global/norca/redis 0.4.3 do not match the digest the package records")
	must.ErrorContains(t, err, "400")
}

// The servers check the signatures of the sources of a package by their
// own index and the trust of the stack: a module of the global registry
// signed by the key of its namespace is taken; once the index of the
// servers has another key for the namespace it is not, whatever the
// client's index said when it packed; and a local source can't meet a
// trust that requires a signature.
func TestRiggerPackage_Signatures(t *testing.T) {
	ci.Parallel(t)

	p := newRiggerPackageTest(t)
	signed := p.pack(redisStack, nil)

	trusted := "rigger {\n  name      = \"strict\"\n  region    = \"global\"\n  namespace = \"default\"\n\n" +
		"  trust {\n    require_signature = true\n    public_keys = [<<EOT\n" + publicKey(t, p.key) + "EOT\n    ]\n  }\n}\n\n" +
		"module \"redis\" {\n  source  = \"norca/redis\"\n  version = \"0.4.3\"\n}\n\nmodule \"own\" {\n  source = \"./modules/own\"\n}\n"
	local := p.pack(trusted, fstest.MapFS{
		"s/modules/own/metadata.hcl": {Data: []byte("module {\n  name    = \"own\"\n  version = \"1.0.0\"\n}\n")},
	})

	p.planReady(RiggerStackRequest{Files: signed})

	_, err := p.plan(RiggerStackRequest{Files: local})
	must.ErrorContains(t, err, "own: a local source cannot be signed, and the trust of the stack strict requires a signature")

	other, err := sign.GenerateKey()
	must.NoError(t, err)

	p.list(p.key, map[string]string{redisKeyFile: publicKey(t, other)})

	_, err = p.r.sync(structs.RiggerGlobalRegistry)
	must.NoError(t, err)

	_, err = p.plan(RiggerStackRequest{Files: signed})
	must.ErrorContains(t, err, rigger.ErrNotTrusted.Error())
}

// A stack the servers resolve by its name and the package of it a client
// sends are planned alike.
func TestRiggerPackage_ByNameSameResolver(t *testing.T) {
	ci.Parallel(t)

	p := newRiggerPackageTest(t)

	catalog := newGitRepo(t)
	catalog.tag("site/v1.0.0", catalog.commit(map[string]string{
		"stacks/site/metadata.hcl":               "stack {\n  name    = \"site\"\n  version = \"1.0.0\"\n}\n",
		"stacks/site/stack.hcl":                  "rigger {\n  name      = \"site\"\n  region    = \"global\"\n  namespace = \"default\"\n}\n\nmodule \"front\" {\n  source = \"./modules/front\"\n}\n",
		"stacks/site/modules/front/metadata.hcl": "module {\n  name    = \"front\"\n  version = \"1.0.0\"\n}\n",
		"stacks/site/modules/front/x.var.hcl":    "variable \"x\" {\n  path = \"site/front\"\n\n  items {\n    v = \"1\"\n  }\n}\n",
	}))

	must.NoError(t, p.r.apply("catalog", map[string]any{"type": "git", "source": catalog.url()}))

	_, err := p.r.sync("catalog")
	must.NoError(t, err)

	address := catalog.url() + "//stacks/site"

	pkg, diags := p.eng.PackageByName(t.Context(), address, "")
	must.False(t, diags.HasErrors(), must.Sprint(diags))

	byName := p.planReady(RiggerStackRequest{Source: address})

	sent, err := p.plan(RiggerStackRequest{Files: pkg.Archive})
	must.NoError(t, err)

	// The modules of a stack the servers fetched record the commit of its
	// origin; those of a package sent have none.
	planned := func(plan *rigger.StackPlan) []rigger.ReleasePlan {
		out := make([]rigger.ReleasePlan, 0, len(plan.Releases))
		for _, rp := range plan.Releases {
			rp.Module.Commit = ""
			out = append(out, rigger.ReleasePlan{Release: rp.Release, Action: rp.Action, Module: rp.Module, Digest: rp.Digest})
		}

		return out
	}

	must.SliceNotEmpty(t, byName.Plan.Releases)
	must.Eq(t, planned(byName.Plan), planned(sent.Plan))
	must.Eq(t, len(byName.Plan.Releases[0].Changes), len(sent.Plan.Releases[0].Changes))
}
