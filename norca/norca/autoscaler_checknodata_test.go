// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"context"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/stream"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
	msgpackrpc "github.com/hashicorp/net-rpc-msgpackrpc"
	"github.com/shoenig/test/must"
)

// nextScalingEvent returns the next event of the given type of the
// subscription, nil when none came within the timeout.
func nextScalingEvent(t *testing.T, sub *stream.Subscription, typ string, timeout time.Duration) *structs.ScalingDecisionEvent {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	for {
		events, err := sub.Next(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			must.NoError(t, err)
		}
		for _, e := range events.Events {
			if e.Topic != structs.TopicScaling || e.Type != typ {
				continue
			}
			ev, ok := e.Payload.(*structs.ScalingDecisionEvent)
			must.True(t, ok)
			return ev
		}
	}
}

// A check whose reported value expired is told once as ScalingCheckNoData,
// and not again while it stays without data.
func TestAutoscaler_ScalingCheckNoDataEvent(t *testing.T) {
	ci.Parallel(t)

	s, root, cleanup := TestACLServer(t, testAutoscalerConfig)
	defer cleanup()
	codec := rpcClient(t, s)
	testutil.WaitForLeader(t, s.RPC)

	broker, err := s.State().EventBroker()
	must.NoError(t, err)
	sub, err := broker.Subscribe(&stream.SubscribeRequest{
		Topics:    map[structs.Topic][]string{structs.TopicScaling: {"*"}},
		Namespace: "*",
		Token:     root.SecretID,
	})
	must.NoError(t, err)
	defer sub.Unsubscribe()

	job, policy := mock.JobWithScalingPolicy()
	job.TaskGroups[0].Count = 1
	policy.Min, policy.Max = 1, 5
	policy.Policy = map[string]interface{}{
		"evaluation_interval": "100ms",
		"cooldown":            "1h",
		"check": []interface{}{
			map[string]interface{}{
				"backlog": []interface{}{
					map[string]interface{}{
						"metric": "reported.queue_depth",
						"strategy": []interface{}{
							map[string]interface{}{
								"target-value": []interface{}{map[string]interface{}{"target": 100}},
							},
						},
					},
				},
			},
		},
	}
	var resp structs.JobRegisterResponse
	must.NoError(t, msgpackrpc.CallWithCodec(codec, "Job.Register", &structs.JobRegisterRequest{
		Job:          job,
		WriteRequest: structs.WriteRequest{Region: "global", Namespace: job.Namespace, AuthToken: root.SecretID},
	}, &resp))

	// Nothing was reported yet: the check starts without data.
	ev := nextScalingEvent(t, sub, structs.TypeScalingCheckNoData, 10*time.Second)
	must.NotNil(t, ev)
	must.Eq(t, "backlog", ev.Check)
	must.Eq(t, "reported.queue_depth: no valid value", ev.Reason)
	must.Eq(t, job.ID, ev.JobID)

	// A report gives the check a value for a short time, and then it expires.
	s.autoscaler.RecordReported(&structs.ReportedMetrics{
		Namespace: job.Namespace,
		Target:    structs.MetricsTarget{Job: job.ID, Group: job.TaskGroups[0].Name},
		Values:    map[string]float64{"queue_depth": 50},
		TTL:       500 * time.Millisecond,
		At:        time.Now(),
		Server:    "srv",
	})
	ev = nextScalingEvent(t, sub, structs.TypeScalingCheckNoData, 10*time.Second)
	must.NotNil(t, ev)
	must.Eq(t, "backlog", ev.Check)
	must.Eq(t, "reported.queue_depth: no valid value", ev.Reason)

	// Not repeated while the check stays without data.
	must.Nil(t, nextScalingEvent(t, sub, structs.TypeScalingCheckNoData, 3*time.Second))
}

// A policy whose check without a value keeps another one from lowering the
// count says so on the event stream once it was held for hold_warn, and the
// count stays.
func TestAutoscaler_MissingCheckHeldEvent(t *testing.T) {
	ci.Parallel(t)

	s, root, cleanup := TestACLServer(t, func(c *Config) {
		testAutoscalerConfig(c)
		c.Autoscaler.HoldWarn = 300 * time.Millisecond
	})
	defer cleanup()
	codec := rpcClient(t, s)
	testutil.WaitForLeader(t, s.RPC)

	broker, err := s.State().EventBroker()
	must.NoError(t, err)
	sub, err := broker.Subscribe(&stream.SubscribeRequest{
		Topics:    map[structs.Topic][]string{structs.TopicScaling: {"*"}},
		Namespace: "*",
		Token:     root.SecretID,
	})
	must.NoError(t, err)
	defer sub.Unsubscribe()

	job, policy := mock.JobWithScalingPolicy()
	job.TaskGroups[0].Count = 4
	policy.Min, policy.Max = 1, 5
	policy.Policy = map[string]interface{}{
		"evaluation_interval": "100ms",
		"cooldown":            "1h",
		"check": []interface{}{map[string]interface{}{
			"backlog": []interface{}{map[string]interface{}{
				"metric": "reported.queue_depth", "strategy": "backlog", "target": 100,
			}},
			"fixed": []interface{}{map[string]interface{}{"strategy": "fixed-value", "value": 2}},
		}},
	}
	var resp structs.JobRegisterResponse
	must.NoError(t, msgpackrpc.CallWithCodec(codec, "Job.Register", &structs.JobRegisterRequest{
		Job:          job,
		WriteRequest: structs.WriteRequest{Region: "global", Namespace: job.Namespace, AuthToken: root.SecretID},
	}, &resp))

	// Nothing was reported for the backlog: the fixed 2 does not lower the 4.
	ev := nextScalingEvent(t, sub, structs.TypeScalingHeld, 10*time.Second)
	must.NotNil(t, ev)
	must.StrHasPrefix(t, "no data: held since", ev.Reason)
	must.StrContains(t, ev.Reason, `check "backlog" has no value`)
	must.Eq(t, int64(4), ev.Count)
	must.Eq(t, int64(2), ev.DesiredCount)

	stored, err := s.State().JobByID(nil, job.Namespace, job.ID)
	must.NoError(t, err)
	must.Eq(t, 4, stored.TaskGroups[0].Count)
}
