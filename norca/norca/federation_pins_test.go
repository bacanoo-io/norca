// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/hashicorp/go-memdb"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/bus"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/norca/structs/config"
	"github.com/bacanoo-io/norca/norca/testutil"
)

// TestFederationPins_LastApplied checks that the pruning keeps the package
// object a region last applied: the object of the newest successful apply of
// the stack federation in norca-system. An apply that did not succeed, and a
// destroy, pin nothing.
func TestFederationPins_LastApplied(t *testing.T) {
	ci.Parallel(t)

	fed := &config.FederationConfig{Origin: fedRunRegion, Regions: []string{fedRunRegion}}
	enable := enableFederation(t, fed)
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

	ctx := t.Context()
	// The objects of the stack the runs send: a federation run takes no
	// object of another digest.
	stack := fedRunStack{name: federationStackName, namespace: federationStackNamespace}
	_, digest := stack.archiveAndDigest(t)
	object := func(v uint64) string { return structs.FederationObjectName(1, v, digest) }
	pinned := func() []string {
		t.Helper()
		pins, err := s.federationPins.PinnedFederationObjects(ctx)
		must.NoError(t, err)
		return pins
	}

	must.SliceEmpty(t, pinned(), must.Sprint("no apply yet"))

	// Two successful federation applies record their objects; the newest pins.
	apply := func(name string) *RiggerOperation {
		t.Helper()
		req := fedRunRequest(t, s, stack, federationStackNamespace)
		req.Federation, req.FederationObject = true, name

		var resp RiggerOperationResponse
		must.NoError(t, s.RPC("Rigger.StackApply", &req, &resp))
		must.NotNil(t, resp.Operation)

		op := waitRiggerOperationEnd(t, s, resp.Operation.Name)
		must.Eq(t, riggerOpSucceeded, op.Status.Phase, must.Sprint(op.Status.Error))
		must.Eq(t, name, op.Spec.FederationObject)
		return op
	}
	applied := map[uint64]string{}
	for _, v := range []uint64{1, 2} {
		applied[v] = apply(object(v)).Name
	}
	must.Eq(t, []string{object(2)}, pinned())

	// A newer successful federation run that names no object (a run by hand)
	// leaves the pin on 1.2.
	unnamed := apply("").Name
	must.Eq(t, []string{object(2)}, pinned(), must.Sprint("after an apply that names no object"))

	// An apply of 1.3 that failed, was cancelled or interrupted, and a
	// successful destroy, all newer, change nothing. A federation apply does
	// not fail at run time on a test server, so these are recorded as the
	// servers record such ends.
	ended := 0
	recordEnd := func(action, phase string) {
		t.Helper()
		ended++
		op := &RiggerOperation{
			Namespace: federationStackNamespace,
			Name:      fmt.Sprintf("%s-ended-%d", federationStackName, ended),
			Spec: RiggerOperationSpec{
				Stack: federationStackName, Action: action, Federation: true, FederationObject: object(3),
			},
			Status: RiggerOperationStatus{Phase: phase},
		}
		_, err := s.writeRiggerOperation(nil, op)
		must.NoError(t, err)
	}
	for _, end := range []struct{ action, phase string }{
		{riggerOperationApply, riggerOpFailed},
		{riggerOperationApply, riggerOpCancelled},
		{riggerOperationApply, riggerOpInterrupted},
		{riggerOperationDestroy, riggerOpSucceeded},
	} {
		recordEnd(end.action, end.phase)
		must.Eq(t, []string{object(2)}, pinned(), must.Sprintf("after a %s %s", end.phase, end.action))
	}

	// Eleven more failed applies: the retention of operations keeps the
	// newest ten and the successful apply of 1.2, so the pin stays. The older
	// successful apply of 1.1 and the newer one that names no object go as
	// any other operation.
	for range 11 {
		recordEnd(riggerOperationApply, riggerOpFailed)
	}
	_, err := newRiggerOperationOperator(s, s.logger).reconcile(memdb.NewWatchSet())
	must.NoError(t, err)
	kept := federationOperationNames(t, s)
	must.Eq(t, riggerOperationsKept+1, len(kept), must.Sprint(kept))
	must.SliceContains(t, kept, applied[2])
	must.SliceNotContains(t, kept, applied[1])
	must.SliceNotContains(t, kept, unnamed)
	must.Eq(t, []string{object(2)}, pinned())

	// The pruning with eleven versions newer than 1.2 keeps it, pinned by the
	// operation the retention kept, and the object of the pointer, outside the
	// newest ten; the object of the failed applies goes.
	js := federationJS(t, s)
	waitBus(t, func() (bool, error) {
		err := s.reconcileFederation(ctx, js, fed)
		return err == nil, err
	})
	obs, err := js.ObjectStore(ctx, bus.FederationPackagesBucket)
	must.NoError(t, err)
	kv, err := js.KeyValue(ctx, bus.FederationConfigBucket)
	must.NoError(t, err)
	for v := uint64(1); v <= 13; v++ {
		_, err := obs.PutBytes(ctx, object(v), []byte("package"))
		must.NoError(t, err)
	}
	// The pointer names 1.1, as after a rollback.
	raw, err := json.Marshal(structs.FederationPointer{Epoch: 1, Version: 1, Digest: digest, Object: object(1)})
	must.NoError(t, err)
	_, err = kv.Put(ctx, structs.FederationCurrentKey, raw)
	must.NoError(t, err)

	must.NoError(t, s.pruneFederationPass(ctx, js))

	for v := uint64(1); v <= 13; v++ {
		_, err := obs.GetBytes(ctx, object(v))
		if v == 3 {
			must.ErrorIs(t, err, jetstream.ErrObjectNotFound, must.Sprintf("object %s", object(v)))
			continue
		}
		must.NoError(t, err, must.Sprintf("object %s", object(v)))
	}
}

// waitRiggerOperationEnd waits until the operation has ended and returns it.
func waitRiggerOperationEnd(t *testing.T, s *Server, name string) *RiggerOperation {
	t.Helper()

	var op *RiggerOperation

	must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool {
		var err error

		op, _, err = s.riggerOperation(federationStackNamespace, name)

		return err == nil && op.Status.Phase != riggerOpRunning
	}), wait.Timeout(30*time.Second), wait.Gap(100*time.Millisecond)))

	return op
}

// federationOperationNames lists the operations in norca-system.
func federationOperationNames(t *testing.T, s *Server) []string {
	t.Helper()

	iter, err := s.State().CustomObjects(nil, structs.RiggerObjectGroup, structs.RiggerOperationKind,
		federationStackNamespace, state.SortDefault)
	must.NoError(t, err)

	var names []string
	for raw := iter.Next(); raw != nil; raw = iter.Next() {
		names = append(names, raw.(*structs.CustomObject).Name)
	}

	return names
}
