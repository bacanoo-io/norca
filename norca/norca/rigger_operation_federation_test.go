// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"cmp"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/norca/structs/config"
	"github.com/bacanoo-io/norca/norca/testutil"
	rigger "github.com/bacanoo-io/norca/rigger"
	"github.com/bacanoo-io/norca/rigger/host"
)

// fedRunRegion is the region of the server of the federation run tests, the
// origin of its federation.
const fedRunRegion = "eu"

// fedRunStack is a stack sent as files to a federation run.
type fedRunStack struct {
	name, namespace string
	region          string // rigger.region; empty for none
	job             bool   // a release whose module renders a job
	dir             string // the directory of the stack in its files; their root when empty
}

// archive is the archive of the stack: the release ns of a module that makes
// a namespace, the release web of a job when s.job, and the outputs region
// (rigger.region of the stack) and release_region (that of the release ns).
func (s fedRunStack) archive(t *testing.T) []byte {
	t.Helper()

	archive, _ := s.archiveAndDigest(t)

	return archive
}

// archiveAndDigest is the archive of the stack and the digest of the stack
// in it, as a package object of it is named.
func (s fedRunStack) archiveAndDigest(t *testing.T) ([]byte, string) {
	t.Helper()

	var b strings.Builder

	fmt.Fprintf(&b, "rigger {\n  name      = %q\n  namespace = %q\n", s.name, s.namespace)

	if s.region != "" {
		fmt.Fprintf(&b, "  region    = %q\n", s.region)
	}

	b.WriteString("}\n\nmodule \"ns\" {\n  source = \"./modules/ns\"\n}\n")

	if s.job {
		b.WriteString("\nmodule \"web\" {\n  source = \"./modules/web\"\n}\n")
	}

	files := fstest.MapFS{
		"stack.hcl": {Data: []byte(b.String())},
		"outputs.hcl": {Data: []byte("output \"region\" {\n  value = rigger.region\n}\n\n" +
			"output \"release_region\" {\n  value = module.ns.region\n}\n")},
		"modules/ns/metadata.hcl":         {Data: []byte("module {\n  name    = \"ns\"\n  version = \"1.0.0\"\n}\n")},
		"modules/ns/fedrun.namespace.hcl": {Data: []byte("namespace \"fedrun\" {\n  description = \"made by the federation\"\n}\n")},
		"modules/ns/outputs.hcl":          {Data: []byte("output \"region\" {\n  value = rigger.region\n}\n")},
		"modules/web/metadata.hcl":        {Data: []byte("module {\n  name    = \"web\"\n  version = \"1.0.0\"\n}\n")},
		"modules/web/web.norca.hcl": {Data: []byte(`job "web" {
  datacenters = ["dc1"]

  group "web" {
    task "web" {
      driver = "mock_driver"
    }
  }
}
`)},
	}

	// The stack is at the root of its files, as that of a package is,
	// unless the test puts it below.
	dir := cmp.Or(s.dir, ".")
	if dir != "." {
		below := fstest.MapFS{}
		for name, f := range files {
			below[dir+"/"+name] = f
		}

		files = below
	}

	eng, err := rigger.New(riggerEvaluationOptions()...)
	must.NoError(t, err)

	st, diags := eng.LoadStack(t.Context(), files, dir)
	must.False(t, diags.HasErrors(), must.Sprint(diags))

	archive, err := st.Archive()
	must.NoError(t, err)

	digest, err := st.Digest()
	must.NoError(t, err)

	return archive, digest
}

// fedRunConvert converts the release requests of the federation run tests
// with their name, pack, owner, input digest and the flags of an apply, and no
// resources: the conversion of the agent is not of this package, and what a
// federation run checks is the rendered stack, not the request the servers
// apply.
func fedRunConvert(name string, r *api.ReleaseApplyRequest, _ string) (*structs.ReleaseApplyRequest, error) {
	req := &structs.ReleaseApplyRequest{Name: name, InputDigest: r.InputDigest, TakeOwnership: r.TakeOwnership, Adopt: r.Adopt}
	if r.Pack != nil {
		req.Pack = &structs.ReleasePack{Name: r.Pack.Name, Version: r.Pack.Version, Manager: r.Pack.Manager}
	}

	if r.Owner != nil {
		req.Owner = &structs.ReleaseOwner{
			Kind: r.Owner.Kind, Namespace: r.Owner.Namespace, Name: r.Owner.Name,
			Version: r.Owner.Version, Source: r.Owner.Source, Part: r.Owner.Part,
		}
	}

	return req, nil
}

// startFedRunServer starts a server of the region fedRunRegion, the origin of
// a federation of eu and us, with the namespace norca-system, and waits until
// the kinds of its operators are registered.
func startFedRunServer(t *testing.T) *Server {
	t.Helper()

	enable := enableFederation(t, &config.FederationConfig{Origin: fedRunRegion, Regions: []string{fedRunRegion, "us"}})
	s, cleanup := TestServer(t, func(c *Config) {
		enable(c)
		c.Region = fedRunRegion
		c.AuthoritativeRegion = fedRunRegion
		c.federationLoopsOff = true
		c.ReleaseFromRendered = fedRunConvert
	})
	t.Cleanup(cleanup)
	testutil.WaitForLeader(t, s.RPC)
	waitOperatorKinds(t, s)

	ns := mock.Namespace()
	ns.Name = federationStackNamespace
	ns.SetHash()
	must.NoError(t, s.State().UpsertNamespaces(1000, []*structs.Namespace{ns}))

	return s
}

// fedRunRequest is the request of a stack in the namespace of the request
// namespace of a server of the region.
func fedRunRequest(t *testing.T, s *Server, st fedRunStack, namespace string) RiggerStackRequest {
	t.Helper()

	return RiggerStackRequest{
		Files:        st.archive(t),
		WriteRequest: structs.WriteRequest{Region: s.Region(), Namespace: namespace},
	}
}

// mustBadRequest fails unless err is a 400 whose text holds want.
func mustBadRequest(t *testing.T, err error, want string) {
	t.Helper()

	must.Error(t, err)

	code, msg, ok := structs.CodeFromRPCCodedErr(err)
	must.True(t, ok, must.Sprintf("not a coded error: %v", err))
	must.Eq(t, http.StatusBadRequest, code, must.Sprint(err))
	must.StrContains(t, msg, want)
}

// A stack run with Federation is the federation's run of its configuration
// package in this region: the stack federation of the namespace norca-system,
// which names no region and is evaluated in the region of the servers, on
// servers of a federation, and its plan renders a configuration package. It
// is sent as files, at their root, as a package holds it, and the package
// object, when named, is the object of that stack: its name ends in the
// digest of the stack. Without Federation the region check of every stack
// stays.
func TestRiggerStack_FederationRun(t *testing.T) {
	ci.Parallel(t)

	fed := startFedRunServer(t)

	plain, cleanup := TestServer(t, func(c *Config) {
		c.Region = fedRunRegion
		c.AuthoritativeRegion = fedRunRegion
		c.ReleaseFromRendered = fedRunConvert
	})
	t.Cleanup(cleanup)
	testutil.WaitForLeader(t, plain.RPC)

	federation := fedRunStack{name: federationStackName, namespace: federationStackNamespace}

	named := federation
	named.region = "us"

	namedOwn := federation
	namedOwn.region = fedRunRegion

	other := federation
	other.name = "other"

	inDefault := federation
	inDefault.namespace = structs.DefaultNamespace

	withJob := federation
	withJob.job = true

	below := federation
	below.dir = "pkg"

	_, digest := federation.archiveAndDigest(t)

	// Files no stack loads from: what is refused with them is refused
	// before the stack is loaded.
	unloadable := []byte("not an archive")

	tests := []struct {
		name       string
		srv        *Server
		stack      fedRunStack
		files      []byte // instead of the archive of stack
		source     string // a published stack, instead of files
		namespace  string // of the request; that of stack when empty
		federation bool
		object     string
		prune      bool   // PruneGuarded
		err        string // empty: the plan is made
	}{
		{name: "the stack federation", srv: fed, stack: federation, federation: true},
		{name: "prune guarded", srv: fed, stack: federation, federation: true, prune: true},
		{name: "prune guarded without federation", srv: fed, stack: federation, prune: true, err: "PruneGuarded is only for a federation run"},
		{
			name: "prune guarded without federation before the load", srv: fed, files: unloadable, namespace: federationStackNamespace,
			prune: true, err: "PruneGuarded is only for a federation run",
		},
		{name: "a package object", srv: fed, stack: federation, federation: true, object: structs.FederationObjectName(1, 2, digest)},
		{
			name: "a package object of another stack", srv: fed, stack: federation, federation: true,
			object: "1.2-sha256:" + strings.Repeat("ab", 32), err: "is not the stack of the federation object",
		},
		{name: "a stack below the root of its files", srv: fed, stack: below, federation: true, err: "not at the root of its files"},
		{
			name: "a published stack", srv: fed, source: "norca/federation", namespace: federationStackNamespace,
			federation: true, err: "sent as files",
		},
		{name: "a region named", srv: fed, stack: named, federation: true, err: "a federation stack names no region"},
		{name: "the own region named", srv: fed, stack: namedOwn, federation: true, err: "a federation stack names no region"},
		{name: "another stack", srv: fed, stack: other, federation: true, err: `stack "federation"`},
		{name: "another namespace", srv: fed, stack: inDefault, federation: true, err: `namespace "norca-system"`},
		{
			name: "another namespace before the load", srv: fed, files: unloadable, namespace: structs.DefaultNamespace,
			federation: true, err: `namespace "norca-system"`,
		},
		{name: "no federation", srv: plain, stack: federation, federation: true, err: "this region is in no federation"},
		{
			name: "no federation before the load", srv: plain, files: unloadable, namespace: federationStackNamespace,
			federation: true, err: "this region is in no federation",
		},
		{name: "a job", srv: fed, stack: withJob, federation: true, err: "Kind not allowed in a configuration package"},
		{name: "not a package object", srv: fed, stack: federation, federation: true, object: "x", err: `"x"`},
		{name: "a package object without federation", srv: fed, stack: federation, object: "1.2-sha256:ab", err: "only with a federation run"},
		{name: "without federation", srv: fed, stack: federation, err: `is of the region "global"`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			namespace := cmp.Or(tt.namespace, tt.stack.namespace)

			req := RiggerStackRequest{
				Files: tt.files, Federation: tt.federation, FederationObject: tt.object, PruneGuarded: tt.prune,
				WriteRequest: structs.WriteRequest{Region: tt.srv.Region(), Namespace: namespace},
			}
			if tt.source != "" {
				req.Source = tt.source
			} else if req.Files == nil {
				req.Files = tt.stack.archive(t)
			}

			var resp RiggerStackPlanResponse

			err := tt.srv.RPC("Rigger.StackPlan", &req, &resp)
			if tt.err != "" {
				mustBadRequest(t, err, tt.err)

				return
			}

			must.NoError(t, err)
			must.Eq(t, fedRunRegion, resp.Plan.Region)

			outputs := map[string]string{}
			for _, o := range resp.Plan.Outputs {
				outputs[o.Name] = string(o.Value)
			}

			want := fmt.Sprintf("%q", fedRunRegion)
			must.Eq(t, map[string]string{"region": want, "release_region": want}, outputs)
		})
	}
}

// The status of a stack takes the region of a federation run as its plan
// does, and its apply renders the configuration package again: a stack that
// is none is refused before an operation starts, and one that is runs.
func TestRiggerStack_FederationRunStatusAndApply(t *testing.T) {
	ci.Parallel(t)

	s := startFedRunServer(t)

	federation := fedRunStack{name: federationStackName, namespace: federationStackNamespace}

	status := fedRunRequest(t, s, federation, federationStackNamespace)

	var statusResp RiggerStackStatusResponse

	mustBadRequest(t, s.RPC("Rigger.StackStatus", &status, &statusResp), `is of the region "global"`)

	status.Federation = true
	must.NoError(t, s.RPC("Rigger.StackStatus", &status, &statusResp))
	must.Eq(t, federationStackName, statusResp.Stack)

	withJob := federation
	withJob.job = true

	refused := fedRunRequest(t, s, withJob, federationStackNamespace)
	refused.Federation = true

	var opResp RiggerOperationResponse

	mustBadRequest(t, s.RPC("Rigger.StackApply", &refused, &opResp), "Kind not allowed in a configuration package")
	must.Nil(t, opResp.Operation)

	apply := fedRunRequest(t, s, federation, federationStackNamespace)
	apply.Federation, apply.PruneGuarded = true, true

	must.NoError(t, s.RPC("Rigger.StackApply", &apply, &opResp))
	must.NotNil(t, opResp.Operation)

	name := opResp.Operation.Name

	var op *RiggerOperation

	must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool {
		var err error

		op, _, err = s.riggerOperation(federationStackNamespace, name)

		return err == nil && op.Status.Phase != riggerOpRunning
	}), wait.Timeout(30*time.Second), wait.Gap(100*time.Millisecond)))

	must.Eq(t, riggerOpSucceeded, op.Status.Phase, must.Sprint(op.Status.Error))
	must.Eq(t, federationStackName, op.Spec.Stack)
	must.True(t, op.Spec.Federation)
	must.True(t, op.Spec.PruneGuarded)

	releases := make([]string, 0, len(op.Status.Plan))
	for _, r := range op.Status.Plan {
		releases = append(releases, r.Namespace+"/"+r.Release)
	}

	must.Eq(t, []string{federationStackNamespace + "/ns"}, releases)
}

// The plan of a federation run shows what its apply holds of a release the
// stack no longer has, before the release holds anything: the remove carries
// the servers' plan of the release without resources, its deletion of the
// node pool held. With PruneGuarded, and without Prune, it is a plain remove.
func TestRiggerStack_FederationPlanHoldsRemoved(t *testing.T) {
	ci.Parallel(t)

	s := startFedRunServer(t)

	var applied structs.ReleaseApplyResponse
	must.NoError(t, s.RPC("Release.Apply", &structs.ReleaseApplyRequest{
		Name: "old", Pack: &structs.ReleasePack{Name: "old", Manager: structs.ReleaseManagerRigger},
		Owner:        &structs.ReleaseOwner{Kind: structs.ReleaseOwnerKindStack, Namespace: federationStackNamespace, Name: federationStackName},
		Resources:    []*structs.ReleaseResource{{Type: structs.ReleaseResourceNodePool, NodePool: &structs.NodePool{Name: "pool-old"}}},
		Federation:   true,
		WriteRequest: structs.WriteRequest{Region: s.Region(), Namespace: federationStackNamespace},
	}, &applied))

	plan := func(prune, pruneGuarded bool) *rigger.ReleasePlan {
		req := fedRunRequest(t, s, fedRunStack{name: federationStackName, namespace: federationStackNamespace}, federationStackNamespace)
		req.Federation, req.Prune, req.PruneGuarded = true, prune, pruneGuarded

		var resp RiggerStackPlanResponse
		must.NoError(t, s.RPC("Rigger.StackPlan", &req, &resp))

		for i, rp := range resp.Plan.Releases {
			if rp.Release.Name == "old" {
				must.Eq(t, rigger.ActionRemove, rp.Action)

				return &resp.Plan.Releases[i]
			}
		}

		t.Fatalf("no plan of old in %+v", resp.Plan.Releases)

		return nil
	}

	held := plan(true, false)
	must.Len(t, 1, held.Changes)
	must.True(t, held.Changes[0].Held)
	must.Eq(t, releaseHeldNodePool, held.Changes[0].HeldReason)
	must.Eq(t, "pool-old", held.Changes[0].Name)

	// With PruneGuarded it is uninstalled, and without Prune skipped.
	must.SliceEmpty(t, plan(true, true).Changes)
	must.SliceEmpty(t, plan(false, false).Changes)

	// The plan wrote nothing.
	pool, err := s.State().NodePoolByName(nil, "pool-old")
	must.NoError(t, err)
	must.NotNil(t, pool)
}

// fedRunOperation starts an operation of the federation stack (method, with
// the flags set by with) and waits until it ended.
func fedRunOperation(t *testing.T, s *Server, method string, with func(*RiggerStackRequest)) *RiggerOperation {
	t.Helper()

	req := fedRunRequest(t, s, fedRunStack{name: federationStackName, namespace: federationStackNamespace}, federationStackNamespace)
	req.Federation = true
	with(&req)

	var resp RiggerOperationResponse
	must.NoError(t, s.RPC(method, &req, &resp))
	must.NotNil(t, resp.Operation)

	var op *RiggerOperation

	must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool {
		var err error

		op, _, err = s.riggerOperation(federationStackNamespace, resp.Operation.Name)

		return err == nil && op.Status.Phase != riggerOpRunning
	}), wait.Timeout(30*time.Second), wait.Gap(100*time.Millisecond)))

	must.Eq(t, riggerOpSucceeded, op.Status.Phase, must.Sprint(op.Status.Error))

	return op
}

// fedRunOutcome is the outcome of the release name of an operation.
func fedRunOutcome(t *testing.T, op *RiggerOperation, name string) RiggerOperationRelease {
	t.Helper()

	for _, o := range op.Status.Outcomes {
		if o.Release == name {
			return o
		}
	}

	t.Fatalf("no outcome of %s in %+v", name, op.Status.Outcomes)

	return RiggerOperationRelease{}
}

// A federation destroy holds what a federation run holds: a release with a
// node pool, whose deletion stops work, is kept with only the pool, marked
// held, and its outcome says so; what else it had is deleted. A release
// that holds nothing is gone with its resources. A second destroy writes no
// revision of the release that only holds, and PruneGuarded removes it with
// its pool.
func TestRiggerStack_FederationDestroyHolds(t *testing.T) {
	ci.Parallel(t)

	s := startFedRunServer(t)

	install := func(name string, resources ...*structs.ReleaseResource) {
		var applied structs.ReleaseApplyResponse
		must.NoError(t, s.RPC("Release.Apply", &structs.ReleaseApplyRequest{
			Name: name, Pack: &structs.ReleasePack{Name: name, Manager: structs.ReleaseManagerRigger},
			Owner:        &structs.ReleaseOwner{Kind: structs.ReleaseOwnerKindStack, Namespace: federationStackNamespace, Name: federationStackName},
			Resources:    resources,
			Federation:   true,
			WriteRequest: structs.WriteRequest{Region: s.Region(), Namespace: federationStackNamespace},
		}, &applied))
	}
	release := func(name string) *structs.Release {
		snap, err := s.State().Snapshot()
		must.NoError(t, err)

		_, rel, err := releaseObject(snap, federationStackNamespace, name)
		must.NoError(t, err)

		return rel
	}
	livePool := func() bool {
		pool, err := s.State().NodePoolByName(nil, "pool-old")
		must.NoError(t, err)

		return pool != nil
	}
	liveQuota := func(name string) bool {
		q, err := s.State().QuotaSpecByName(nil, name)
		must.NoError(t, err)

		return q != nil
	}

	install("old", &structs.ReleaseResource{Type: structs.ReleaseResourceNodePool, NodePool: &structs.NodePool{Name: "pool-old"}}, releaseQuota("quota-old"))
	install("plain", releaseQuota("quota-plain"))

	op := fedRunOperation(t, s, "Rigger.StackDestroy", func(*RiggerStackRequest) {})

	must.True(t, fedRunOutcome(t, op, "old").Held)
	must.False(t, fedRunOutcome(t, op, "plain").Held)
	// The outcome names what is held, as the release records it.
	oldHolds := []string{structs.ReleaseResourceNodePool + "/pool-old: " + releaseHeldNodePool}
	must.Eq(t, oldHolds, fedRunOutcome(t, op, "old").Holds)
	must.SliceEmpty(t, fedRunOutcome(t, op, "plain").Holds)
	must.True(t, livePool(), must.Sprint("the node pool of old is held"))
	must.False(t, liveQuota("quota-old"))
	must.False(t, liveQuota("quota-plain"))
	must.Nil(t, release("plain"))

	old := release("old")
	must.NotNil(t, old)
	must.Eq(t, map[string]string{structs.ReleaseResourceNodePool + "/pool-old": releaseHeldNodePool}, heldResources(old))

	// It only holds now: a second destroy writes no revision.
	revision := old.Status.Revision
	op = fedRunOperation(t, s, "Rigger.StackDestroy", func(*RiggerStackRequest) {})
	must.True(t, fedRunOutcome(t, op, "old").Held)
	must.Eq(t, oldHolds, fedRunOutcome(t, op, "old").Holds)
	must.Eq(t, revision, release("old").Status.Revision)
	must.True(t, livePool())

	// A federation run with Prune keeps it the same way.
	op = fedRunOperation(t, s, "Rigger.StackApply", func(r *RiggerStackRequest) { r.Prune = true })
	must.True(t, fedRunOutcome(t, op, "old").Held)
	must.Eq(t, oldHolds, fedRunOutcome(t, op, "old").Holds)
	must.Eq(t, revision, release("old").Status.Revision)
	must.True(t, livePool())

	// PruneGuarded removes it with its pool.
	op = fedRunOperation(t, s, "Rigger.StackDestroy", func(r *RiggerStackRequest) { r.PruneGuarded = true })
	must.False(t, fedRunOutcome(t, op, "old").Held)
	must.False(t, livePool())
	must.Nil(t, release("old"))
}

// A release whose record is there without its current revision, as an
// uninstall or an apply leaves it that was interrupted between the two
// writes, is a release still: a federation run with Prune and a federation
// destroy remove it and what it lists, and neither reports it removed while
// its record and its resources stay.
func TestRiggerStack_FederationRemovesRecordWithoutRevision(t *testing.T) {
	ci.Parallel(t)

	tests := []struct {
		name   string
		method string
		with   func(*RiggerStackRequest)
	}{
		{name: "apply with prune", method: "Rigger.StackApply", with: func(r *RiggerStackRequest) { r.Prune = true }},
		{name: "destroy", method: "Rigger.StackDestroy", with: func(*RiggerStackRequest) {}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ci.Parallel(t)

			s := startFedRunServer(t)

			var applied structs.ReleaseApplyResponse
			must.NoError(t, s.RPC("Release.Apply", &structs.ReleaseApplyRequest{
				Name: "torn", Pack: &structs.ReleasePack{Name: "torn", Manager: structs.ReleaseManagerRigger},
				Owner:        &structs.ReleaseOwner{Kind: structs.ReleaseOwnerKindStack, Namespace: federationStackNamespace, Name: federationStackName},
				Resources:    []*structs.ReleaseResource{releaseQuota("quota-torn")},
				Federation:   true,
				WriteRequest: structs.WriteRequest{Region: s.Region(), Namespace: federationStackNamespace},
			}, &applied))

			release := func() *structs.Release {
				snap, err := s.State().Snapshot()
				must.NoError(t, err)

				_, rel, err := releaseObject(snap, federationStackNamespace, "torn")
				must.NoError(t, err)

				return rel
			}

			// The record stays, its revision goes.
			rel := release()
			must.NotNil(t, rel)

			_, _, err := s.raftApply(structs.CustomObjectDeleteRequestType|structs.IgnoreUnknownTypeFlag, &structs.CustomObjectDeleteStateRequest{
				Group: structs.ReleaseObjectGroup, Kind: structs.ReleaseRevisionKind, Namespace: federationStackNamespace,
				Name:         structs.ReleaseRevisionObjectName("torn", rel.Spec.Revision),
				WriteRequest: structs.WriteRequest{Region: s.Region()},
			})
			must.NoError(t, err)

			op := fedRunOperation(t, s, tt.method, tt.with)

			must.False(t, fedRunOutcome(t, op, "torn").Held)
			must.Nil(t, release(), must.Sprint("the record of the release stays"))

			q, err := s.State().QuotaSpecByName(nil, "quota-torn")
			must.NoError(t, err)
			must.Nil(t, q, must.Sprint("the quota of the release stays"))
		})
	}
}

// The plan of an operation marks a release held only when its apply holds
// resources of it: a federation run without PruneGuarded, a remove only with
// Prune, and only what the servers' plan of the release holds. A run that is
// no federation run, of the stack federation included, holds nothing, and
// plans no hold of the releases it removes.
func TestRiggerStepHeld(t *testing.T) {
	ci.Parallel(t)

	heldChange := []host.Change{{Kind: "node-pool", Name: "p", Action: host.ActionDelete, Held: true, HeldReason: releaseHeldNodePool}}
	readded := []host.Change{{Kind: "node-pool", Name: "p", Action: host.ActionUpdate}}

	tests := []struct {
		name                            string
		action                          rigger.ReleaseAction
		changes                         []host.Change
		held                            []string // of the current revision
		federation, prune, pruneGuarded bool
		want                            bool
	}{
		{name: "a remove of a federation run with prune", action: rigger.ActionRemove, changes: heldChange, federation: true, prune: true, want: true},
		{name: "a remove of a federation run without prune", action: rigger.ActionRemove, changes: heldChange, federation: true},
		{name: "a remove with prune guarded", action: rigger.ActionRemove, changes: heldChange, federation: true, prune: true, pruneGuarded: true},
		{name: "a remove of no federation run", action: rigger.ActionRemove, changes: heldChange, prune: true},
		{name: "an upgrade of a federation run", action: rigger.ActionUpgrade, changes: heldChange, federation: true, want: true},
		{name: "an upgrade of no federation run", action: rigger.ActionUpgrade, changes: heldChange},
		{
			name: "an upgrade that takes the resource back", action: rigger.ActionUpgrade, changes: readded,
			held: []string{"node-pool/p: " + releaseHeldNodePool}, federation: true,
		},
		{
			name: "an upgrade whose held resource is gone", action: rigger.ActionUpgrade,
			held: []string{"node-pool/p: " + releaseHeldNodePool}, federation: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rp := rigger.ReleasePlan{Action: tt.action, Changes: tt.changes, Held: tt.held}
			args := &RiggerStackRequest{Federation: tt.federation, Prune: tt.prune, PruneGuarded: tt.pruneGuarded}
			must.Eq(t, tt.want, riggerStepHeld(rp, args))

			// Without a hold to plan, the engine is not asked.
			if !tt.want && tt.action == rigger.ActionRemove {
				must.NoError(t, planHeldRemovals(t.Context(), nil, &rigger.StackPlan{}, args))
			}
		})
	}
}

// The engine of a federation run marks every release request as one of a
// federation run, its dry runs included, and with PruneGuarded as one that
// makes what such a run holds otherwise: the plan, whose dry runs take no
// options, shows what the apply does.
func TestRiggerHosts_MarkFederationRequests(t *testing.T) {
	ci.Parallel(t)

	s := startFedRunServer(t)
	ref := host.ReleaseRef{Namespace: federationStackNamespace, Name: "ns"}

	tests := []struct {
		name                     string
		federation, pruneGuarded bool
	}{
		{name: "no federation run"},
		{name: "a federation run", federation: true},
		{name: "a federation run with prune guarded", federation: true, pruneGuarded: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := &riggerHosts{srv: s, namespace: federationStackNamespace, federation: tt.federation, pruneGuarded: tt.pruneGuarded}

			for _, dryRun := range []bool{true, false} {
				req, err := riggerReleases{h}.request(host.ApplyRequest{Release: ref}, dryRun)
				must.NoError(t, err)
				must.Eq(t, tt.federation, req.Federation, must.Sprintf("dry run %v", dryRun))
				must.Eq(t, tt.pruneGuarded, req.PruneGuarded, must.Sprintf("dry run %v", dryRun))
			}
		})
	}
}
