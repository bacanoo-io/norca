// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/acl"
	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/autoscaler"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/stream"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
	msgpackrpc "github.com/hashicorp/net-rpc-msgpackrpc"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"
)

// fixedValuePolicy is a scaling policy document with a single fixed-value
// check, which needs no metrics.
func fixedValuePolicy(value int) map[string]interface{} {
	return map[string]interface{}{
		"evaluation_interval": "100ms",
		"cooldown":            "1h",
		"check": []interface{}{
			map[string]interface{}{
				"fixed": []interface{}{
					map[string]interface{}{
						"strategy": []interface{}{
							map[string]interface{}{
								"fixed-value": []interface{}{
									map[string]interface{}{"value": value},
								},
							},
						},
					},
				},
			},
		},
	}
}

func testAutoscalerConfig(c *Config) {
	// No schedulers: the job is never placed, so no deployment blocks
	// Job.Scale.
	c.NumSchedulers = 0
	c.Autoscaler = autoscaler.DefaultConfig()
	c.Autoscaler.Enabled = true
	c.Autoscaler.DefaultEngine = structs.ScalingPolicyEngineBuiltin
	c.Autoscaler.MinEvalInterval = 50 * time.Millisecond
}

// TestAutoscaler_ScalesThroughJobScale runs the built-in autoscaler on a test
// server and checks that it scales a job through the real Job.Scale path,
// with ACLs enabled, using its scale-job only system identity.
func TestAutoscaler_ScalesThroughJobScale(t *testing.T) {
	ci.Parallel(t)

	s1, root, cleanupS1 := TestACLServer(t, testAutoscalerConfig)
	defer cleanupS1()
	codec := rpcClient(t, s1)
	testutil.WaitForLeader(t, s1.RPC)

	job, _ := mock.JobWithScalingPolicy()
	job.TaskGroups[0].Count = 1
	job.TaskGroups[0].Scaling.Min = 1
	job.TaskGroups[0].Scaling.Max = 5
	job.TaskGroups[0].Scaling.Policy = fixedValuePolicy(3)

	req := &structs.JobRegisterRequest{
		Job: job,
		WriteRequest: structs.WriteRequest{
			Region:    "global",
			Namespace: job.Namespace,
			AuthToken: root.SecretID,
		},
	}
	var resp structs.JobRegisterResponse
	must.NoError(t, msgpackrpc.CallWithCodec(codec, "Job.Register", req, &resp))

	state := s1.fsm.State()
	testutil.WaitForResult(func() (bool, error) {
		out, err := state.JobByID(nil, job.Namespace, job.ID)
		if err != nil {
			return false, err
		}
		if c := out.TaskGroups[0].Count; c != 3 {
			return false, fmt.Errorf("expected count 3, got %d", c)
		}
		// Job.Scale writes the scaling event after the job and the
		// evaluation, each in its own Raft write: the new count can be
		// read before the event is there.
		events, _, err := state.ScalingEventsByJob(nil, job.Namespace, job.ID)
		if err != nil {
			return false, err
		}
		if len(events[job.TaskGroups[0].Name]) == 0 {
			return false, fmt.Errorf("no scaling event yet")
		}
		return true, nil
	}, func(err error) { must.NoError(t, err) })

	// The decision went through Job.Scale: a scaling event with the
	// autoscaler's meta and an evaluation.
	events, _, err := state.ScalingEventsByJob(nil, job.Namespace, job.ID)
	must.NoError(t, err)
	tgEvents := events[job.TaskGroups[0].Name]
	must.Len(t, 1, tgEvents)
	e := tgEvents[0]
	must.Eq(t, int64(1), e.PreviousCount)
	must.Eq(t, int64(3), *e.Count)
	must.NotNil(t, e.EvalID)
	must.Eq[any](t, structs.ScalingPolicyEngineBuiltin, e.Meta["nomad_autoscaler.engine"])

	eval, err := state.EvalByID(nil, *e.EvalID)
	must.NoError(t, err)
	must.Eq(t, structs.EvalTriggerScaling, eval.TriggeredBy)

	// The cooldown (1h) prevents further scaling, even after the policy
	// changes.
	job2 := job.Copy()
	job2.TaskGroups[0].Count = 3
	job2.TaskGroups[0].Scaling.Policy = fixedValuePolicy(4)
	req.Job = job2
	must.NoError(t, msgpackrpc.CallWithCodec(codec, "Job.Register", req, &resp))
	time.Sleep(500 * time.Millisecond)
	events, _, err = state.ScalingEventsByJob(nil, job.Namespace, job.ID)
	must.NoError(t, err)
	must.Len(t, 1, events[job.TaskGroups[0].Name])
}

// TestAutoscaler_IgnoresExternalPolicies checks that policies of the external
// engine are left alone.
func TestAutoscaler_IgnoresExternalPolicies(t *testing.T) {
	ci.Parallel(t)

	s1, cleanupS1 := TestServer(t, testAutoscalerConfig)
	defer cleanupS1()
	codec := rpcClient(t, s1)
	testutil.WaitForLeader(t, s1.RPC)

	external, _ := mock.JobWithScalingPolicy()
	external.TaskGroups[0].Count = 1
	external.TaskGroups[0].Scaling.Min = 1
	external.TaskGroups[0].Scaling.Max = 5
	external.TaskGroups[0].Scaling.Engine = structs.ScalingPolicyEngineExternal
	external.TaskGroups[0].Scaling.Policy = fixedValuePolicy(3)

	builtin := external.Copy()
	builtin.ID = "builtin-" + external.ID
	builtin.TaskGroups[0].Scaling.ID = ""
	builtin.TaskGroups[0].Scaling.Engine = ""
	builtin.TaskGroups[0].Scaling.TargetTaskGroup(builtin, builtin.TaskGroups[0])

	for _, job := range []*structs.Job{external, builtin} {
		req := &structs.JobRegisterRequest{
			Job: job,
			WriteRequest: structs.WriteRequest{
				Region:    "global",
				Namespace: job.Namespace,
			},
		}
		var resp structs.JobRegisterResponse
		must.NoError(t, msgpackrpc.CallWithCodec(codec, "Job.Register", req, &resp))
	}

	state := s1.fsm.State()
	testutil.WaitForResult(func() (bool, error) {
		out, err := state.JobByID(nil, builtin.Namespace, builtin.ID)
		if err != nil {
			return false, err
		}
		if c := out.TaskGroups[0].Count; c != 3 {
			return false, fmt.Errorf("expected count 3, got %d", c)
		}
		return true, nil
	}, func(err error) { must.NoError(t, err) })

	out, err := state.JobByID(nil, external.Namespace, external.ID)
	must.NoError(t, err)
	must.Eq(t, 1, out.TaskGroups[0].Count)
}

func TestAutoscaler_SystemIdentity(t *testing.T) {
	ci.Parallel(t)

	s1, _, cleanupS1 := TestACLServer(t, testAutoscalerConfig)
	defer cleanupS1()
	testutil.WaitForLeader(t, s1.RPC)

	// The identity is valid on the leader only and resolves to an ACL that
	// can scale jobs and nothing else.
	secret := s1.getAutoscalerSecret()
	must.NotEq(t, "", secret)

	args := &structs.JobScaleRequest{WriteRequest: structs.WriteRequest{AuthToken: secret}}
	must.NoError(t, s1.Authenticate(nil, args))
	aclObj, err := s1.ResolveACL(args)
	must.NoError(t, err)
	must.True(t, aclObj.AllowNsOp("default", acl.NamespaceCapabilityScaleJob))
	must.True(t, aclObj.AllowNsOp("other", acl.NamespaceCapabilityScaleJob))
	must.False(t, aclObj.AllowNsOp("default", acl.NamespaceCapabilitySubmitJob))
	must.False(t, aclObj.AllowNsOp("default", acl.NamespaceCapabilityReadJob))
	must.False(t, aclObj.IsManagement())

	// Losing leadership invalidates the identity.
	must.NoError(t, s1.revokeLeadership())
	must.Eq(t, "", s1.getAutoscalerSecret())
	must.False(t, s1.autoscaler.Running())
	args = &structs.JobScaleRequest{WriteRequest: structs.WriteRequest{AuthToken: secret}}
	must.ErrorIs(t, s1.Authenticate(nil, args), structs.ErrPermissionDenied)
}

func TestScalingEndpoint_ListPolicies_EngineFilter(t *testing.T) {
	ci.Parallel(t)

	s1, cleanupS1 := TestServer(t, nil)
	defer cleanupS1()
	codec := rpcClient(t, s1)
	testutil.WaitForLeader(t, s1.RPC)

	pBuiltin := mock.ScalingPolicy()
	pBuiltin.Engine = structs.ScalingPolicyEngineBuiltin
	pExternal := mock.ScalingPolicy()
	pExternal.Engine = structs.ScalingPolicyEngineExternal
	pDefault := mock.ScalingPolicy()
	must.NoError(t, s1.fsm.State().UpsertScalingPolicies(1000,
		[]*structs.ScalingPolicy{pBuiltin, pExternal, pDefault}))

	list := func(engine, namespace string) ([]string, error) {
		req := &structs.ScalingPolicyListRequest{
			Engine: engine,
			QueryOptions: structs.QueryOptions{
				Region:    "global",
				Namespace: namespace,
			},
		}
		var resp structs.ScalingPolicyListResponse
		if err := msgpackrpc.CallWithCodec(codec, "Scaling.ListPolicies", req, &resp); err != nil {
			return nil, err
		}
		var ids []string
		for _, p := range resp.Policies {
			ids = append(ids, p.ID)
		}
		return ids, nil
	}

	for _, ns := range []string{structs.DefaultNamespace, structs.AllNamespacesSentinel} {
		ids, err := list("", ns)
		must.NoError(t, err)
		must.SliceContainsAll(t, []string{pBuiltin.ID, pExternal.ID, pDefault.ID}, ids)

		// The default engine is "builtin".
		ids, err = list(structs.ScalingPolicyEngineBuiltin, ns)
		must.NoError(t, err)
		must.SliceContainsAll(t, []string{pBuiltin.ID, pDefault.ID}, ids)

		ids, err = list(structs.ScalingPolicyEngineExternal, ns)
		must.NoError(t, err)
		must.Eq(t, []string{pExternal.ID}, ids)

		_, err = list("other", ns)
		must.ErrorContains(t, err, "engine must be")
	}

	// With default_engine = "external", policies without an engine move.
	cfg := autoscaler.DefaultConfig()
	cfg.DefaultEngine = structs.ScalingPolicyEngineExternal
	s1.autoscaler.SetConfig(cfg)

	ids, err := list(structs.ScalingPolicyEngineExternal, structs.DefaultNamespace)
	must.NoError(t, err)
	must.SliceContainsAll(t, []string{pExternal.ID, pDefault.ID}, ids)
}

// TestAutoscaler_WaitsEvents checks that the event stream tells of a change of the waits of a
// group. One that an earlier leader wrote goes on, and one that is over is taken out.
func TestAutoscaler_WaitsEvents(t *testing.T) {
	ci.Parallel(t)

	s, root, cleanup := TestACLServer(t, func(c *Config) {
		testAutoscalerConfig(c)
		c.Autoscaler.NodeScaling = &autoscaler.NodeScalingConfig{Interval: 100 * time.Millisecond}
	})
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)
	c := &objectClient{t: t, codec: rpcClient(t, s)}
	must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool {
		g, err := s.State().ObjectKindByName(nil, structs.NodeScalingGroup, structs.NodeGroupKind)
		return err == nil && g != nil && s.getAutoscalerSecret() != ""
	}), wait.Timeout(10*time.Second), wait.Gap(50*time.Millisecond)))

	// The group is there, and no autoscaler looks at it until its engine is changed.
	spec := validNodeGroupSpec()
	spec["engine"], spec["replicas"] = "external", 4
	_, err := c.apply(nodeGroupObject("workers-dc-a", spec), nil, false, root.SecretID)
	must.NoError(t, err)
	stored, err := s.State().CustomObjectByName(nil, structs.NodeScalingGroup, structs.NodeGroupKind, "", "workers-dc-a")
	must.NoError(t, err)
	since := time.Now().Add(-10 * time.Minute).UTC().Format(time.RFC3339)
	must.NoError(t, s.RPC("CustomObject.UpdateStatus", &structs.CustomObjectStatusRequest{
		Group: structs.NodeScalingGroup, Kind: structs.NodeGroupKind, Name: "workers-dc-a", CAS: &stored.ModifyIndex,
		Status: map[string]any{"replicas": 1, "joining": 0, "waits": map[string]any{
			"unready": since, "unneeded": since, "index": 1,
		}},
		WriteRequest: structs.WriteRequest{Region: "global", AuthToken: root.SecretID},
	}, &structs.CustomObjectWriteResponse{}))

	broker, err := s.State().EventBroker()
	must.NoError(t, err)
	sub, err := broker.Subscribe(&stream.SubscribeRequest{
		Topics: map[structs.Topic][]string{structs.TopicCustomObject: {structs.NodeScalingGroup + "/" + structs.NodeGroupKind}},
		Token:  root.SecretID,
	})
	must.NoError(t, err)
	defer sub.Unsubscribe()
	spec["engine"] = "builtin"
	_, err = c.apply(nodeGroupObject("workers-dc-a", spec), nil, false, root.SecretID)
	must.NoError(t, err)

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	for {
		events, err := sub.Next(ctx)
		must.NoError(t, err)
		for _, e := range events.Events {
			ev, ok := e.Payload.(*structs.CustomObjectEvent)
			if !ok || ev.Object == nil {
				continue
			}
			waits, _ := ev.Object.Status["waits"].(map[string]any)
			if _, hasOld := waits["unneeded"]; len(waits) == 0 || hasOld {
				continue
			}
			must.Eq(t, any(since), waits["unready"])
			must.MapLen(t, 2, waits) // and the index
			return
		}
	}
}

// TestAutoscaler_RefusalEvents checks that the event stream tells when what the autoscaler knows
// of the refusal of a group changes, and when that is over, with the group as it is stored. An
// earlier leader found it, as that takes two minutes.
func TestAutoscaler_RefusalEvents(t *testing.T) {
	ci.Parallel(t)

	s, root, cleanup := TestACLServer(t, func(c *Config) {
		testAutoscalerConfig(c)
		c.Autoscaler.NodeScaling = &autoscaler.NodeScalingConfig{Interval: 100 * time.Millisecond}
	})
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)
	c := &objectClient{t: t, codec: rpcClient(t, s)}
	must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool {
		g, err := s.State().ObjectKindByName(nil, structs.NodeScalingGroup, structs.NodeGroupKind)
		return err == nil && g != nil && s.getAutoscalerSecret() != ""
	}), wait.Timeout(10*time.Second), wait.Gap(50*time.Millisecond)))
	broker, err := s.State().EventBroker()
	must.NoError(t, err)
	sub, err := broker.Subscribe(&stream.SubscribeRequest{
		Topics: map[structs.Topic][]string{structs.TopicCustomObject: {structs.NodeScalingGroup + "/" + structs.NodeGroupKind}},
		Token:  root.SecretID,
	})
	must.NoError(t, err)
	defer sub.Unsubscribe()
	next := func(reason any) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		for {
			events, err := sub.Next(ctx)
			must.NoError(t, err)
			for _, e := range events.Events {
				ev, ok := e.Payload.(*structs.CustomObjectEvent)
				if !ok || ev.Object == nil || ev.Object.Status["replicas"] == nil {
					continue
				}
				refusal, _ := ev.Object.Status["refusal"].(map[string]any)
				if refusal["reason"] == reason && refusal["ended"] == nil {
					return
				}
			}
		}
	}

	spec := validNodeGroupSpec()
	spec["engine"], spec["replicas"] = "builtin", 2
	_, err = c.apply(nodeGroupObject("workers-dc-a", spec), nil, false, root.SecretID)
	must.NoError(t, err)
	template, err := json.Marshal([]any{spec["provider"], spec["group"], spec["node"], spec["node_class"], nil})
	must.NoError(t, err)
	sum := sha256.Sum256(template)
	setProvisioned := func(status string) {
		t.Helper()
		must.Wait(t, wait.InitialSuccess(wait.ErrorFunc(func() error {
			obj, err := s.State().CustomObjectByName(nil, structs.NodeScalingGroup, structs.NodeGroupKind, "", "workers-dc-a")
			if err != nil {
				return err
			}
			doc := structs.CopyObjectMap(obj.Status)
			if doc == nil {
				doc = map[string]any{}
			}
			doc["replicas"], doc["joining"] = 1, 0
			if status == "True" {
				doc["replicas"] = 2 // the node came
			} else {
				doc["refusal"] = map[string]any{"since": "2026-01-01T00:00:00Z", "ready": 1, "reason": "old", "template": hex.EncodeToString(sum[:6])}
			}
			doc["conditions"] = []any{map[string]any{"type": "Provisioned", "status": status, "reason": "Quota"}}
			cas := obj.ModifyIndex
			req := &structs.CustomObjectStatusRequest{
				Group: structs.NodeScalingGroup, Kind: structs.NodeGroupKind, Name: "workers-dc-a", Status: doc, CAS: &cas,
				WriteRequest: structs.WriteRequest{Region: "global", AuthToken: root.SecretID},
			}
			var resp structs.CustomObjectWriteResponse
			return msgpackrpc.CallWithCodec(c.codec, "CustomObject.UpdateStatus", req, &resp)
		}), wait.Timeout(10*time.Second), wait.Gap(20*time.Millisecond)))
	}
	setProvisioned("False")
	next("its provider makes no nodes (Quota)")
	setProvisioned("True")
	next(nil)
}

// TestAutoscaler_WritesTheStatusOfNodeGroups checks that the system identity
// of the autoscaler may write the status of a node group (status.decision)
// through the real UpdateStatus path with ACLs, with the index it read the
// object at, and the status of no other kind.
func TestAutoscaler_WritesTheStatusOfNodeGroups(t *testing.T) {
	ci.Parallel(t)

	s, root, cleanup := TestACLServer(t, testAutoscalerConfig)
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)
	c := &objectClient{t: t, codec: rpcClient(t, s)}
	testutil.WaitForResult(func() (bool, error) {
		g, err := s.State().ObjectKindByName(nil, structs.NodeScalingGroup, structs.NodeGroupKind)
		if err != nil || g == nil || s.getAutoscalerSecret() == "" {
			return false, fmt.Errorf("the kinds or the autoscaler are not ready: %v", err)
		}
		return true, nil
	}, func(err error) { must.NoError(t, err) })

	spec := validNodeGroupSpec()
	spec["engine"] = "external" // the autoscaler leaves it alone in this test
	_, err := c.apply(nodeGroupObject("workers-dc-a", spec), nil, false, root.SecretID)
	must.NoError(t, err)
	obj, err := s.State().CustomObjectByName(nil, structs.NodeScalingGroup, structs.NodeGroupKind, "", "workers-dc-a")
	must.NoError(t, err)

	a := &autoscalerJobScaler{srv: s}
	cas := obj.ModifyIndex
	decision := map[string]any{"replicas": 3, "check": "blocked-demand", "evaluations": []any{"e1"}}
	must.NoError(t, a.UpdateObjectStatus(&structs.CustomObjectStatusRequest{
		Group: structs.NodeScalingGroup, Kind: structs.NodeGroupKind, Name: "workers-dc-a",
		Status: map[string]any{"replicas": 1, "decision": decision}, CAS: &cas,
	}))
	obj, err = s.State().CustomObjectByName(nil, structs.NodeScalingGroup, structs.NodeGroupKind, "", "workers-dc-a")
	must.NoError(t, err)
	must.NotNil(t, obj.Status["decision"])

	// A write with the index of an older read loses.
	must.Error(t, a.UpdateObjectStatus(&structs.CustomObjectStatusRequest{
		Group: structs.NodeScalingGroup, Kind: structs.NodeGroupKind, Name: "workers-dc-a",
		Status: map[string]any{}, CAS: &cas,
	}))

	// The status of another kind is not the autoscaler's to write.
	_, err = c.upsertKind(testPGKind(false), false, root.SecretID)
	must.NoError(t, err)
	_, err = c.apply(testPGObject("", "pg", map[string]any{"replicas": 1, "version": "16", "storage": "1Gi"}), nil, false, root.SecretID)
	must.NoError(t, err)
	err = a.UpdateObjectStatus(&structs.CustomObjectStatusRequest{
		Group: "db.example.com", Kind: "PostgresCluster", Name: "pg",
		Status: map[string]any{"readyReplicas": 1},
	})
	must.ErrorContains(t, err, structs.ErrPermissionDenied.Error())
}

// TestAutoscaler_PolicyStatus checks that the last evaluation of a policy by
// the built-in autoscaler can be read from the leader, with the permissions
// of the policy.
func TestAutoscaler_PolicyStatus(t *testing.T) {
	ci.Parallel(t)

	s1, root, cleanupS1 := TestACLServer(t, testAutoscalerConfig)
	defer cleanupS1()
	codec := rpcClient(t, s1)
	testutil.WaitForLeader(t, s1.RPC)

	job, policy := mock.JobWithScalingPolicy()
	job.TaskGroups[0].Count = 1
	policy.Min, policy.Max = 1, 5
	policy.Policy = fixedValuePolicy(3)

	var resp structs.JobRegisterResponse
	must.NoError(t, msgpackrpc.CallWithCodec(codec, "Job.Register", &structs.JobRegisterRequest{
		Job:          job,
		WriteRequest: structs.WriteRequest{Region: "global", Namespace: job.Namespace, AuthToken: root.SecretID},
	}, &resp))

	// The registration gives the policy its ID.
	stored, err := s1.fsm.State().JobByID(nil, job.Namespace, job.ID)
	must.NoError(t, err)
	policyID := stored.TaskGroups[0].Scaling.ID

	status := func(id, namespace, token string) (*structs.ScalingPolicyStatus, error) {
		var out structs.ScalingPolicyStatusResponse
		err := msgpackrpc.CallWithCodec(codec, "Scaling.GetPolicyStatus", &structs.ScalingPolicySpecificRequest{
			ID:           id,
			QueryOptions: structs.QueryOptions{Region: "global", Namespace: namespace, AuthToken: token},
		}, &out)
		return out.Status, err
	}

	// The policy scales the group from 1 to 3; the evaluations after it are
	// held by its cooldown of 1h.
	testutil.WaitForResult(func() (bool, error) {
		st, err := status(policyID, job.Namespace, root.SecretID)
		if err != nil {
			return false, err
		}
		if st == nil || st.Outcome != autoscaler.OutcomeHeld {
			return false, fmt.Errorf("expected a held evaluation, got %+v", st)
		}
		must.Eq(t, autoscaler.HoldCooldown, st.HoldReason)
		must.Eq(t, int64(3), st.Desired)
		must.Positive(t, st.Time)
		must.Positive(t, st.HoldSince)
		return true, nil
	}, func(err error) { must.NoError(t, err) })

	t.Run("an unknown policy is not found", func(t *testing.T) {
		_, err := status("no-such-policy", job.Namespace, root.SecretID)
		must.ErrorContains(t, err, "policy not found")
	})

	t.Run("a policy of another namespace is not found", func(t *testing.T) {
		_, err := status(policyID, "other", root.SecretID)
		must.ErrorContains(t, err, "policy not found")
	})

	t.Run("the permissions of the policy are needed", func(t *testing.T) {
		_, err := status(policyID, job.Namespace, "")
		must.ErrorContains(t, err, structs.ErrPermissionDenied.Error())
	})
}
