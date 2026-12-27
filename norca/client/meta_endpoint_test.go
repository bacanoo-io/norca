// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package client

import (
	"fmt"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/acl"
	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/config"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"
)

func TestNodeMeta_ACL(t *testing.T) {
	ci.Parallel(t)

	s, _, cleanupS := norca.TestACLServer(t, nil)
	defer cleanupS()
	testutil.WaitForLeader(t, s.RPC)

	c1, cleanup := TestClient(t, func(c *config.Config) {
		c.ACLEnabled = true
		c.Servers = []string{s.GetConfig().RPCAddr.String()}
	})
	defer cleanup()

	// Dynamic node metadata endpoints should fail without auth
	applyReq := &structs.NodeMetaApplyRequest{
		NodeID: c1.NodeID(),
		Meta: map[string]*string{
			"foo": pointer.Of("bar"),
		},
	}

	resp := structs.NodeMetaResponse{}
	err := c1.ClientRPC("NodeMeta.Apply", applyReq, &resp)
	must.ErrorContains(t, err, structs.ErrPermissionDenied.Error())

	readReq := &structs.NodeSpecificRequest{
		NodeID: c1.NodeID(),
	}
	err = c1.ClientRPC("NodeMeta.Read", readReq, &resp)
	must.ErrorContains(t, err, structs.ErrPermissionDenied.Error())

	// Create a token to make it work
	policyGood := mock.NodePolicy(acl.PolicyWrite)
	tokenGood := mock.CreatePolicyAndToken(t, s.State(), 1009, "meta", policyGood)

	applyReq.AuthToken = tokenGood.SecretID
	err = c1.ClientRPC("NodeMeta.Apply", applyReq, &resp)
	must.NoError(t, err)
	must.Eq(t, "bar", resp.Meta["foo"])

	readReq.AuthToken = tokenGood.SecretID
	err = c1.ClientRPC("NodeMeta.Read", readReq, &resp)
	must.NoError(t, err)
}

func TestNodeMeta_Validation(t *testing.T) {
	ci.Parallel(t)

	s, cleanupS := norca.TestServer(t, nil)
	defer cleanupS()
	testutil.WaitForLeader(t, s.RPC)

	c1, cleanup := TestClient(t, func(c *config.Config) {
		c.Servers = []string{s.GetConfig().RPCAddr.String()}
	})
	defer cleanup()

	applyReq := &structs.NodeMetaApplyRequest{
		NodeID: c1.NodeID(),
		Meta:   map[string]*string{},
	}

	resp := struct{}{}

	// An empty map is an error
	err := c1.ClientRPC("NodeMeta.Apply", applyReq, &resp)
	must.ErrorContains(t, err, "missing required Meta")

	// empty keys are prohibited
	applyReq.Meta[""] = pointer.Of("bad")
	err = c1.ClientRPC("NodeMeta.Apply", applyReq, &resp)
	must.ErrorContains(t, err, "empty")

	// * is prohibited in keys
	delete(applyReq.Meta, "")
	applyReq.Meta["*"] = pointer.Of("bad")
	err = c1.ClientRPC("NodeMeta.Apply", applyReq, &resp)
	must.ErrorContains(t, err, "*")
}

func TestNodeMeta_unset(t *testing.T) {
	ci.Parallel(t)

	s, cleanupS := norca.TestServer(t, nil)
	defer cleanupS()
	testutil.WaitForLeader(t, s.RPC)

	c1, cleanup := TestClient(t, func(c *config.Config) {
		c.Servers = []string{s.GetConfig().RPCAddr.String()}
		c.Node.Meta["static_meta"] = "true"
	})
	defer cleanup()

	// Set dynamic node metadata.
	applyReq := &structs.NodeMetaApplyRequest{
		NodeID: c1.NodeID(),
		Meta: map[string]*string{
			"dynamic_meta": pointer.Of("true"),
		},
	}
	var resp structs.NodeMetaResponse
	err := c1.ClientRPC("NodeMeta.Apply", applyReq, &resp)
	must.NoError(t, err)

	// Check static_meta:
	//   1. must be present in Static.
	//   2. must be present in Meta
	must.Eq(t, resp.Static["static_meta"], "true")
	must.Eq(t, resp.Meta["static_meta"], "true")

	// Check dynamic_meta:
	//   1. must be present in Dynamic.
	//   2. must be present in Meta
	must.Eq(t, *resp.Dynamic["dynamic_meta"], "true")
	must.Eq(t, resp.Meta["dynamic_meta"], "true")

	// Unset static node metada.
	applyReq = &structs.NodeMetaApplyRequest{
		NodeID: c1.NodeID(),
		Meta: map[string]*string{
			"static_meta": nil,
		},
	}
	err = c1.ClientRPC("NodeMeta.Apply", applyReq, &resp)
	must.NoError(t, err)

	// Check static_meta:
	//   1. must be present in Static.
	//   2. must not be present in Meta
	//   3. must be nil in Dynamic to persist its removal even on restarts.
	must.Eq(t, resp.Static["static_meta"], "true")
	must.MapNotContainsKey(t, resp.Meta, "static_meta")
	must.Nil(t, resp.Dynamic["static_meta"])

	// Check dynamic_meta:
	//   1. must be present in Dynamic.
	//   2. must be present in Meta
	must.Eq(t, *resp.Dynamic["dynamic_meta"], "true")
	must.Eq(t, resp.Meta["dynamic_meta"], "true")

	// Unset dynamic node metada.
	applyReq = &structs.NodeMetaApplyRequest{
		NodeID: c1.NodeID(),
		Meta: map[string]*string{
			"dynamic_meta": nil,
		},
	}
	err = c1.ClientRPC("NodeMeta.Apply", applyReq, &resp)
	must.NoError(t, err)

	// Check static_meta:
	//   1. must be present in Static.
	//   2. must not be present in Meta
	//   3. must be nil in Dynamic to persist its removal even on restarts.
	must.Eq(t, resp.Static["static_meta"], "true")
	must.MapNotContainsKey(t, resp.Meta, "static_meta")
	must.Nil(t, resp.Dynamic["static_meta"])

	// Check dynamic_meta:
	//   1. must not be present in Dynamic.
	//   2. must not be present in Meta
	must.MapNotContainsKey(t, resp.Dynamic, "dynamic_meta")
	must.MapNotContainsKey(t, resp.Meta, "dynamic_meta")
}

// TestNodeMeta_BlockedJob has jobs that wait for the metadata of the only
// node. A change of the metadata while the node lives must start them, without
// a new registration, and taking the change back must keep the next job out.
func TestNodeMeta_BlockedJob(t *testing.T) {
	ci.Parallel(t)

	s, cleanupS := norca.TestServer(t, nil)
	defer cleanupS()
	testutil.WaitForLeader(t, s.RPC)

	c1, cleanup := TestClient(t, func(c *config.Config) {
		c.Servers = []string{s.GetConfig().RPCAddr.String()}
		c.Node.Meta["color"] = "red"
		c.Node.Meta["closed"] = "yes"
	})
	defer cleanup()
	testutil.WaitForClient(t, s.RPC, c1.NodeID(), c1.Region())
	state := s.State()

	waitFor := func(t *testing.T, check func() error) {
		t.Helper()
		must.Wait(t, wait.InitialSuccess(
			wait.ErrorFunc(check),
			wait.Timeout(testutil.Timeout(20*time.Second)),
			wait.Gap(20*time.Millisecond),
		))
	}
	// setMeta changes the metadata of the node and waits until the servers
	// know it.
	setMeta := func(t *testing.T, key string, value *string) {
		t.Helper()
		must.NoError(t, c1.ClientRPC("NodeMeta.Apply", &structs.NodeMetaApplyRequest{
			NodeID: c1.NodeID(),
			Meta:   map[string]*string{key: value},
		}, &structs.NodeMetaResponse{}))
		waitFor(t, func() error {
			node, err := state.NodeByID(nil, c1.NodeID())
			if err != nil {
				return err
			}
			got, ok := node.Meta[key]
			if ok != (value != nil) || (ok && got != *value) {
				return fmt.Errorf("the servers have %s=%q (set: %v)", key, got, ok)
			}
			return nil
		})
	}
	// registerBlocked registers a job and waits until it is blocked.
	registerBlocked := func(t *testing.T, constraint *structs.Constraint) *structs.Job {
		t.Helper()
		job := mock.MinJob()
		job.Constraints = []*structs.Constraint{constraint}
		testutil.RegisterJob(t, s.RPC, job)
		waitFor(t, func() error {
			evals, err := state.EvalsByJob(nil, job.Namespace, job.ID)
			if err != nil {
				return err
			}
			statuses := make(map[string]string)
			for _, eval := range evals {
				statuses[eval.TriggeredBy] = eval.Status
			}
			if statuses[structs.EvalTriggerJobRegister] != structs.EvalStatusComplete ||
				statuses[structs.EvalTriggerQueuedAllocs] != structs.EvalStatusBlocked {
				return fmt.Errorf("the job is not blocked, evaluations: %v", statuses)
			}
			return nil
		})
		allocs, err := state.AllocsByJob(nil, job.Namespace, job.ID, true)
		must.NoError(t, err)
		must.SliceEmpty(t, allocs)
		return job
	}

	cases := []struct {
		name       string
		constraint *structs.Constraint
		key        string
		value      *string // nil unsets the key
		before     *string
	}{
		{
			name:       "value",
			constraint: &structs.Constraint{LTarget: "${meta.color}", RTarget: "blue", Operand: "="},
			key:        "color",
			value:      pointer.Of("blue"),
			before:     pointer.Of("red"),
		},
		{
			name:       "is set",
			constraint: &structs.Constraint{LTarget: "${meta.ready}", Operand: structs.ConstraintAttributeIsSet},
			key:        "ready",
			value:      pointer.Of("yes"),
		},
		{
			name:       "is not set",
			constraint: &structs.Constraint{LTarget: "${meta.closed}", Operand: structs.ConstraintAttributeIsNotSet},
			key:        "closed",
			before:     pointer.Of("yes"),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			job := registerBlocked(t, tc.constraint)
			registered, err := state.JobByID(nil, job.Namespace, job.ID)
			must.NoError(t, err)

			setMeta(t, tc.key, tc.value)
			running := func() error {
				allocs, err := state.AllocsByJob(nil, job.Namespace, job.ID, true)
				if err != nil {
					return err
				}
				if len(allocs) != 1 {
					return fmt.Errorf("%d allocations, not 1", len(allocs))
				}
				if a := allocs[0]; a.NodeID != c1.NodeID() ||
					a.ClientStatus != structs.AllocClientStatusRunning || a.DesiredStatus != structs.AllocDesiredStatusRun {
					return fmt.Errorf("the allocation is %s on node %s, wanted: %s", a.ClientStatus, a.NodeID, a.DesiredStatus)
				}
				return nil
			}
			waitFor(t, running)
			now, err := state.JobByID(nil, job.Namespace, job.ID)
			must.NoError(t, err)
			must.Eq(t, registered.JobModifyIndex, now.JobModifyIndex)

			setMeta(t, tc.key, tc.before)
			registerBlocked(t, tc.constraint)
			// The job that runs already stays.
			must.NoError(t, running())
		})
	}
}
