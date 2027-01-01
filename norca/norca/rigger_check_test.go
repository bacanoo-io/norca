// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"testing"
	"testing/fstest"
	"time"

	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/stream"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/rigger"
)

// checkStackFiles is a local stack of two releases of Variables, db and
// app, which reads the output of db; and of the secret shop/admin, whose
// token is a generated value (in rigger/stacks/shop/generated).
var checkStackFiles = fstest.MapFS{
	"s/stack.hcl": {Data: []byte(`rigger {
  name      = "shop"
  region    = "global"
  namespace = "default"
}

module "app" {
  source = "./modules/app"
  values = { db = module.db.service }
}

module "db" {
  source = "./modules/db"
  values = { size = var.size }
}
`)},
	"s/variables.hcl":             {Data: []byte("variable \"size\" {\n  default = 1\n}\n")},
	"s/secrets.hcl":               {Data: []byte("secret \"shop/admin\" {\n  items = { token = \"!generate:token\" }\n}\n")},
	"s/modules/db/metadata.hcl":   {Data: []byte("module {\n  name    = \"db\"\n  version = \"1.0.0\"\n}\n")},
	"s/modules/db/variables.hcl":  {Data: []byte("variable \"size\" {}\n")},
	"s/modules/db/db.var.hcl":     {Data: []byte("variable \"db\" {\n  path = \"shop/db\"\n\n  items {\n    size = var.size\n  }\n}\n")},
	"s/modules/db/outputs.hcl":    {Data: []byte("output \"service\" {\n  value = \"${rigger.release}-svc\"\n}\n")},
	"s/modules/app/metadata.hcl":  {Data: []byte("module {\n  name    = \"app\"\n  version = \"1.0.0\"\n}\n")},
	"s/modules/app/variables.hcl": {Data: []byte("variable \"db\" {}\n")},
	"s/modules/app/app.var.hcl":   {Data: []byte("variable \"app\" {\n  path = \"shop/app\"\n\n  items {\n    db = var.db\n  }\n}\n")},
}

// checkTest is a server with ACLs that applies the stack shop of
// checkStackFiles, sent as a package.
type checkTest struct {
	t     *testing.T
	r     *registryTest
	files []byte
}

func newCheckTest(t *testing.T) *checkTest {
	t.Helper()

	eng, err := rigger.New()
	must.NoError(t, err)

	st, diags := eng.LoadStack(t.Context(), checkStackFiles, "s")
	must.False(t, diags.HasErrors(), must.Sprint(diags))

	pkg, diags := st.Package()
	must.False(t, diags.HasErrors(), must.Sprint(diags))

	r := newRegistryTestWith(t, func(c *Config) { c.ReleaseFromRendered = releaseFromRenderedJSON })

	// Each registry is part of the evaluation, also the one that the leader creates.
	must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool {
		obj, err := r.s.State().CustomObjectByName(nil, structs.RiggerObjectGroup, structs.RiggerRegistryKind, "", structs.RiggerGlobalRegistry)

		return err == nil && obj != nil
	}), wait.Timeout(30*time.Second), wait.Gap(20*time.Millisecond)), must.Sprint("the registry global is created"))

	return &checkTest{t: t, r: r, files: pkg.Archive}
}

// stack is the entry of a check of the stack shop as an apply of the
// package with values (HCL) would send it.
func (c *checkTest) stack(values string) RiggerStackCheck {
	return RiggerStackCheck{Stack: "shop", PackageDigest: rigger.PackageDigest(c.files), ValuesHash: api.RiggerValuesHash(values, nil)}
}

// check checks the stacks with the token.
func (c *checkTest) check(token string, stacks ...RiggerStackCheck) ([]RiggerStackCheckResult, error) {
	var resp RiggerStackCheckResponse

	err := c.r.s.RPC("Rigger.StackCheck", &RiggerStackCheckRequest{
		Stacks:       stacks,
		QueryOptions: structs.QueryOptions{Region: "global", Namespace: structs.DefaultNamespace, AuthToken: token},
	}, &resp)

	return resp.Results, err
}

// answer is the answer of a check of the stack shop with values, as root:
// "unchanged" or "send/<reason>".
func (c *checkTest) answer(values string) string {
	c.t.Helper()

	results, err := c.check(c.r.token, c.stack(values))
	must.NoError(c.t, err)
	must.Len(c.t, 1, results)
	must.Eq(c.t, structs.DefaultNamespace, results[0].Namespace)
	must.Eq(c.t, "shop", results[0].Stack)

	if results[0].Reason == "" {
		return results[0].Answer
	}

	return results[0].Answer + "/" + results[0].Reason
}

// run starts an apply or destroy of the stack with values, and waits until
// it ends Succeeded.
func (c *checkTest) run(method, values string) *RiggerOperation {
	c.t.Helper()

	op := c.runToEnd(method, values)
	must.Eq(c.t, riggerOpSucceeded, op.Status.Phase, must.Sprint(op.Status.Error))

	return op
}

// runToEnd runs an operation of the stack shop and returns it as it ended.
func (c *checkTest) runToEnd(method, values string) *RiggerOperation {
	c.t.Helper()

	req := &RiggerStackRequest{
		Files: c.files, Values: values,
		WriteRequest: structs.WriteRequest{Region: "global", Namespace: structs.DefaultNamespace, AuthToken: c.r.token},
	}

	var resp RiggerOperationResponse

	// The kinds of the releases are registered by the leader after its
	// election.
	must.Wait(c.t, wait.InitialSuccess(wait.ErrorFunc(func() error {
		return c.r.s.RPC(method, req, &resp)
	}), wait.Timeout(30*time.Second), wait.Gap(100*time.Millisecond)))

	var op *RiggerOperation

	must.Wait(c.t, wait.InitialSuccess(wait.ErrorFunc(func() error {
		var phase string
		if phase, op = c.r.operationPhase(resp.Operation.Name); phase == riggerOpRunning || phase == "" {
			return fmt.Errorf("%s is running", resp.Operation.Name)
		}

		return nil
	}), wait.Timeout(60*time.Second), wait.Gap(100*time.Millisecond)))

	return op
}

// record is the record of the stack shop.
func (c *checkTest) record() *structs.RiggerStackRecord {
	c.t.Helper()

	rec, err := c.r.s.State().RiggerStackRecord(nil, structs.DefaultNamespace, "shop")
	must.NoError(c.t, err)

	return rec
}

// writeRecord writes the record of the stack shop as the servers do, with
// no operation.
func (c *checkTest) writeRecord(rec *structs.RiggerStackRecord) {
	c.t.Helper()

	// A record of a full apply follows the start of its operation.
	start := &structs.RiggerStackRecord{Namespace: rec.Namespace, Stack: rec.Stack, Operation: rec.Operation}

	for _, r := range []*structs.RiggerStackRecord{start, rec} {
		_, _, err := c.r.s.raftApply(structs.RiggerOperationWriteRequestType, &structs.RiggerOperationWriteRequest{
			Record: r, WriteRequest: structs.WriteRequest{Region: "global"},
		})
		must.NoError(c.t, err)
	}
}

// secret is the secret of the namespace default at path.
func (c *checkTest) secret(path string) *structs.Secret {
	c.t.Helper()

	row, err := c.r.s.State().SecretByPath(nil, structs.DefaultNamespace, path)
	must.NoError(c.t, err)
	must.NotNil(c.t, row, must.Sprint(path))

	return row
}

// writeSecret writes the items of the secret of the namespace default at
// path, as a person does.
func (c *checkTest) writeSecret(path string, items structs.SecretItems) {
	c.t.Helper()

	var resp structs.SecretWriteResponse
	must.NoError(c.t, c.r.s.RPC("Secret.Upsert", &structs.SecretUpsertRequest{
		Path: path, Items: items,
		WriteRequest: structs.WriteRequest{Region: "global", Namespace: structs.DefaultNamespace, AuthToken: c.r.token},
	}, &resp))
}

// purgeSecret removes the secret of the namespace default at path.
func (c *checkTest) purgeSecret(path string) {
	c.t.Helper()

	_, _, err := c.r.s.secretPurge(&structs.SecretPurgeRequest{
		Namespace: structs.DefaultNamespace, Path: path, ExpectedIndex: c.secret(path).ModifyIndex,
		WriteRequest: structs.WriteRequest{Region: "global"},
	})
	must.NoError(c.t, err)
}

// setOwner sets the owner of the release of the stack shop name to the
// stack owner of the namespace default.
func (c *checkTest) setOwner(name, owner string) {
	c.t.Helper()

	obj, err := c.r.s.State().CustomObjectByName(nil, structs.ReleaseObjectGroup, structs.ReleaseKind, structs.DefaultNamespace, name)
	must.NoError(c.t, err)
	must.NotNil(c.t, obj)

	obj = obj.Copy()
	obj.Spec["owner"] = map[string]any{"kind": structs.ReleaseOwnerKindStack, "namespace": structs.DefaultNamespace, "name": owner}

	_, _, err = c.r.s.raftApply(structs.CustomObjectUpsertRequestType, &structs.CustomObjectUpsertStateRequest{
		Object: obj, ExpectedModifyIndex: obj.ModifyIndex, WriteRequest: structs.WriteRequest{Region: "global"},
	})
	must.NoError(c.t, err)
}

// failApply writes an apply of the stack shop that failed part-way, as the
// server that runs it writes its end: db installed, app failed.
func (c *checkTest) failApply() {
	c.t.Helper()

	key := riggerStackKey(structs.DefaultNamespace, "shop")

	run, err := c.r.s.riggerOps.reserve(key, "shop")
	must.NoError(c.t, err)

	defer c.r.s.riggerOps.release(key)

	op := &RiggerOperation{
		Namespace: structs.DefaultNamespace, Name: "shop-fails",
		Spec:   RiggerOperationSpec{Stack: "shop", Action: riggerOperationApply},
		Status: RiggerOperationStatus{Phase: riggerOpRunning, StartedAt: time.Now().UTC().Format(time.RFC3339)},
	}

	c.r.s.riggerOps.mu.Lock()
	run.name = op.Name
	c.r.s.riggerOps.mu.Unlock()

	obj, err := c.r.s.writeRiggerOperationWith(nil, op, riggerRecordAtStart(op))
	must.NoError(c.t, err)
	must.Eq(c.t, "send/failed", c.answer(""), must.Sprint("an apply that runs is not a full apply"))

	applied := c.record().Copy()
	applied.Succeeded = true

	c.r.s.writeRiggerOperationEnd(op, obj, riggerOperationEnd{
		outcomes: []RiggerOperationRelease{
			{Namespace: structs.DefaultNamespace, Release: "db", Action: string(rigger.ActionInstall), Revision: 1},
			{Namespace: structs.DefaultNamespace, Release: "app", Action: string(rigger.ActionInstall), Failed: true},
		},
		runErr: errors.New("the release app failed"), applied: applied,
	})

	phase, _ := c.r.operationPhase(op.Name)
	must.Eq(c.t, riggerOpFailed, phase)
}

// The answers of a check of a stack: new before an apply; unchanged after
// a full apply with the same package and values; the package, the values,
// the servers (another region, a registry), a release gone or taken by
// another stack, an apply that failed part-way each make it be sent; a
// destroy deletes the record.
func TestStackCheck_Answers(t *testing.T) {
	ci.Parallel(t)

	c := newCheckTest(t)

	// The leader registers the kinds of Rigger after its election.
	must.Wait(t, wait.InitialSuccess(wait.ErrorFunc(func() error {
		_, err := c.check(c.r.token, c.stack(""))
		return err
	}), wait.Timeout(30*time.Second), wait.Gap(100*time.Millisecond)))

	must.Eq(t, "send/new", c.answer(""), must.Sprint("never applied"))

	op := c.run("Rigger.StackApply", "")
	must.Eq(t, "unchanged", c.answer(""))

	rec := c.record()
	must.True(t, rec.Succeeded)
	must.Eq(t, op.Name, rec.Operation)
	must.Eq(t, rigger.PackageDigest(c.files), rec.PackageDigest)
	must.Eq(t, op.Spec.FilesDigest, rec.PackageDigest)
	must.SliceContainsAll(t, []structs.RiggerStackRelease{
		{Namespace: structs.DefaultNamespace, Name: "db", Revision: 1}, {Namespace: structs.DefaultNamespace, Name: "app", Revision: 1},
	}, rec.Releases)
	must.SliceContainsAll(t, []structs.RiggerStackSecret{
		{Namespace: structs.DefaultNamespace, Path: "shop/admin", ModifyIndex: c.secret("shop/admin").ModifyIndex},
		{Namespace: structs.DefaultNamespace, Path: "rigger/stacks/shop/generated", Generated: true},
	}, rec.Secrets)

	t.Run("asked again", func(t *testing.T) {
		named := c.stack("")
		named.Namespace = structs.DefaultNamespace

		results, err := c.check(c.r.token, c.stack(""), c.stack("size = 2\n"), c.stack(""), named)
		must.NoError(t, err)

		answers := make([]string, 0, len(results))
		for _, res := range results {
			answers = append(answers, res.Answer+"/"+res.Reason)
		}

		must.Eq(t, []string{"unchanged/", "send/values", "unchanged/", "unchanged/"}, answers)

		// One answer for the three entries alike, and each release of the
		// record read once, of its spec.
		snap, err := c.r.s.State().Snapshot()
		must.NoError(t, err)

		evaluation, err := c.r.s.riggerEvaluationDigest(snap)
		must.NoError(t, err)

		chk := newRiggerChecker(snap, nil, evaluation)
		for _, entry := range []RiggerStackCheck{c.stack(""), named, c.stack("")} {
			answer, _, err := chk.check(structs.DefaultNamespace, entry)
			must.NoError(t, err)
			must.Eq(t, api.RiggerCheckUnchanged, answer)
		}

		must.MapLen(t, 1, chk.answers)
		must.MapLen(t, 2, chk.releases)

		for _, rel := range chk.releases {
			must.True(t, rel.there && !rel.unreadable)
			must.Eq(t, 1, rel.head.Revision)
			must.Eq(t, "shop", rel.head.Owner.Name)
		}
	})

	t.Run("package", func(t *testing.T) {
		other := c.stack("")
		other.PackageDigest = rigger.PackageDigest([]byte("another package"))

		results, err := c.check(c.r.token, other)
		must.NoError(t, err)
		must.Eq(t, RiggerStackCheckResult{
			Namespace: structs.DefaultNamespace, Stack: "shop", Answer: api.RiggerCheckSend, Reason: api.RiggerCheckReasonPackage,
		}, results[0])

		other.PackageDigest = ""
		results, err = c.check(c.r.token, other)
		must.NoError(t, err)
		must.Eq(t, api.RiggerCheckReasonPackage, results[0].Reason, must.Sprint("a stack without a package is always sent"))
	})

	t.Run("values", func(t *testing.T) {
		must.Eq(t, "send/values", c.answer("size = 2\n"))

		c.run("Rigger.StackApply", "size = 2\n")
		must.Eq(t, "unchanged", c.answer("size = 2\n"))
		must.Eq(t, "send/values", c.answer(""))

		c.run("Rigger.StackApply", "")
		must.Eq(t, "unchanged", c.answer(""))
	})

	t.Run("release rolled back", func(t *testing.T) {
		// db is at its third revision: size 1, 2, 1.
		var resp structs.ReleaseApplyResponse
		must.NoError(t, c.r.s.RPC("Release.Rollback", &structs.ReleaseRollbackRequest{
			Name: "db", Revision: 2,
			WriteRequest: structs.WriteRequest{Region: "global", Namespace: structs.DefaultNamespace, AuthToken: c.r.token},
		}, &resp))

		must.Eq(t, "send/missing", c.answer(""), must.Sprint("a rollback keeps the owner and changes the revision"))

		c.run("Rigger.StackApply", "")
		must.Eq(t, "unchanged", c.answer(""))
	})

	t.Run("secret of the stack edited", func(t *testing.T) {
		c.writeSecret("shop/admin", structs.SecretItems{"token": "of a person"})
		must.Eq(t, "send/missing", c.answer(""))

		// The apply keeps the secret as it is now (it does not overwrite
		// it), and records it so.
		c.run("Rigger.StackApply", "")
		must.Eq(t, "unchanged", c.answer(""))
	})

	t.Run("secret of the stack gone", func(t *testing.T) {
		c.purgeSecret("shop/admin")
		must.Eq(t, "send/missing", c.answer(""))

		c.run("Rigger.StackApply", "")
		must.Eq(t, "unchanged", c.answer(""))
		c.secret("shop/admin")
	})

	t.Run("generated values edited", func(t *testing.T) {
		c.writeSecret("rigger/stacks/shop/generated", structs.SecretItems{"token": "of a person"})
		must.Eq(t, "unchanged", c.answer(""), must.Sprint("an apply sent for it would not undo it, and must not rotate the values"))
	})

	t.Run("generated values gone", func(t *testing.T) {
		c.purgeSecret("rigger/stacks/shop/generated")
		must.Eq(t, "send/missing", c.answer(""))

		c.run("Rigger.StackApply", "")
		must.Eq(t, "unchanged", c.answer(""))
		c.secret("rigger/stacks/shop/generated")
	})

	t.Run("servers of another region", func(t *testing.T) {
		snap, err := c.r.s.State().Snapshot()
		must.NoError(t, err)

		ev, err := c.r.s.riggerEvaluationOf(snap)
		must.NoError(t, err)

		ev.Region = "elsewhere"
		elsewhere, err := ev.digest()
		must.NoError(t, err)

		rec := c.record().Copy()
		rec.EvaluationDigest = elsewhere
		c.writeRecord(rec)

		must.Eq(t, "send/servers", c.answer(""))

		c.run("Rigger.StackApply", "")
		must.Eq(t, "unchanged", c.answer(""))
	})

	t.Run("servers with another registry", func(t *testing.T) {
		must.NoError(t, c.r.apply("acme", map[string]any{"type": "git", "source": t.TempDir()}))
		must.Eq(t, "send/servers", c.answer(""))

		c.run("Rigger.StackApply", "")
		must.Eq(t, "unchanged", c.answer(""))
	})

	t.Run("registry synced again", func(t *testing.T) {
		repo := registryRepo(t)
		must.NoError(t, c.r.apply("lib", map[string]any{"type": "git", "source": repo.dir}))

		first, err := c.r.sync("lib")
		must.NoError(t, err)
		must.NotEq(t, "", first.Status.Commit)

		// Its first good sync is a change: it now covers its repository.
		must.Eq(t, "send/servers", c.answer(""))

		c.run("Rigger.StackApply", "")
		must.Eq(t, "unchanged", c.answer(""))

		// A new commit, synced: the commit alone sends nothing again.
		repo.tag("web/v1.2.0", repo.commit(map[string]string{"modules/web/README.md": "web\n"}))

		again, err := c.r.sync("lib")
		must.NoError(t, err)
		must.NotEq(t, first.Status.Commit, again.Status.Commit)
		must.Eq(t, "unchanged", c.answer(""))
	})

	t.Run("release taken by another stack", func(t *testing.T) {
		c.setOwner("db", "other")
		must.Eq(t, "send/missing", c.answer(""))

		c.setOwner("db", "shop")
		must.Eq(t, "unchanged", c.answer(""))
	})

	t.Run("release uninstalled", func(t *testing.T) {
		var resp structs.ReleaseDeleteResponse
		must.NoError(t, c.r.s.RPC("Release.Delete", &structs.ReleaseDeleteRequest{
			Name:         "app",
			WriteRequest: structs.WriteRequest{Region: "global", Namespace: structs.DefaultNamespace, AuthToken: c.r.token},
		}, &resp))

		must.Eq(t, "send/missing", c.answer(""))

		// The release may be gone or still going: once gone, the apply
		// installs it again.
		must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool {
			obj, err := c.r.s.State().CustomObjectByName(nil, structs.ReleaseObjectGroup, structs.ReleaseKind, structs.DefaultNamespace, "app")
			return err == nil && obj == nil
		}), wait.Timeout(30*time.Second), wait.Gap(100*time.Millisecond)))

		c.run("Rigger.StackApply", "")
		must.Eq(t, "unchanged", c.answer(""))
	})

	t.Run("failed part-way", func(t *testing.T) {
		c.failApply()
		must.Eq(t, "send/failed", c.answer(""))

		rec := c.record()
		must.False(t, rec.Succeeded)
		must.Eq(t, "", rec.PackageDigest)
		must.Len(t, 0, rec.Releases)

		c.run("Rigger.StackApply", "")
		must.Eq(t, "unchanged", c.answer(""))
	})

	t.Run("destroyed", func(t *testing.T) {
		c.run("Rigger.StackDestroy", "")
		must.Eq(t, "send/new", c.answer(""))
		must.Nil(t, c.record(), must.Sprint("the record of a destroyed stack is deleted"))
	})
}

// An apply records the end of a full apply only: one that failed, stopped
// at a gate, skipped a release, was cancelled, or is a destroy does not.
func TestStackCheck_RecordAtEnd(t *testing.T) {
	ci.Parallel(t)

	applied := &structs.RiggerStackRecord{PackageDigest: "sha256:p", ValuesHash: "sha256:v", EvaluationDigest: "sha256:e"}
	ok := func(name, action string) RiggerOperationRelease {
		return RiggerOperationRelease{Namespace: "apps", Release: name, Action: action}
	}

	tests := []struct {
		name     string
		action   string
		phase    string
		outcomes []RiggerOperationRelease
		full     bool
		releases []string
		remove   bool
	}{
		{
			name: "installed, upgraded, unchanged", action: riggerOperationApply, phase: riggerOpSucceeded, full: true,
			outcomes: []RiggerOperationRelease{ok("a", "install"), ok("b", "upgrade"), ok("c", "unchanged")},
			releases: []string{"a", "b", "c"},
		},
		{
			name: "pruned and disabled", action: riggerOperationApply, phase: riggerOpSucceeded, full: true,
			outcomes: []RiggerOperationRelease{ok("a", "unchanged"), ok("b", "remove"), ok("c", "disabled")},
			releases: []string{"a"},
		},
		{name: "failed", action: riggerOperationApply, phase: riggerOpFailed, outcomes: []RiggerOperationRelease{ok("a", "install")}},
		{name: "cancelled", action: riggerOperationApply, phase: riggerOpCancelled, outcomes: []RiggerOperationRelease{ok("a", "install")}},
		{name: "interrupted", action: riggerOperationApply, phase: riggerOpInterrupted},
		{
			name: "a release failed", action: riggerOperationApply, phase: riggerOpSucceeded,
			outcomes: []RiggerOperationRelease{ok("a", "install"), {Release: "b", Action: "install", Failed: true}},
		},
		{
			name: "a release skipped", action: riggerOperationApply, phase: riggerOpSucceeded,
			outcomes: []RiggerOperationRelease{ok("a", "install"), {Release: "b", Action: "install", Skipped: true}},
		},
		{
			name: "at a gate", action: riggerOperationApply, phase: riggerOpSucceeded,
			outcomes: []RiggerOperationRelease{{Release: "a", Action: "upgrade", Gate: "web"}},
		},
		{name: "destroyed", action: riggerOperationDestroy, phase: riggerOpSucceeded, remove: true},
		{name: "destroy failed", action: riggerOperationDestroy, phase: riggerOpFailed, remove: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			op := &RiggerOperation{Namespace: "apps", Name: "shop-1", Spec: RiggerOperationSpec{Stack: "shop", Action: tt.action}}

			change := riggerRecordAtEnd(op, applied, tt.phase, tt.outcomes)
			must.Eq(t, tt.remove, change.remove)
			must.Eq(t, "apps", change.record.Namespace)
			must.Eq(t, "shop", change.record.Stack)
			must.Eq(t, "shop-1", change.record.Operation)
			must.Eq(t, tt.full, change.record.Succeeded)

			if !tt.full {
				must.Eq(t, "", change.record.PackageDigest)
				return
			}

			must.Eq(t, "sha256:p", change.record.PackageDigest)
			must.Eq(t, "sha256:v", change.record.ValuesHash)
			must.Eq(t, "sha256:e", change.record.EvaluationDigest)

			var names []string
			for _, rel := range change.record.Releases {
				must.Eq(t, "apps", rel.Namespace)
				names = append(names, rel.Name)
			}

			must.Eq(t, tt.releases, names, must.Sprint("a pruned or disabled release is not the stack's"))
		})
	}
}

// The servers' part of the evaluation: the same state gives the same
// digest; the version, the region, the limits, a registry's trusted keys,
// sources and whether it has a sync change it. The commit of a sync is not
// part of it.
func TestStackCheck_EvaluationDigest(t *testing.T) {
	ci.Parallel(t)

	base := func() *riggerEvaluation {
		return &riggerEvaluation{
			Version: "0.3.0", Region: "global", Limits: rigger.DefaultLimits(),
			Registries: []riggerEvaluationRegistry{{Name: "global", Type: "global", Source: "https://example.com/index", Synced: true}},
		}
	}

	digest := func(ev *riggerEvaluation) string {
		d, err := ev.digest()
		must.NoError(t, err)
		must.StrHasPrefix(t, "sha256:", d)

		return d
	}

	same := digest(base())
	must.Eq(t, same, digest(base()))

	changes := map[string]func(*riggerEvaluation){
		"version":      func(ev *riggerEvaluation) { ev.Version = "0.3.1" },
		"region":       func(ev *riggerEvaluation) { ev.Region = "eu" },
		"steps":        func(ev *riggerEvaluation) { ev.Limits.Steps++ },
		"process":      func(ev *riggerEvaluation) { ev.Process.Memory = 1 },
		"fetch":        func(ev *riggerEvaluation) { ev.Fetch.TreeFiles = 1 },
		"trusted keys": func(ev *riggerEvaluation) { ev.Registries[0].TrustedKeys = []string{"key"} },
		"not synced":   func(ev *riggerEvaluation) { ev.Registries[0].Synced = false },
		"synced from":  func(ev *riggerEvaluation) { ev.Registries[0].SyncedSource = "https://example.com/other" },
		"registry": func(ev *riggerEvaluation) {
			ev.Registries = append(ev.Registries, riggerEvaluationRegistry{Name: "acme"})
		},
	}

	for name, change := range changes {
		ev := base()
		change(ev)
		must.NotEq(t, same, digest(ev), must.Sprint(name))
	}
}

// A token that may not apply the stacks of a namespace gets send without a
// reason for them, and the real answers where it may. One that may only
// read the releases gets no reason either: a reason, values among them,
// would let it guess the values of a stack one check at a time.
func TestStackCheck_ACL(t *testing.T) {
	ci.Parallel(t)

	c := newCheckTest(t)
	c.run("Rigger.StackApply", "")

	applier := mock.CreatePolicyAndToken(t, c.r.s.State(), 1001, "check-default",
		`namespace "default" { object "rigger.norca.io/Release" { capabilities = ["read", "write"] } }`)
	none := mock.CreatePolicyAndToken(t, c.r.s.State(), 1002, "check-none", `namespace "default" { policy = "read" }`)
	reader := mock.CreatePolicyAndToken(t, c.r.s.State(), 1003, "check-reader",
		`namespace "default" { object "rigger.norca.io/Release" { capabilities = ["read"] } }`)

	elsewhere := c.stack("")
	elsewhere.Namespace = "other"

	results, err := c.check(applier.SecretID, c.stack(""), elsewhere)
	must.NoError(t, err)
	must.Eq(t, []RiggerStackCheckResult{
		{Namespace: structs.DefaultNamespace, Stack: "shop", Answer: api.RiggerCheckUnchanged},
		{Namespace: "other", Stack: "shop", Answer: api.RiggerCheckSend},
	}, results)

	results, err = c.check(none.SecretID, c.stack(""))
	must.NoError(t, err)
	must.Eq(t, []RiggerStackCheckResult{{Namespace: structs.DefaultNamespace, Stack: "shop", Answer: api.RiggerCheckSend}}, results)

	otherValues := c.stack("size = 2\n")

	for _, entry := range []RiggerStackCheck{c.stack(""), otherValues} {
		results, err = c.check(reader.SecretID, entry)
		must.NoError(t, err)
		must.Eq(t, []RiggerStackCheckResult{{Namespace: structs.DefaultNamespace, Stack: "shop", Answer: api.RiggerCheckSend}}, results,
			must.Sprint("a token that may only read the releases"))
	}

	results, err = c.check(applier.SecretID, otherValues)
	must.NoError(t, err)
	must.Eq(t, api.RiggerCheckReasonValues, results[0].Reason)

	_, err = c.check("", c.stack(""))
	must.NoError(t, err, must.Sprint("an anonymous check answers send"))

	_, err = c.check("not-a-token", c.stack(""))
	must.Error(t, err, must.Sprint("a token the servers do not know is refused"))

	// A release of the stack in a namespace the token may not read counts
	// as there and unchanged: the answer tells nothing of it. A token that
	// may read there sees it gone.
	rec := c.record().Copy()
	rec.Releases = append(rec.Releases, structs.RiggerStackRelease{Namespace: "other", Name: "ghost", Revision: 1})
	c.writeRecord(rec)

	results, err = c.check(applier.SecretID, c.stack(""))
	must.NoError(t, err)
	must.Eq(t, api.RiggerCheckUnchanged, results[0].Answer)

	results, err = c.check(c.r.token, c.stack(""))
	must.NoError(t, err)
	must.Eq(t, api.RiggerCheckReasonMissing, results[0].Reason)

	// Likewise a secret the token may not read: the reader may read no
	// secret, the root sees the secret of the stack written since.
	rec = c.record().Copy()
	rec.Releases = slices.DeleteFunc(rec.Releases, func(r structs.RiggerStackRelease) bool { return r.Namespace == "other" })
	c.writeRecord(rec)
	c.writeSecret("shop/admin", structs.SecretItems{"token": "of a person"})

	results, err = c.check(applier.SecretID, c.stack(""))
	must.NoError(t, err)
	must.Eq(t, api.RiggerCheckUnchanged, results[0].Answer)

	results, err = c.check(c.r.token, c.stack(""))
	must.NoError(t, err)
	must.Eq(t, api.RiggerCheckReasonMissing, results[0].Reason)
}

// A check names one namespace for each stack: a wildcard, in the entry or
// in the request an entry without one takes, is refused.
func TestStackCheck_Wildcard(t *testing.T) {
	ci.Parallel(t)

	r := newRegistryTest(t)

	check := func(requestNamespace string, stacks ...RiggerStackCheck) error {
		var resp RiggerStackCheckResponse

		return r.s.RPC("Rigger.StackCheck", &RiggerStackCheckRequest{
			Stacks:       stacks,
			QueryOptions: structs.QueryOptions{Region: "global", Namespace: requestNamespace, AuthToken: r.token},
		}, &resp)
	}

	for _, ns := range []string{"*", "prod-*"} {
		err := check(structs.DefaultNamespace, RiggerStackCheck{Stack: "a"}, RiggerStackCheck{Namespace: ns, Stack: "b"})
		must.ErrorContains(t, err, "stack 2 of the check names the namespace")
	}

	must.ErrorContains(t, check("*", RiggerStackCheck{Stack: "a"}), "stack 1 of the check names the namespace \"*\"")
	must.NoError(t, check("*", RiggerStackCheck{Namespace: structs.DefaultNamespace, Stack: "a"}))
}

// A check holds at most 1000 stacks, each with a name.
func TestStackCheck_BatchLimit(t *testing.T) {
	ci.Parallel(t)

	r := newRegistryTest(t)

	check := func(stacks []RiggerStackCheck) error {
		var resp RiggerStackCheckResponse

		return r.s.RPC("Rigger.StackCheck", &RiggerStackCheckRequest{
			Stacks:       stacks,
			QueryOptions: structs.QueryOptions{Region: "global", Namespace: structs.DefaultNamespace, AuthToken: r.token},
		}, &resp)
	}

	stacks := make([]RiggerStackCheck, 1001)
	for i := range stacks {
		stacks[i] = RiggerStackCheck{Stack: fmt.Sprintf("s%d", i)}
	}

	err := check(stacks)
	must.Error(t, err)
	must.StrContains(t, err.Error(), "a check holds at most 1000 stacks; send several")

	must.NoError(t, check(stacks[:1000]))

	err = check([]RiggerStackCheck{{Stack: "a"}, {}})
	must.ErrorContains(t, err, "stack 2 of the check has no name")
}

// The records of a stack are events of the topic RiggerStack: written as
// an apply starts and ends, deleted with a destroy; a token sees the events
// of the namespaces whose releases it may read.
func TestStackCheck_Events(t *testing.T) {
	ci.Parallel(t)

	c := newCheckTest(t)

	broker, err := c.r.s.State().EventBroker()
	must.NoError(t, err)

	sub, _, err := broker.SubscribeWithACLCheck(&stream.SubscribeRequest{
		Topics:    map[structs.Topic][]string{structs.TopicRiggerStack: {"*"}},
		Namespace: "*",
		Token:     c.r.token,
	})
	must.NoError(t, err)
	t.Cleanup(sub.Unsubscribe)

	op := c.run("Rigger.StackApply", "")
	c.run("Rigger.StackDestroy", "")

	type seen struct {
		eventType string
		succeeded bool
		operation string
	}

	// The apply writes the record as it starts (not a full apply yet) and
	// as it ends; the destroy deletes it as it starts, and its end finds
	// nothing to delete.
	expected := []seen{
		{structs.TypeRiggerStackRecorded, false, op.Name},
		{structs.TypeRiggerStackRecorded, true, op.Name},
		{structs.TypeRiggerStackRecordDeleted, true, op.Name},
	}

	var got []seen

	deadline := time.Now().Add(10 * time.Second)

	for len(got) < len(expected) && time.Now().Before(deadline) {
		events, err := sub.NextNoBlock()
		must.NoError(t, err)

		if events == nil {
			time.Sleep(50 * time.Millisecond)
			continue
		}

		for _, e := range events {
			must.Eq(t, structs.TopicRiggerStack, e.Topic)
			must.Eq(t, "shop", e.Key)
			must.Eq(t, structs.DefaultNamespace, e.Namespace)

			payload, ok := e.Payload.(*structs.RiggerStackEvent)
			must.True(t, ok)
			got = append(got, seen{e.Type, payload.Record.Succeeded, payload.Record.Operation})
		}
	}

	must.Eq(t, expected, got)

	// A token that may not read the releases of the namespace may not
	// subscribe to the topic in it.
	weak := mock.CreatePolicyAndToken(t, c.r.s.State(), 1001, "events-weak", `namespace "default" { policy = "read" }`)

	_, _, err = broker.SubscribeWithACLCheck(&stream.SubscribeRequest{
		Topics:    map[structs.Topic][]string{structs.TopicRiggerStack: {"*"}},
		Namespace: structs.DefaultNamespace,
		Token:     weak.SecretID,
	})
	must.ErrorIs(t, err, structs.ErrPermissionDenied)

	reader := mock.CreatePolicyAndToken(t, c.r.s.State(), 1002, "events-reader",
		`namespace "default" { object "rigger.norca.io/Release" { capabilities = ["read"] } }`)

	readerSub, _, err := broker.SubscribeWithACLCheck(&stream.SubscribeRequest{
		Topics:    map[structs.Topic][]string{structs.TopicRiggerStack: {"*"}},
		Namespace: structs.DefaultNamespace,
		Token:     reader.SecretID,
	})
	must.NoError(t, err)
	readerSub.Unsubscribe()

	// Subscribed to all namespaces, the reader gets the events of the
	// namespace it may read the releases of, not those of others; and an
	// event holds only the releases and secrets of its namespace.
	allSub, _, err := broker.SubscribeWithACLCheck(&stream.SubscribeRequest{
		Topics:    map[structs.Topic][]string{structs.TopicRiggerStack: {"*"}},
		Namespace: "*",
		Token:     reader.SecretID,
	})
	must.NoError(t, err)
	t.Cleanup(allSub.Unsubscribe)

	must.NoError(t, c.r.s.State().UpsertNamespaces(1003, []*structs.Namespace{{Name: "other"}}))
	c.writeRecord(&structs.RiggerStackRecord{Namespace: "other", Stack: "hidden", Operation: "o1", Succeeded: true})
	c.writeRecord(&structs.RiggerStackRecord{
		Namespace: structs.DefaultNamespace, Stack: "shown", Operation: "o2", Succeeded: true,
		PackageDigest: "sha256:package", ValuesHash: "sha256:values", EvaluationDigest: "sha256:evaluation",
		Releases: []structs.RiggerStackRelease{{Namespace: structs.DefaultNamespace, Name: "a"}, {Namespace: "other", Name: "b"}},
		Secrets: []structs.RiggerStackSecret{
			{Namespace: "other", Path: "x"},
			{Namespace: structs.DefaultNamespace, Path: "shop/admin", ModifyIndex: 987654321, Generated: true},
		},
	})

	var shown []*structs.RiggerStackEventRecord

	deadline = time.Now().Add(10 * time.Second)

	for len(shown) < 2 && time.Now().Before(deadline) {
		events, err := allSub.NextNoBlock()
		must.NoError(t, err)

		if events == nil {
			time.Sleep(50 * time.Millisecond)
			continue
		}

		for _, e := range events {
			must.Eq(t, structs.DefaultNamespace, e.Namespace, must.Sprint("an event of a namespace the token may not read"))

			if e.Key != "shown" {
				continue // an event of the stack shop of before
			}

			payload, ok := e.Payload.(*structs.RiggerStackEvent)
			must.True(t, ok)
			shown = append(shown, payload.Record)
		}
	}

	must.Len(t, 2, shown)
	must.Eq(t, []structs.RiggerStackRelease{{Namespace: structs.DefaultNamespace, Name: "a"}}, shown[1].Releases)
	must.Eq(t, "sha256:package", shown[1].PackageDigest)

	// The hash of the values never leaves the servers, and a secret is
	// shown without its modify index: neither is in the event as it is
	// sent.
	must.Eq(t, []structs.RiggerStackEventSecret{{Namespace: structs.DefaultNamespace, Path: "shop/admin", Generated: true}}, shown[1].Secrets)

	sent, err := json.Marshal(shown[1])
	must.NoError(t, err)
	must.StrNotContains(t, string(sent), "sha256:values")
	must.StrNotContains(t, string(sent), "987654321")
}
