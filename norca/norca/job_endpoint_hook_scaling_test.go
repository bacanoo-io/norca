// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"fmt"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/autoscaler"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
	msgpackrpc "github.com/hashicorp/net-rpc-msgpackrpc"
	"github.com/shoenig/test/must"
)

// typedPolicyDocument is a policy document in the typed check form, as the
// HCL parsers produce it.
func typedPolicyDocument(check map[string]interface{}) map[string]interface{} {
	return map[string]interface{}{
		"evaluation_interval":     "30s",
		"cooldown":                "2m",
		"scale_during_deployment": "up_only",
		"check": []interface{}{
			map[string]interface{}{"cpu": []interface{}{check}},
		},
	}
}

func scalingJob(engine string, doc map[string]interface{}) *structs.Job {
	job, _ := mock.JobWithScalingPolicy()
	job.TaskGroups[0].Count = 2
	job.TaskGroups[0].Scaling.Min = 1
	job.TaskGroups[0].Scaling.Max = 10
	job.TaskGroups[0].Scaling.Engine = engine
	job.TaskGroups[0].Scaling.Policy = doc
	return job
}

func TestJobEndpoint_Plan_InvalidBuiltinScalingPolicy(t *testing.T) {
	ci.Parallel(t)

	s1, cleanupS1 := TestServer(t, testAutoscalerConfig)
	defer cleanupS1()
	codec := rpcClient(t, s1)
	testutil.WaitForLeader(t, s1.RPC)

	cases := []struct {
		name  string
		check map[string]interface{}
		err   string
	}{
		{
			name:  "missing strategy parameter",
			check: map[string]interface{}{"metric": "norca.cpu", "strategy": "target-value"},
			err:   "missing required field `target`",
		},
		{
			name:  "unknown strategy",
			check: map[string]interface{}{"metric": "norca.cpu", "strategy": "magic", "target": 70},
			err:   `unknown strategy "magic"`,
		},
		{
			name:  "unknown source",
			check: map[string]interface{}{"source": "datadog", "query": "q", "strategy": "target-value", "target": 70},
			err:   `unknown source "datadog"`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			job := scalingJob(structs.ScalingPolicyEngineBuiltin, typedPolicyDocument(tc.check))
			req := &structs.JobPlanRequest{
				Job:  job,
				Diff: true,
				WriteRequest: structs.WriteRequest{
					Region:    "global",
					Namespace: job.Namespace,
				},
			}
			var resp structs.JobPlanResponse
			err := msgpackrpc.CallWithCodec(codec, "Job.Plan", req, &resp)
			must.ErrorContains(t, err, `task group "web": scaling policy invalid`)
			must.ErrorContains(t, err, tc.err)
		})
	}

	// The same policies are accepted for the external engine, as before.
	job := scalingJob(structs.ScalingPolicyEngineExternal, typedPolicyDocument(cases[0].check))
	req := &structs.JobPlanRequest{
		Job:          job,
		WriteRequest: structs.WriteRequest{Region: "global", Namespace: job.Namespace},
	}
	var resp structs.JobPlanResponse
	must.NoError(t, msgpackrpc.CallWithCodec(codec, "Job.Plan", req, &resp))
}

// TestJobEndpoint_Plan_SysbatchScalingPolicy checks that a policy with checks,
// which would lay the count per node against the allocations of all nodes, is
// refused for a sysbatch job. What only bounds the count, what an external
// autoscaler evaluates and what scales an object stay.
func TestJobEndpoint_Plan_SysbatchScalingPolicy(t *testing.T) {
	ci.Parallel(t)

	s1, cleanupS1 := TestServer(t, testAutoscalerConfig)
	defer cleanupS1()
	codec := rpcClient(t, s1)
	testutil.WaitForLeader(t, s1.RPC)
	must.NoError(t, s1.State().UpsertObjectKind(structs.MsgTypeTestSetup, 1000, &structs.ObjectKind{
		Group: "db.example.com", Kind: "PostgresCluster", Namespaced: true, Schema: `{"type":"object"}`,
		Scale: &structs.ObjectKindScale{SpecPath: "spec.replicas"}}))

	checks := typedPolicyDocument(map[string]interface{}{"metric": "norca.cpu", "strategy": "target-value", "target": 70})
	object := typedPolicyDocument(map[string]interface{}{"metric": "norca.cpu", "strategy": "target-value", "target": 70})
	object["target"] = []any{map[string]any{autoscaler.TargetCustomObject: []any{
		map[string]any{"kind": "db.example.com/PostgresCluster", "name": "billing"}}}}
	const builtin, external = structs.ScalingPolicyEngineBuiltin, structs.ScalingPolicyEngineExternal
	for _, tc := range []struct {
		name, jobType, engine string
		doc                   map[string]interface{}
		refused               bool
	}{
		{"checks", structs.JobTypeSysBatch, builtin, checks, true},
		{"checks of the default engine", structs.JobTypeSysBatch, "", checks, true},
		{"bounds only", structs.JobTypeSysBatch, builtin, nil, false},
		{"external engine", structs.JobTypeSysBatch, external, checks, false},
		{"an object", structs.JobTypeSysBatch, builtin, object, false},
		{"a batch job", structs.JobTypeBatch, builtin, checks, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			job := scalingJob(tc.engine, tc.doc)
			job.Type = tc.jobType
			batch := mock.BatchJob().TaskGroups[0]
			job.TaskGroups[0].RestartPolicy, job.TaskGroups[0].ReschedulePolicy = batch.RestartPolicy, batch.ReschedulePolicy
			job.Update, job.TaskGroups[0].Update, job.TaskGroups[0].Migrate = structs.UpdateStrategy{}, nil, nil
			req := &structs.JobPlanRequest{Job: job, WriteRequest: structs.WriteRequest{Region: "global", Namespace: job.Namespace}}
			var resp structs.JobPlanResponse
			err := msgpackrpc.CallWithCodec(codec, "Job.Plan", req, &resp)
			if tc.refused {
				must.ErrorContains(t, err, `task group "web": the built-in autoscaler does not scale jobs of type "sysbatch"`)
			} else {
				must.NoError(t, err)
			}
		})
	}
}

// TestJobEndpoint_Plan_AppMetricNotDeclared checks that a check reading an
// application value the group does not declare in its metrics block is
// refused, and accepted once the name is included.
func TestJobEndpoint_Plan_AppMetricNotDeclared(t *testing.T) {
	ci.Parallel(t)

	s1, cleanupS1 := TestServer(t, testAutoscalerConfig)
	defer cleanupS1()
	codec := rpcClient(t, s1)
	testutil.WaitForLeader(t, s1.RPC)

	plan := func(job *structs.Job) error {
		req := &structs.JobPlanRequest{
			Job:          job,
			WriteRequest: structs.WriteRequest{Region: "global", Namespace: job.Namespace},
		}
		var resp structs.JobPlanResponse
		return msgpackrpc.CallWithCodec(codec, "Job.Plan", req, &resp)
	}
	newJob := func(metric string, include ...string) *structs.Job {
		job := scalingJob(structs.ScalingPolicyEngineBuiltin, typedPolicyDocument(map[string]interface{}{
			"metric": metric, "strategy": "target-value", "target": 50,
		}))
		if include != nil {
			net := job.TaskGroups[0].Networks[0]
			net.DynamicPorts = append(net.DynamicPorts, structs.Port{Label: "metrics"})
			job.TaskGroups[0].Metrics = &structs.TaskGroupMetrics{Port: "metrics", Include: include}
		}
		return job
	}

	err := plan(newJob("app.queue", "inflight"))
	must.ErrorContains(t, err, `task group "web"`)
	must.ErrorContains(t, err, `check "cpu": the metrics block of group "web" does not include "queue"`)

	must.ErrorContains(t, plan(newJob("app.inflight")), `does not include "inflight"`)

	must.NoError(t, plan(newJob("app.inflight", "inflight")))
	must.NoError(t, plan(newJob("group.app.queue/other/j@default", "inflight")))
	must.NoError(t, plan(newJob("group.cpu")))
}

func TestJobEndpoint_Register_TypedScalingPolicy(t *testing.T) {
	ci.Parallel(t)

	s1, cleanupS1 := TestServer(t, testAutoscalerConfig)
	defer cleanupS1()
	codec := rpcClient(t, s1)
	testutil.WaitForLeader(t, s1.RPC)

	job := scalingJob(structs.ScalingPolicyEngineBuiltin, typedPolicyDocument(map[string]interface{}{
		"metric":   "norca.cpu",
		"strategy": "target-value",
		"target":   70,
	}))
	req := &structs.JobRegisterRequest{
		Job:          job,
		WriteRequest: structs.WriteRequest{Region: "global", Namespace: job.Namespace},
	}
	var resp structs.JobRegisterResponse
	must.NoError(t, msgpackrpc.CallWithCodec(codec, "Job.Register", req, &resp))

	// The typed policy is filled from the document and stored.
	out, err := s1.fsm.State().JobByID(nil, job.Namespace, job.ID)
	must.NoError(t, err)
	p := out.TaskGroups[0].Scaling
	must.Eq(t, 30*time.Second, p.EvaluationInterval)
	must.Eq(t, 2*time.Minute, p.Cooldown)
	must.Eq(t, structs.ScaleDuringDeploymentUpOnly, p.ScaleDuringDeployment)
	must.Eq(t, []*structs.ScalingCheck{{
		Name:           "cpu",
		Metric:         "norca.cpu",
		Strategy:       "target-value",
		StrategyConfig: map[string]string{"target": "70"},
	}}, p.Checks)

	policy, err := s1.fsm.State().ScalingPolicyByID(nil, p.ID)
	must.NoError(t, err)
	must.Eq(t, p.Checks, policy.Checks)
}

func TestJobEndpoint_Register_BuiltinEngineDisabled(t *testing.T) {
	ci.Parallel(t)

	s1, cleanupS1 := TestServer(t, func(c *Config) {
		c.Autoscaler = autoscaler.DefaultConfig()
		c.Autoscaler.Enabled = false
	})
	defer cleanupS1()
	codec := rpcClient(t, s1)
	testutil.WaitForLeader(t, s1.RPC)

	job := scalingJob(structs.ScalingPolicyEngineBuiltin, typedPolicyDocument(map[string]interface{}{
		"metric":   "norca.cpu",
		"strategy": "target-value",
		"target":   70,
	}))
	req := &structs.JobRegisterRequest{
		Job:          job,
		WriteRequest: structs.WriteRequest{Region: "global", Namespace: job.Namespace},
	}
	var resp structs.JobRegisterResponse
	err := msgpackrpc.CallWithCodec(codec, "Job.Register", req, &resp)
	must.ErrorContains(t, err, "built-in autoscaler is not enabled")
}

// A scaling policy without a check only bounds the count of its group: no
// engine evaluates it, so it is accepted without the built-in autoscaler and
// without the rules of the builtin engine. Its bounds are still checked, and
// a policy with a target block but no check is still a builtin policy.
func TestJobEndpoint_Register_BoundsOnlyScalingPolicy(t *testing.T) {
	ci.Parallel(t)

	s1, cleanupS1 := TestServer(t, func(c *Config) {
		c.Autoscaler = autoscaler.DefaultConfig()
		c.Autoscaler.Enabled = false
	})
	defer cleanupS1()
	codec := rpcClient(t, s1)
	testutil.WaitForLeader(t, s1.RPC)

	register := func(job *structs.Job) error {
		req := &structs.JobRegisterRequest{
			Job:          job,
			WriteRequest: structs.WriteRequest{Region: "global", Namespace: job.Namespace},
		}
		return msgpackrpc.CallWithCodec(codec, "Job.Register", req, &structs.JobRegisterResponse{})
	}

	cases := []struct {
		name string
		doc  map[string]interface{}
		min  int64
		err  string
	}{
		{name: "no policy document", min: 1},
		{name: "a policy document without a check", doc: map[string]interface{}{"cooldown": "1s"}, min: 1},
		{name: "min above max", min: 20, err: "maximum count must not be less than minimum count"},
		{
			name: "a target block without a check",
			doc: map[string]interface{}{"target": []interface{}{map[string]interface{}{
				"custom-object": []interface{}{map[string]interface{}{"kind": "db.example.com/Cluster", "name": "pg"}},
			}}},
			min: 1,
			err: "policy must have at least one check",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			job := scalingJob("", tc.doc)
			job.TaskGroups[0].Scaling.Min = tc.min
			err := register(job)
			if tc.err != "" {
				must.ErrorContains(t, err, tc.err)
				return
			}
			must.NoError(t, err)
		})
	}
}

// A target block the built-in autoscaler does not know is refused for a policy
// of its engine only: an external autoscaler brings targets of its own.
func TestJobEndpoint_Register_UnknownScalingTarget(t *testing.T) {
	ci.Parallel(t)
	for _, defaultEngine := range []string{structs.ScalingPolicyEngineBuiltin, structs.ScalingPolicyEngineExternal} {
		s1, cleanupS1 := TestServer(t, func(c *Config) {
			testAutoscalerConfig(c)
			c.Autoscaler.DefaultEngine = defaultEngine
		})
		defer cleanupS1()
		codec := rpcClient(t, s1)
		testutil.WaitForLeader(t, s1.RPC)

		for _, engine := range []string{"", structs.ScalingPolicyEngineBuiltin, structs.ScalingPolicyEngineExternal} {
			doc := typedPolicyDocument(map[string]interface{}{"metric": "norca.cpu", "strategy": "target-value", "target": 70})
			doc["target"] = []interface{}{map[string]interface{}{"aws-asg": []interface{}{map[string]interface{}{"name": "web"}}}}
			job := scalingJob(engine, doc)
			err := msgpackrpc.CallWithCodec(codec, "Job.Register", &structs.JobRegisterRequest{
				Job:          job,
				WriteRequest: structs.WriteRequest{Region: "global", Namespace: job.Namespace},
			}, &structs.JobRegisterResponse{})
			if engine == structs.ScalingPolicyEngineExternal || engine == "" && defaultEngine == structs.ScalingPolicyEngineExternal {
				must.NoError(t, err, must.Sprintf("engine %q, default %q", engine, defaultEngine))
				continue
			}
			must.ErrorContains(t, err, `policy.target: "aws-asg" is not supported by the built-in autoscaler (available: nomad-target, custom-object)`)
			must.ErrorContains(t, err, `needs engine = "external"`)
		}
	}
}

func TestScaleBlockedByDeployment(t *testing.T) {
	ci.Parallel(t)

	job := mock.Job()
	job.CreateIndex = 10
	tg := job.TaskGroups[0]
	tg.Scaling = &structs.ScalingPolicy{Min: 1, Max: 10}

	active := func(canary bool) *structs.Deployment {
		d := structs.NewDeployment(job, 50)
		d.JobCreateIndex = job.CreateIndex
		d.TaskGroups = map[string]*structs.DeploymentState{tg.Name: {DesiredTotal: 2}}
		if canary {
			d.TaskGroups[tg.Name].DesiredCanaries = 1
		}
		return d
	}

	// No or an inactive deployment never blocks.
	must.False(t, scaleBlockedByDeployment(nil, job, tg, 2, 3, false))
	done := active(false)
	done.Status = structs.DeploymentStatusSuccessful
	must.False(t, scaleBlockedByDeployment(done, job, tg, 2, 3, false))

	// By default an active deployment blocks a scale that is not the
	// built-in autoscaler's own.
	must.True(t, scaleBlockedByDeployment(active(false), job, tg, 2, 3, false))

	// The built-in autoscaler's own may scale up by default, but not down
	// and not with canaries.
	must.False(t, scaleBlockedByDeployment(active(false), job, tg, 2, 3, true))
	must.True(t, scaleBlockedByDeployment(active(false), job, tg, 2, 1, true))
	must.True(t, scaleBlockedByDeployment(active(true), job, tg, 2, 3, true))

	// never in the policy holds it too.
	tg.Scaling.ScaleDuringDeployment = structs.ScaleDuringDeploymentNever
	must.True(t, scaleBlockedByDeployment(active(false), job, tg, 2, 3, true))

	// up_only allows everyone to scale up, but not down and not with
	// canaries.
	tg.Scaling.ScaleDuringDeployment = structs.ScaleDuringDeploymentUpOnly
	must.False(t, scaleBlockedByDeployment(active(false), job, tg, 2, 3, false))
	must.True(t, scaleBlockedByDeployment(active(false), job, tg, 2, 1, false))
	must.True(t, scaleBlockedByDeployment(active(true), job, tg, 2, 3, false))

	// Policies stored with only the document are understood too.
	tg.Scaling.ScaleDuringDeployment = ""
	tg.Scaling.Policy = map[string]interface{}{"scale_during_deployment": "up_only"}
	must.False(t, scaleBlockedByDeployment(active(false), job, tg, 2, 3, false))

	// A group without a policy is never scaled during a deployment.
	tg.Scaling = nil
	must.True(t, scaleBlockedByDeployment(active(false), job, tg, 2, 3, true))
}

func TestKeepScaledCounts(t *testing.T) {
	ci.Parallel(t)

	// group returns a task group with the count, and a scaling policy of
	// 1 to 10 if scaled.
	group := func(name string, count int, scaled bool) *structs.TaskGroup {
		tg := &structs.TaskGroup{Name: name, Count: count}
		if scaled {
			tg.Scaling = &structs.ScalingPolicy{
				Type: structs.ScalingPolicyTypeHorizontal, Min: 1, Max: 10, Enabled: true,
			}
		}
		return tg
	}
	with := func(tg *structs.TaskGroup, change func(*structs.ScalingPolicy)) *structs.TaskGroup {
		change(tg.Scaling)
		return tg
	}

	tests := []struct {
		name        string
		existing    *structs.TaskGroup
		updated     *structs.TaskGroup
		preserveAll bool
		reset       bool
		expected    int
	}{
		{
			name:     "a scaled group keeps its count",
			existing: group("web", 5, true),
			updated:  group("web", 2, true),
			expected: 5,
		},
		{
			name:     "reset takes the count of the job spec",
			existing: group("web", 5, true),
			updated:  group("web", 2, true),
			reset:    true,
			expected: 2,
		},
		{
			name:     "a group without a policy takes the count of the job spec",
			existing: group("web", 5, false),
			updated:  group("web", 2, false),
			expected: 2,
		},
		{
			name:     "a policy added by the new version does not own the old count",
			existing: group("web", 5, false),
			updated:  group("web", 2, true),
			expected: 2,
		},
		{
			name:     "a policy removed by the new version gives the count back",
			existing: group("web", 5, true),
			updated:  group("web", 2, false),
			expected: 2,
		},
		{
			name:     "a policy disabled by the new version gives the count back",
			existing: group("web", 5, true),
			updated:  with(group("web", 2, true), func(p *structs.ScalingPolicy) { p.Enabled = false }),
			expected: 2,
		},
		{
			name:     "a disabled policy did not scale the old count",
			existing: with(group("web", 5, true), func(p *structs.ScalingPolicy) { p.Enabled = false }),
			updated:  group("web", 2, true),
			expected: 2,
		},
		{
			name:     "the kept count is brought under the new maximum",
			existing: group("web", 8, true),
			updated:  with(group("web", 2, true), func(p *structs.ScalingPolicy) { p.Max = 6 }),
			expected: 6,
		},
		{
			name:     "the kept count is brought over the new minimum",
			existing: group("web", 2, true),
			updated:  with(group("web", 4, true), func(p *structs.ScalingPolicy) { p.Min = 3 }),
			expected: 3,
		},
		{
			name:     "a policy of the external engine keeps the count too",
			existing: with(group("web", 5, true), func(p *structs.ScalingPolicy) { p.Engine = structs.ScalingPolicyEngineExternal }),
			updated:  with(group("web", 2, true), func(p *structs.ScalingPolicy) { p.Engine = structs.ScalingPolicyEngineExternal }),
			expected: 5,
		},
		{
			name:        "preserve keeps the count of a group without a policy",
			existing:    group("web", 5, false),
			updated:     group("web", 2, false),
			preserveAll: true,
			expected:    5,
		},
		{
			name:        "preserve keeps a count outside the new bounds, as it did",
			existing:    group("web", 8, true),
			updated:     with(group("web", 2, true), func(p *structs.ScalingPolicy) { p.Max = 6 }),
			preserveAll: true,
			expected:    8,
		},
		{
			name:        "preserve brings a count stored before the limits under the largest count",
			existing:    group("web", 1<<62, false),
			updated:     group("web", 2, false),
			preserveAll: true,
			expected:    int(structs.MaxTaskGroupCount),
		},
		{
			name:        "preserve brings a stored count below zero to zero",
			existing:    group("web", -1, false),
			updated:     group("web", 2, false),
			preserveAll: true,
			expected:    0,
		},
		{
			name:     "a policy brings a count stored before the limits under its maximum",
			existing: group("web", 1<<62, true),
			updated:  with(group("web", 2, true), func(p *structs.ScalingPolicy) { p.Max = 6 }),
			expected: 6,
		},
		{
			name:     "a group the stored job does not have takes the count of the job spec",
			existing: group("api", 5, true),
			updated:  group("web", 2, true),
			expected: 2,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			existing := &structs.Job{TaskGroups: []*structs.TaskGroup{tt.existing}}
			updated := &structs.Job{TaskGroups: []*structs.TaskGroup{tt.updated}}

			keepScaledCounts(existing, updated, tt.preserveAll, tt.reset)

			must.Eq(t, tt.expected, updated.TaskGroups[0].Count)
		})
	}

	t.Run("a new job has nothing to keep", func(t *testing.T) {
		updated := &structs.Job{TaskGroups: []*structs.TaskGroup{group("web", 2, true)}}
		keepScaledCounts(nil, updated, false, false)
		must.Eq(t, 2, updated.TaskGroups[0].Count)
	})
}

func TestHandMadeScalingWarning(t *testing.T) {
	ci.Parallel(t)

	scaled := func(engine string, enabled bool) *structs.TaskGroup {
		return &structs.TaskGroup{Name: "web", Count: 2, Scaling: &structs.ScalingPolicy{
			Type: structs.ScalingPolicyTypeHorizontal, Min: 1, Max: 10, Enabled: enabled, Engine: engine,
			Checks: []*structs.ScalingCheck{{Name: "cpu", Metric: "norca.cpu", Strategy: "target-value",
				StrategyConfig: map[string]string{"target": "70"}}},
		}}
	}
	count := func(meta map[string]interface{}) *structs.JobScaleRequest {
		return &structs.JobScaleRequest{Count: pointer.Of(int64(5)), Meta: meta}
	}
	ownMeta := map[string]interface{}{"nomad_autoscaler.engine": structs.ScalingPolicyEngineBuiltin}

	tests := []struct {
		name          string
		group         *structs.TaskGroup
		args          *structs.JobScaleRequest
		byAutoscaler  bool
		defaultEngine string
		expected      string
	}{
		{
			name:     "a change by hand on a group of a built-in policy",
			group:    scaled(structs.ScalingPolicyEngineBuiltin, true),
			args:     count(nil),
			expected: scaledByPolicyWarning,
		},
		{
			name:          "the default engine decides for a policy without one",
			group:         scaled("", true),
			args:          count(nil),
			defaultEngine: structs.ScalingPolicyEngineBuiltin,
			expected:      scaledByPolicyWarning,
		},
		{
			name:         "the autoscaler's own change",
			group:        scaled(structs.ScalingPolicyEngineBuiltin, true),
			args:         count(ownMeta),
			byAutoscaler: true,
		},
		{
			// The meta of a request says nothing about its sender.
			name:     "a change by hand with the meta of the autoscaler",
			group:    scaled(structs.ScalingPolicyEngineBuiltin, true),
			args:     count(ownMeta),
			expected: scaledByPolicyWarning,
		},
		{
			name:  "a policy of the external engine",
			group: scaled(structs.ScalingPolicyEngineExternal, true),
			args:  count(nil),
		},
		{
			name:          "a policy without an engine while the default is external",
			group:         scaled("", true),
			args:          count(nil),
			defaultEngine: structs.ScalingPolicyEngineExternal,
		},
		{
			name:  "a disabled policy",
			group: scaled(structs.ScalingPolicyEngineBuiltin, false),
			args:  count(nil),
		},
		{
			name: "a policy without a check only bounds the count",
			group: &structs.TaskGroup{Name: "web", Count: 2, Scaling: &structs.ScalingPolicy{
				Type: structs.ScalingPolicyTypeHorizontal, Min: 1, Max: 10, Enabled: true,
			}},
			args:          count(nil),
			defaultEngine: structs.ScalingPolicyEngineBuiltin,
		},
		{
			name:  "a group without a policy",
			group: &structs.TaskGroup{Name: "web", Count: 2},
			args:  count(nil),
		},
		{
			name:  "an event without a count changes nothing",
			group: scaled(structs.ScalingPolicyEngineBuiltin, true),
			args:  &structs.JobScaleRequest{Message: "note"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			must.Eq(t, tt.expected, handMadeScalingWarning(tt.group, tt.args, tt.byAutoscaler, tt.defaultEngine))
		})
	}
}

// A revert registers the old version again, so a policy that is refused by now
// is refused in it too. The versions were stored before the checks were added.
func TestJobEndpoint_Revert_ScalingPolicyRefused(t *testing.T) {
	ci.Parallel(t)
	s, cleanup := TestServer(t, func(c *Config) {
		c.NumSchedulers = 0
		c.Autoscaler = autoscaler.DefaultConfig()
		c.Autoscaler.Enabled = true
	})
	defer cleanup()
	codec := rpcClient(t, s)
	testutil.WaitForLeader(t, s.RPC)

	for name, tt := range map[string]struct {
		change map[string]any
		err    string
	}{
		"impossible schedule": {change: map[string]any{"schedule": []any{map[string]any{"start": "0 0 30 2 *", "duration": "1h"}}}, err: "schedule"},
		"unknown target":      {change: map[string]any{"target": []any{map[string]any{"custom_object": []any{map[string]any{"name": "x"}}}}}, err: "custom_object"},
		"valid":               {},
	} {
		t.Run(name, func(t *testing.T) {
			job, policy := mock.JobWithScalingPolicy()
			policy.Engine = structs.ScalingPolicyEngineBuiltin
			policy.Policy = map[string]any{"check": []any{map[string]any{"cpu": []any{map[string]any{
				"metric": "norca.cpu", "strategy": []any{map[string]any{"target-value": []any{map[string]any{"target": 70}}}}}}}}}
			old := job.Copy()
			for k, v := range tt.change {
				old.TaskGroups[0].Scaling.Policy[k] = v
			}
			index, err := s.State().LatestIndex()
			must.NoError(t, err)
			must.NoError(t, s.State().UpsertJob(structs.MsgTypeTestSetup, index+1, nil, old))
			job.Meta = map[string]string{"v": "1"}
			must.NoError(t, s.State().UpsertJob(structs.MsgTypeTestSetup, index+2, nil, job))

			var resp structs.JobRegisterResponse
			err = msgpackrpc.CallWithCodec(codec, "Job.Revert", &structs.JobRevertRequest{JobID: job.ID, JobVersion: 0,
				WriteRequest: structs.WriteRequest{Region: "global", Namespace: job.Namespace}}, &resp)
			if tt.err == "" {
				must.NoError(t, err)
				return
			}
			must.ErrorContains(t, err, tt.err)
		})
	}
}

// A job whose policy names a source that is not open to its namespace, or has
// too many checks, is refused at plan and registration. The error names the
// group, the check and the source, or the number and the limit. The source is
// open again with the next configuration.
func TestJobEndpoint_ScalingSourcesAndChecks(t *testing.T) {
	ci.Parallel(t)
	source := func(namespace string) *autoscaler.Config {
		cfg := autoscaler.DefaultConfig()
		cfg.APMs = []*autoscaler.PluginConfig{{
			Name: "prom", Driver: "prometheus", Namespaces: []string{namespace},
			Config: map[string]string{"address": "http://127.0.0.1:1"},
		}}
		return cfg
	}
	s, cleanup := TestServer(t, func(c *Config) {
		c.NumSchedulers = 0
		c.Autoscaler = source("ops-*")
	})
	defer cleanup()
	codec := rpcClient(t, s)
	testutil.WaitForLeader(t, s.RPC)

	submit := func(job *structs.Job) (plan, register error) {
		write := structs.WriteRequest{Region: "global", Namespace: job.Namespace}
		plan = msgpackrpc.CallWithCodec(codec, "Job.Plan",
			&structs.JobPlanRequest{Job: job, WriteRequest: write}, &structs.JobPlanResponse{})
		register = msgpackrpc.CallWithCodec(codec, "Job.Register",
			&structs.JobRegisterRequest{Job: job, WriteRequest: write}, &structs.JobRegisterResponse{})
		return plan, register
	}
	check := map[string]any{"source": "prom", "query": "up", "strategy": "target-value", "target": 70}
	job := scalingJob(structs.ScalingPolicyEngineBuiltin, typedPolicyDocument(check))
	plan, register := submit(job.Copy())
	for _, err := range []error{plan, register} {
		must.ErrorContains(t, err, `task group "web": scaling policy invalid: check[cpu]: the source "prom" is not open to the namespace "default"`)
	}

	s.autoscaler.SetConfig(source("def*"))
	plan, register = submit(job.Copy())
	must.NoError(t, plan)
	must.NoError(t, register)

	doc := typedPolicyDocument(check)
	checks := map[string]any{}
	for i := range autoscaler.MaxChecks + 1 {
		checks[fmt.Sprintf("c%d", i)] = []any{map[string]any{"metric": "norca.cpu", "strategy": "target-value", "target": 70}}
	}
	doc["check"] = []any{checks}
	plan, register = submit(scalingJob(structs.ScalingPolicyEngineBuiltin, doc))
	for _, err := range []error{plan, register} {
		must.ErrorContains(t, err, `task group "web": scaling policy invalid: policy has 21 checks, at most 20 are allowed`)
	}
}
