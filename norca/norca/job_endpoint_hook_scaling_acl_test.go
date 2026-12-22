// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"errors"
	"fmt"
	"net/http"
	"net/rpc"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/acl"
	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/autoscaler"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
	msgpackrpc "github.com/hashicorp/net-rpc-msgpackrpc"
	"github.com/shoenig/test/must"
)

const (
	scalingACLKind        = "db.example.com/PostgresCluster"
	scalingACLClusterKind = "db.example.com/Shard"
)

// scalingACLJob returns a job of the default namespace whose group "web" has
// a builtin policy with the check "cpu" and, when target is not nil, a
// custom-object target block with it.
func scalingACLJob(check, target map[string]interface{}) *structs.Job {
	doc := typedPolicyDocument(check)
	if target != nil {
		doc["target"] = []interface{}{map[string]interface{}{
			autoscaler.TargetCustomObject: []interface{}{target},
		}}
	}
	return scalingJob(structs.ScalingPolicyEngineBuiltin, doc)
}

// metricCheck is a check reading the metric with the target-value strategy.
func metricCheck(metric string) map[string]interface{} {
	return map[string]interface{}{"metric": metric, "strategy": "target-value", "target": 70}
}

// queryCheck is a check of the nomad-apm source (no source given) with the
// query, the form of the plugin-based scaling.
func queryCheck(query string) map[string]interface{} {
	return map[string]interface{}{"query": query, "strategy": "target-value", "target": 70}
}

// scalingACLCalls runs Job.Register, Job.Plan and Job.Validate of the job
// with the token and returns their errors; that of Job.Validate is the error
// its reply carries.
func scalingACLCalls(t *testing.T, codec rpc.ClientCodec, job *structs.Job, token string) (register, plan error, validate string) {
	t.Helper()
	wr := structs.WriteRequest{Region: "global", Namespace: job.Namespace, AuthToken: token}
	register = msgpackrpc.CallWithCodec(codec, "Job.Register",
		&structs.JobRegisterRequest{Job: job.Copy(), WriteRequest: wr}, &structs.JobRegisterResponse{})
	plan = msgpackrpc.CallWithCodec(codec, "Job.Plan",
		&structs.JobPlanRequest{Job: job.Copy(), WriteRequest: wr}, &structs.JobPlanResponse{})
	var reply structs.JobValidateResponse
	must.NoError(t, msgpackrpc.CallWithCodec(codec, "Job.Validate",
		&structs.JobValidateRequest{Job: job.Copy(), WriteRequest: wr}, &reply))
	return register, plan, reply.Error
}

// scalingACLSetup starts an ACL server with the built-in autoscaler, the
// namespace "other" with the job "billing", the namespaced kind
// scalingACLKind with the object "billing" in "other", and the cluster-scoped
// kind scalingACLClusterKind.
func scalingACLSetup(t *testing.T) (*Server, *structs.ACLToken, rpc.ClientCodec) {
	t.Helper()
	s1, root, cleanupS1 := TestACLServer(t, testAutoscalerConfig)
	t.Cleanup(cleanupS1)
	codec := rpcClient(t, s1)
	testutil.WaitForLeader(t, s1.RPC)

	st := s1.fsm.State()
	ns := mock.Namespace()
	ns.Name = "other"
	must.NoError(t, st.UpsertNamespaces(1000, []*structs.Namespace{ns}))
	billing := mock.Job()
	billing.ID, billing.Namespace = "billing", "other"
	must.NoError(t, st.UpsertJob(structs.MsgTypeTestSetup, 1001, nil, billing))

	scale := &structs.ObjectKindScale{SpecPath: "spec.replicas"}
	must.NoError(t, st.UpsertObjectKind(structs.MsgTypeTestSetup, 1002, &structs.ObjectKind{
		Group: "db.example.com", Kind: "PostgresCluster", Namespaced: true, Schema: `{"type":"object"}`, Scale: scale,
	}))
	must.NoError(t, st.UpsertObjectKind(structs.MsgTypeTestSetup, 1003, &structs.ObjectKind{
		Group: "db.example.com", Kind: "Shard", Namespaced: false, Schema: `{"type":"object"}`, Scale: scale,
	}))
	must.NoError(t, st.UpsertCustomObject(structs.MsgTypeTestSetup, 1004, &structs.CustomObject{
		ID: "billing", Group: "db.example.com", Kind: "PostgresCluster", Namespace: "other", Name: "billing",
	}, 0))
	return s1, root, codec
}

// submitPolicy is the namespace rule that lets a token submit jobs to the
// default namespace.
func submitPolicy() string {
	return mock.NamespacePolicy(structs.DefaultNamespace, "",
		[]string{acl.NamespaceCapabilityReadJob, acl.NamespaceCapabilitySubmitJob})
}

// mustForbidden asserts that err is the coded 403 refusal with the message.
func mustForbidden(t *testing.T, err error, msg string) {
	t.Helper()
	must.ErrorContains(t, err, "403,"+msg)
	must.StrHasSuffix(t, msg, err.Error())
}

// mustPassGuard asserts that a deployment request passed the steering guard:
// it succeeded, or it got one of the answers that come after the guard, the
// endpoint's for a deployment that a previous request of the test ended, or
// the deployment watcher's for the made-up allocation IDs the tests report.
// Any other error, a refusal of the token included, fails the test.
func mustPassGuard(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		return
	}
	for _, after := range []string{
		"unknown alloc",
		structs.ErrDeploymentTerminalNoSetHealth.Error(),
		structs.ErrDeploymentTerminalNoFail.Error(),
	} {
		if strings.Contains(err.Error(), after) {
			return
		}
	}
	t.Fatalf("expected the request to pass the steering guard, got: %v", err)
}

// TestJobEndpoint_Register_ScalingCheckNamespace_ACL checks that a check
// naming a task group of another namespace through the
// /<group>/<job>@<namespace> suffix needs read-job in that namespace, for
// every form a check can name it in, at Job.Register, Job.Plan and
// Job.Validate; and that the refusal does not tell whether the group exists.
func TestJobEndpoint_Register_ScalingCheckNamespace_ACL(t *testing.T) {
	ci.Parallel(t)

	s1, root, codec := scalingACLSetup(t)
	st := s1.fsm.State()
	submitToken := mock.CreatePolicyAndToken(t, st, 1010, "submit", submitPolicy())
	readOtherToken := mock.CreatePolicyAndToken(t, st, 1011, "submit-read-other",
		submitPolicy()+mock.NamespacePolicy("other", "", []string{acl.NamespaceCapabilityReadJob}))

	const denied = `Permission denied: scaling policy of group "web": check "cpu" reads namespace "other", which needs read-job there`

	cases := []struct {
		name   string
		check  map[string]interface{}
		token  string
		denied bool
	}{
		{name: "D2 query of another namespace", check: queryCheck("taskgroup_avg_cpu-allocated/web/billing@other"), token: submitToken.SecretID, denied: true},
		{name: "built-in metric of another namespace", check: metricCheck("norca.cpu/web/billing@other"), token: submitToken.SecretID, denied: true},
		{name: "app value of another namespace", check: metricCheck("app.orders/web/billing@other"), token: submitToken.SecretID, denied: true},
		{name: "reported value of another namespace", check: metricCheck("reported.backlog/web/billing@other"), token: submitToken.SecretID, denied: true},
		{name: "group value of another namespace", check: metricCheck("group.app.orders/web/billing@other"), token: submitToken.SecretID, denied: true},
		{name: "D2 query with read-job there", check: queryCheck("taskgroup_avg_cpu-allocated/web/billing@other"), token: readOtherToken.SecretID},
		{name: "app value with read-job there", check: metricCheck("app.orders/web/billing@other"), token: readOtherToken.SecretID},
		{name: "reported value with read-job there", check: metricCheck("reported.backlog/web/billing@other"), token: readOtherToken.SecretID},
		{name: "no suffix", check: metricCheck("norca.cpu"), token: submitToken.SecretID},
		{name: "D2 short query", check: queryCheck("avg_cpu-allocated"), token: submitToken.SecretID},
		{name: "own namespace suffix", check: metricCheck("app.orders/api/billing@default"), token: submitToken.SecretID},
		{name: "management", check: metricCheck("app.orders/web/billing@other"), token: root.SecretID},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			register, plan, validate := scalingACLCalls(t, codec, scalingACLJob(tc.check, nil), tc.token)
			if tc.denied {
				mustForbidden(t, register, denied)
				mustForbidden(t, plan, denied)
				must.StrContains(t, validate, denied)
				return
			}
			must.NoError(t, register)
			must.NoError(t, plan)
			must.StrNotContains(t, validate, "Permission denied")
		})
	}

	// The refusal is the same whether the group of the other namespace
	// exists or not.
	existing, _, _ := scalingACLCalls(t, codec,
		scalingACLJob(metricCheck("app.orders/web/billing@other"), nil), submitToken.SecretID)
	missing, _, _ := scalingACLCalls(t, codec,
		scalingACLJob(metricCheck("app.orders/web/missing@other"), nil), submitToken.SecretID)
	must.EqError(t, missing, existing.Error())
	register, _, _ := scalingACLCalls(t, codec,
		scalingACLJob(metricCheck("app.orders/web/billing@missing"), nil), submitToken.SecretID)
	mustForbidden(t, register,
		`Permission denied: scaling policy of group "web": check "cpu" reads namespace "missing", which needs read-job there`)

	// The wildcard namespace is not a way around it: it needs read-job in
	// every namespace.
	register, _, _ = scalingACLCalls(t, codec,
		scalingACLJob(metricCheck("app.orders/web/billing@*"), nil), submitToken.SecretID)
	must.ErrorContains(t, register, `reads namespace "*", which needs read-job there`)
}

// TestJobEndpoint_Register_ScalingCheckNamespace_ACLDisabled checks that
// without ACLs a check may name a task group of any namespace, and a
// custom-object target an object of a known kind in any namespace.
func TestJobEndpoint_Register_ScalingCheckNamespace_ACLDisabled(t *testing.T) {
	ci.Parallel(t)

	s1, cleanupS1 := TestServer(t, testAutoscalerConfig)
	defer cleanupS1()
	codec := rpcClient(t, s1)
	testutil.WaitForLeader(t, s1.RPC)
	must.NoError(t, s1.fsm.State().UpsertObjectKind(structs.MsgTypeTestSetup, 1000, &structs.ObjectKind{
		Group: "db.example.com", Kind: "PostgresCluster", Namespaced: true, Schema: `{"type":"object"}`,
		Scale: &structs.ObjectKindScale{SpecPath: "spec.replicas"},
	}))

	register, plan, validate := scalingACLCalls(t, codec,
		scalingACLJob(metricCheck("app.orders/web/billing@other"), map[string]interface{}{
			"kind": scalingACLKind, "name": "billing", "namespace": "other",
		}), "")
	must.NoError(t, register)
	must.NoError(t, plan)
	must.StrNotContains(t, validate, "Permission denied")
}

// TestJobEndpoint_Register_ScalingObjectNamespace_ACL checks that a
// custom-object target in another namespace needs read-job there and the
// write capability on the kind there, the one CustomObject.Scale checks; that
// one of a cluster-scoped kind needs them in the namespace "*"; and that a
// target of a namespaced kind in the job's own namespace needs nothing more.
func TestJobEndpoint_Register_ScalingObjectNamespace_ACL(t *testing.T) {
	ci.Parallel(t)

	s1, root, codec := scalingACLSetup(t)
	st := s1.fsm.State()

	objectRule := func(ns, kind string, caps ...string) string {
		hcl := `namespace "` + ns + `" {` + "\n"
		if len(caps) > 0 {
			hcl += `  capabilities = ["` + caps[0] + `"]` + "\n"
		}
		hcl += `  object "` + kind + `" { capabilities = ["read", "write"] }` + "\n}\n"
		return hcl
	}
	readOther := mock.NamespacePolicy("other", "", []string{acl.NamespaceCapabilityReadJob})
	submitToken := mock.CreatePolicyAndToken(t, st, 1010, "submit", submitPolicy())
	readOtherToken := mock.CreatePolicyAndToken(t, st, 1011, "read-other", submitPolicy()+readOther)
	writeOnlyToken := mock.CreatePolicyAndToken(t, st, 1012, "write-only",
		submitPolicy()+objectRule("other", scalingACLKind))
	scaleOtherToken := mock.CreatePolicyAndToken(t, st, 1013, "scale-other",
		submitPolicy()+objectRule("other", scalingACLKind, acl.NamespaceCapabilityReadJob))
	clusterInOtherToken := mock.CreatePolicyAndToken(t, st, 1014, "cluster-in-other",
		submitPolicy()+objectRule("other", scalingACLClusterKind, acl.NamespaceCapabilityReadJob))
	clusterToken := mock.CreatePolicyAndToken(t, st, 1015, "cluster",
		submitPolicy()+objectRule("*", scalingACLClusterKind, acl.NamespaceCapabilityReadJob))

	const (
		deniedOther = `Permission denied: scaling policy of group "web": the custom-object target in namespace "other" ` +
			`needs read-job and the write capability on ` + scalingACLKind + ` there`
		deniedCluster = `Permission denied: scaling policy of group "web": the custom-object target of a cluster-scoped kind ` +
			`needs read-job and the write capability on ` + scalingACLClusterKind + ` in namespace "*"`
	)

	target := func(kind, name, ns string) map[string]interface{} {
		t := map[string]interface{}{"kind": kind, "name": name}
		if ns != "" {
			t["namespace"] = ns
		}
		return t
	}
	cases := []struct {
		name   string
		target map[string]interface{}
		token  string
		denied string
	}{
		{name: "other namespace, submit only", target: target(scalingACLKind, "billing", "other"), token: submitToken.SecretID, denied: deniedOther},
		{name: "other namespace, read-job only", target: target(scalingACLKind, "billing", "other"), token: readOtherToken.SecretID, denied: deniedOther},
		{name: "other namespace, write only", target: target(scalingACLKind, "billing", "other"), token: writeOnlyToken.SecretID, denied: deniedOther},
		{name: "other namespace, missing object", target: target(scalingACLKind, "ghost", "other"), token: readOtherToken.SecretID, denied: deniedOther},
		{name: "other namespace, read-job and write", target: target(scalingACLKind, "billing", "other"), token: scaleOtherToken.SecretID},
		{name: "own namespace", target: target(scalingACLKind, "billing", ""), token: submitToken.SecretID},
		{name: "own namespace named", target: target(scalingACLKind, "billing", structs.DefaultNamespace), token: submitToken.SecretID},
		{name: "cluster-scoped, grant in other only", target: target(scalingACLClusterKind, "s1", "other"), token: clusterInOtherToken.SecretID, denied: deniedCluster},
		{name: "cluster-scoped, own namespace", target: target(scalingACLClusterKind, "s1", ""), token: submitToken.SecretID, denied: deniedCluster},
		{name: "cluster-scoped, grant in *", target: target(scalingACLClusterKind, "s1", "other"), token: clusterToken.SecretID},
		{name: "management", target: target(scalingACLClusterKind, "s1", "other"), token: root.SecretID},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			job := scalingACLJob(metricCheck("norca.cpu"), tc.target)
			register, plan, validate := scalingACLCalls(t, codec, job, tc.token)
			if tc.denied != "" {
				mustForbidden(t, register, tc.denied)
				mustForbidden(t, plan, tc.denied)
				must.StrContains(t, validate, tc.denied)
				return
			}
			must.NoError(t, register)
			must.NoError(t, plan)
			must.StrNotContains(t, validate, "Permission denied")
		})
	}
}

// TestJobEndpoint_Revert_ScalingCheckNamespace_ACL checks that a revert to a
// version whose check reads another namespace needs read-job there, as its
// registration did: the revert registers the version again with the token
// of the revert.
func TestJobEndpoint_Revert_ScalingCheckNamespace_ACL(t *testing.T) {
	ci.Parallel(t)

	s1, _, codec := scalingACLSetup(t)
	st := s1.fsm.State()
	submitToken := mock.CreatePolicyAndToken(t, st, 1010, "submit", submitPolicy())
	readOtherToken := mock.CreatePolicyAndToken(t, st, 1011, "submit-read-other",
		submitPolicy()+mock.NamespacePolicy("other", "", []string{acl.NamespaceCapabilityReadJob}))

	// Version 0 reads the other namespace, version 1 does not.
	job := scalingACLJob(metricCheck("app.orders/web/billing@other"), nil)
	register, _, _ := scalingACLCalls(t, codec, job, readOtherToken.SecretID)
	must.NoError(t, register)
	job.TaskGroups[0].Scaling.Policy = typedPolicyDocument(metricCheck("norca.cpu"))
	job.TaskGroups[0].Scaling.Checks = nil
	register, _, _ = scalingACLCalls(t, codec, job, submitToken.SecretID)
	must.NoError(t, register)

	revert := func(token string) error {
		req := &structs.JobRevertRequest{
			JobID:        job.ID,
			JobVersion:   0,
			WriteRequest: structs.WriteRequest{Region: "global", Namespace: job.Namespace, AuthToken: token},
		}
		return msgpackrpc.CallWithCodec(codec, "Job.Revert", req, &structs.JobRegisterResponse{})
	}
	mustForbidden(t, revert(submitToken.SecretID),
		`Permission denied: scaling policy of group "web": check "cpu" reads namespace "other", which needs read-job there`)
	cur, err := st.JobByID(nil, job.Namespace, job.ID)
	must.NoError(t, err)
	must.Eq(t, uint64(1), cur.Version)

	must.NoError(t, revert(readOtherToken.SecretID))
	cur, err = st.JobByID(nil, job.Namespace, job.ID)
	must.NoError(t, err)
	must.Eq(t, uint64(2), cur.Version)
	must.Eq(t, "app.orders/web/billing@other", cur.TaskGroups[0].Scaling.Checks[0].Metric)
}

// TestJobEndpoint_Register_ScalingPolicyTarget checks that the server gives
// the policy of a group's scaling block the group itself as its target,
// whatever target the request sent, as the HTTP API does: a target naming
// the group of another namespace, a node group or a task would otherwise be
// stored and scaled, or would take the place of the policy of another job.
func TestJobEndpoint_Register_ScalingPolicyTarget(t *testing.T) {
	ci.Parallel(t)

	s1, root, codec := scalingACLSetup(t)
	st := s1.fsm.State()

	// The job "billing2" of the other namespace has a policy of its own.
	billing, _ := mock.JobWithScalingPolicy()
	billing.ID, billing.Namespace = "billing2", "other"
	billing.TaskGroups[0].Scaling.TargetTaskGroup(billing, billing.TaskGroups[0])
	must.NoError(t, st.UpsertJob(structs.MsgTypeTestSetup, 1005, nil, billing))
	billingTarget := billing.TaskGroups[0].Scaling.Target
	billingPolicy, err := st.ScalingPolicyByTargetAndType(nil, billingTarget, structs.ScalingPolicyTypeHorizontal)
	must.NoError(t, err)
	must.NotNil(t, billingPolicy)

	cases := []struct {
		name   string
		target map[string]string
	}{
		{name: "group of another namespace", target: map[string]string{
			structs.ScalingTargetNamespace: "other", structs.ScalingTargetJob: "billing2",
			structs.ScalingTargetGroup: billing.TaskGroups[0].Name}},
		{name: "node group", target: map[string]string{structs.ScalingTargetNodeGroup: "workers"}},
		{name: "task", target: map[string]string{
			structs.ScalingTargetNamespace: structs.DefaultNamespace, structs.ScalingTargetJob: "x",
			structs.ScalingTargetGroup: "web", structs.ScalingTargetTask: "web"}},
		{name: "none"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			job := scalingACLJob(metricCheck("norca.cpu"), nil)
			job.TaskGroups[0].Scaling.Target = tc.target
			own := map[string]string{
				structs.ScalingTargetNamespace: job.Namespace,
				structs.ScalingTargetJob:       job.ID,
				structs.ScalingTargetGroup:     "web",
			}

			register, plan, validate := scalingACLCalls(t, codec, job, root.SecretID)
			must.NoError(t, register)
			must.NoError(t, plan)
			must.Eq(t, "", validate)

			out, err := st.JobByID(nil, job.Namespace, job.ID)
			must.NoError(t, err)
			must.NotNil(t, out)
			must.Eq(t, own, out.TaskGroups[0].Scaling.Target)
			policy, err := st.ScalingPolicyByTargetAndType(nil, own, structs.ScalingPolicyTypeHorizontal)
			must.NoError(t, err)
			must.NotNil(t, policy)
			must.Eq(t, own, policy.Target)

			// The policy of the other namespace's job is untouched.
			after, err := st.ScalingPolicyByTargetAndType(nil, billingTarget, structs.ScalingPolicyTypeHorizontal)
			must.NoError(t, err)
			must.NotNil(t, after)
			must.Eq(t, billingPolicy.ID, after.ID)
			must.Eq(t, billingPolicy.ModifyIndex, after.ModifyIndex)
		})
	}
}

// TestJobEndpoint_Register_ScalingObjectUnknownKind checks that a
// custom-object target of a kind the servers do not know is refused at
// Job.Register, Job.Plan, Job.Validate and Job.Revert, for a token of the
// namespace and for a management token alike: the kind must be registered
// first.
func TestJobEndpoint_Register_ScalingObjectUnknownKind(t *testing.T) {
	ci.Parallel(t)

	s1, root, codec := scalingACLSetup(t)
	st := s1.fsm.State()
	submitToken := mock.CreatePolicyAndToken(t, st, 1010, "submit", submitPolicy())

	const unknown = `scaling policy of group "web": unknown kind db.example.com/Missing; register the kind first`
	target := map[string]interface{}{"kind": "db.example.com/Missing", "name": "x"}
	for _, token := range []string{submitToken.SecretID, root.SecretID} {
		register, plan, validate := scalingACLCalls(t, codec, scalingACLJob(metricCheck("norca.cpu"), target), token)
		must.ErrorContains(t, register, "400,"+unknown)
		must.ErrorContains(t, plan, "400,"+unknown)
		must.StrContains(t, validate, unknown)
	}

	// A version registered while its kind existed is not brought back by a
	// revert once the kind is gone.
	must.NoError(t, st.UpsertObjectKind(structs.MsgTypeTestSetup, 1020, &structs.ObjectKind{
		Group: "db.example.com", Kind: "Missing", Namespaced: true, Schema: `{"type":"object"}`,
		Scale: &structs.ObjectKindScale{SpecPath: "spec.replicas"},
	}))
	job := scalingACLJob(metricCheck("norca.cpu"), target)
	register, _, _ := scalingACLCalls(t, codec, job, submitToken.SecretID)
	must.NoError(t, register)
	job.TaskGroups[0].Scaling.Policy = typedPolicyDocument(metricCheck("norca.cpu"))
	register, _, _ = scalingACLCalls(t, codec, job, submitToken.SecretID)
	must.NoError(t, register)
	must.NoError(t, st.DeleteObjectKind(structs.MsgTypeTestSetup, 1030, "db.example.com", "Missing"))

	req := &structs.JobRevertRequest{
		JobID:        job.ID,
		JobVersion:   0,
		WriteRequest: structs.WriteRequest{Region: "global", Namespace: job.Namespace, AuthToken: submitToken.SecretID},
	}
	err := msgpackrpc.CallWithCodec(codec, "Job.Revert", req, &structs.JobRegisterResponse{})
	must.ErrorContains(t, err, "400,"+unknown)
}

// TestJobEndpoint_Register_ScalingCheckNamespace_DocumentChecks checks that
// a policy with a typed field set and its checks only in the policy document
// is checked for the checks of the document: the typed field does not take
// them out of the check. The builtin engine refuses this shape ("policy must
// have at least one check"); a policy of the external engine is not
// validated by the servers, and its engine reads the document.
func TestJobEndpoint_Register_ScalingCheckNamespace_DocumentChecks(t *testing.T) {
	ci.Parallel(t)

	s1, _, codec := scalingACLSetup(t)
	st := s1.fsm.State()
	submitToken := mock.CreatePolicyAndToken(t, st, 1010, "submit", submitPolicy())
	readOtherToken := mock.CreatePolicyAndToken(t, st, 1011, "submit-read-other",
		submitPolicy()+mock.NamespacePolicy("other", "", []string{acl.NamespaceCapabilityReadJob}))

	const denied = `Permission denied: scaling policy of group "web": check "cpu" reads namespace "other", which needs read-job there`

	cases := []struct {
		name  string
		check map[string]interface{}
		typed func(p *structs.ScalingPolicy)
	}{
		{
			name:  "typed evaluation interval, app value in the document",
			check: metricCheck("app.orders/web/billing@other"),
			typed: func(p *structs.ScalingPolicy) { p.EvaluationInterval = 10 * time.Second },
		},
		{
			name:  "typed on_check_error, D2 query in the document",
			check: queryCheck("taskgroup_avg_cpu-allocated/web/billing@other"),
			typed: func(p *structs.ScalingPolicy) { p.OnCheckError = structs.ScalingOnErrorFail },
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			job := scalingJob(structs.ScalingPolicyEngineExternal, typedPolicyDocument(tc.check))
			tc.typed(job.TaskGroups[0].Scaling)

			register, plan, validate := scalingACLCalls(t, codec, job, submitToken.SecretID)
			mustForbidden(t, register, denied)
			mustForbidden(t, plan, denied)
			must.StrContains(t, validate, denied)

			register, plan, validate = scalingACLCalls(t, codec, job, readOtherToken.SecretID)
			must.NoError(t, register)
			must.NoError(t, plan)
			must.StrNotContains(t, validate, "Permission denied")
		})
	}
}

// TestJobEndpoint_Register_ScalingCheckNamespace_AnySource checks that a
// suffixed query is checked whatever its source: a source that is not a
// nomad-apm alias when the job is registered may become one by a later
// configuration change, and the stored check would then read the other
// namespace without having been checked.
func TestJobEndpoint_Register_ScalingCheckNamespace_AnySource(t *testing.T) {
	ci.Parallel(t)

	s1, _, codec := scalingACLSetup(t)
	st := s1.fsm.State()
	submitToken := mock.CreatePolicyAndToken(t, st, 1010, "submit", submitPolicy())

	check := queryCheck("app.orders/web/billing@other")
	check["source"] = "usage-later"
	job := scalingJob(structs.ScalingPolicyEngineExternal, typedPolicyDocument(check))
	register, plan, _ := scalingACLCalls(t, codec, job, submitToken.SecretID)
	const denied = `Permission denied: scaling policy of group "web": check "cpu" reads namespace "other", which needs read-job there`
	mustForbidden(t, register, denied)
	mustForbidden(t, plan, denied)
}

// TestJobEndpoint_Register_ScalingCheckNamespace_MetricAndQuery checks that
// a check setting both a metric and a query is checked for both: the
// document's parser keeps the query, but an engine may read the metric.
func TestJobEndpoint_Register_ScalingCheckNamespace_MetricAndQuery(t *testing.T) {
	ci.Parallel(t)

	s1, _, codec := scalingACLSetup(t)
	st := s1.fsm.State()
	submitToken := mock.CreatePolicyAndToken(t, st, 1010, "submit", submitPolicy())

	check := queryCheck("taskgroup_avg_cpu-allocated/web/web@default")
	check["metric"] = "app.orders/web/billing@other"
	job := scalingJob(structs.ScalingPolicyEngineExternal, typedPolicyDocument(check))
	job.TaskGroups[0].Scaling.EvaluationInterval = 10 * time.Second
	register, plan, _ := scalingACLCalls(t, codec, job, submitToken.SecretID)
	const denied = `Permission denied: scaling policy of group "web": check "cpu" reads namespace "other", which needs read-job there`
	mustForbidden(t, register, denied)
	mustForbidden(t, plan, denied)
}

// TestJobEndpoint_Register_ScalingDocumentTarget_ACL checks that a nomad
// target block in the policy document, which takes precedence over the
// Target the servers set when the policy is evaluated, needs read-job and
// scale-job in the namespace it names: the checks read that group and an
// engine may scale it.
func TestJobEndpoint_Register_ScalingDocumentTarget_ACL(t *testing.T) {
	ci.Parallel(t)

	s1, _, codec := scalingACLSetup(t)
	st := s1.fsm.State()
	submitToken := mock.CreatePolicyAndToken(t, st, 1010, "submit", submitPolicy())
	readOtherToken := mock.CreatePolicyAndToken(t, st, 1011, "submit-read-other",
		submitPolicy()+mock.NamespacePolicy("other", "", []string{acl.NamespaceCapabilityReadJob}))
	scaleOtherToken := mock.CreatePolicyAndToken(t, st, 1012, "submit-scale-other",
		submitPolicy()+mock.NamespacePolicy("other", "",
			[]string{acl.NamespaceCapabilityReadJob, acl.NamespaceCapabilityScaleJob}))

	const denied = `Permission denied: scaling policy of group "web": the target block of the policy names ` +
		`namespace "other", which needs read-job and scale-job there`

	for _, engine := range []string{structs.ScalingPolicyEngineBuiltin, structs.ScalingPolicyEngineExternal} {
		t.Run(engine, func(t *testing.T) {
			doc := typedPolicyDocument(queryCheck("avg_cpu"))
			doc["target"] = []interface{}{map[string]interface{}{
				"nomad-target": []interface{}{map[string]interface{}{"Namespace": "other", "Job": "billing", "Group": "web"}},
			}}
			job := scalingJob(engine, doc)

			for _, token := range []string{submitToken.SecretID, readOtherToken.SecretID} {
				register, plan, validate := scalingACLCalls(t, codec, job, token)
				mustForbidden(t, register, denied)
				mustForbidden(t, plan, denied)
				must.StrContains(t, validate, denied)
			}

			register, plan, validate := scalingACLCalls(t, codec, job, scaleOtherToken.SecretID)
			must.NoError(t, register)
			must.NoError(t, plan)
			must.StrNotContains(t, validate, "Permission denied")
		})
	}
}

// TestJobEndpoint_ScalingNamespace_SteerTheRevert checks that the requests
// that steer the automatic revert of a job (Job.Stable, Deployment.Fail,
// Deployment.SetAllocHealth) need the rights of a registration for the
// version the revert would register again: a token without read-job in the
// other namespace cannot bring back, through the revert, a version that
// reads it.
func TestJobEndpoint_ScalingNamespace_SteerTheRevert(t *testing.T) {
	ci.Parallel(t)

	s1, _, codec := scalingACLSetup(t)
	st := s1.fsm.State()
	submitToken := mock.CreatePolicyAndToken(t, st, 1010, "submit", submitPolicy())
	readOtherToken := mock.CreatePolicyAndToken(t, st, 1011, "submit-read-other",
		submitPolicy()+mock.NamespacePolicy("other", "", []string{acl.NamespaceCapabilityReadJob}))

	// Version 0 reads the other namespace, version 1 does not.
	job := scalingACLJob(metricCheck("app.orders/web/billing@other"), nil)
	register, _, _ := scalingACLCalls(t, codec, job, readOtherToken.SecretID)
	must.NoError(t, register)
	job.TaskGroups[0].Scaling.Policy = typedPolicyDocument(metricCheck("norca.cpu"))
	register, _, _ = scalingACLCalls(t, codec, job, submitToken.SecretID)
	must.NoError(t, register)

	index, err := st.LatestIndex()
	must.NoError(t, err)
	d := mock.Deployment()
	d.Namespace, d.JobID, d.JobVersion = job.Namespace, job.ID, 1
	d.TaskGroups["web"].AutoRevert = true
	must.NoError(t, st.UpsertDeployment(index+1, d))

	write := func(token string) structs.WriteRequest {
		return structs.WriteRequest{Region: "global", Namespace: job.Namespace, AuthToken: token}
	}
	stable := func(version uint64, mark bool, token string) error {
		return msgpackrpc.CallWithCodec(codec, "Job.Stable", &structs.JobStabilityRequest{
			JobID: job.ID, JobVersion: version, Stable: mark, WriteRequest: write(token),
		}, &structs.JobStabilityResponse{})
	}
	fail := func(token string) error {
		return msgpackrpc.CallWithCodec(codec, "Deployment.Fail", &structs.DeploymentFailRequest{
			DeploymentID: d.ID, WriteRequest: write(token),
		}, &structs.DeploymentUpdateResponse{})
	}
	health := func(token string) error {
		return msgpackrpc.CallWithCodec(codec, "Deployment.SetAllocHealth", &structs.DeploymentAllocHealthRequest{
			DeploymentID: d.ID, UnhealthyAllocationIDs: []string{uuid.Generate()}, WriteRequest: write(token),
		}, &structs.DeploymentUpdateResponse{})
	}
	denied := `Permission denied: the automatic revert of job "` + job.ID + `" would register version 0 again: ` +
		`scaling policy of group "web": check "cpu" reads namespace "other", which needs read-job there`

	// Marking version 0 stable makes it what a revert registers.
	mustForbidden(t, stable(0, true, submitToken.SecretID), denied)
	must.NoError(t, stable(0, true, readOtherToken.SecretID))

	// Failing the deployment, or reporting an allocation unhealthy, would
	// now register version 0 again.
	mustForbidden(t, fail(submitToken.SecretID), denied)
	mustForbidden(t, health(submitToken.SecretID), denied)

	// A newer stable version without the read is the target instead.
	must.NoError(t, stable(1, true, submitToken.SecretID))
	mustPassGuard(t, health(submitToken.SecretID))

	// Marking it unstable again would bring version 0 back.
	mustForbidden(t, stable(1, false, submitToken.SecretID), denied)
	must.NoError(t, stable(1, false, readOtherToken.SecretID))
	mustPassGuard(t, health(readOtherToken.SecretID))

	// A registration that arms auto_revert lets the deployment of the new
	// version, when it fails, register version 0 again: it needs the rights
	// of that version, whether the update block is the group's or the
	// job's.
	registerJob := func(j *structs.Job, token string) error {
		return msgpackrpc.CallWithCodec(codec, "Job.Register",
			&structs.JobRegisterRequest{Job: j.Copy(), WriteRequest: write(token)}, &structs.JobRegisterResponse{})
	}
	groupArmed := job.Copy()
	groupArmed.TaskGroups[0].Update = structs.DefaultUpdateStrategy.Copy()
	groupArmed.TaskGroups[0].Update.AutoRevert = true
	jobArmed := job.Copy()
	jobArmed.Update.AutoRevert = true
	mustForbidden(t, registerJob(groupArmed, submitToken.SecretID), denied)
	mustForbidden(t, registerJob(jobArmed, submitToken.SecretID), denied)
	must.NoError(t, registerJob(groupArmed, readOtherToken.SecretID))

	// Without auto_revert, a failed deployment registers nothing again.
	unarmed := groupArmed.Copy()
	unarmed.TaskGroups[0].Update.AutoRevert = false
	must.NoError(t, registerJob(unarmed, submitToken.SecretID))
}

// TestDeployment_ScalingNamespace_SteerOnlyARevert checks that
// Deployment.Fail and Deployment.SetAllocHealth need the rights of a
// registration for the version the automatic revert would register again
// only when the request can start that revert: the deployment, or the job's
// current version, has auto_revert, and the request fails the deployment
// (Deployment.Fail, or an unhealthy allocation). Healthy allocations alone,
// or a deployment that reverts nothing, need no more than submit-job.
func TestDeployment_ScalingNamespace_SteerOnlyARevert(t *testing.T) {
	ci.Parallel(t)

	s1, _, codec := scalingACLSetup(t)
	st := s1.fsm.State()
	submitToken := mock.CreatePolicyAndToken(t, st, 1010, "submit", submitPolicy())
	readOtherToken := mock.CreatePolicyAndToken(t, st, 1011, "submit-read-other",
		submitPolicy()+mock.NamespacePolicy("other", "", []string{acl.NamespaceCapabilityReadJob}))

	// Version 0 reads the other namespace and is stable; version 1 does not
	// read it and has no auto_revert.
	job := scalingACLJob(metricCheck("app.orders/web/billing@other"), nil)
	register, _, _ := scalingACLCalls(t, codec, job, readOtherToken.SecretID)
	must.NoError(t, register)
	job.TaskGroups[0].Scaling.Policy = typedPolicyDocument(metricCheck("norca.cpu"))
	register, _, _ = scalingACLCalls(t, codec, job, submitToken.SecretID)
	must.NoError(t, register)

	write := func(token string) structs.WriteRequest {
		return structs.WriteRequest{Region: "global", Namespace: job.Namespace, AuthToken: token}
	}
	must.NoError(t, msgpackrpc.CallWithCodec(codec, "Job.Stable", &structs.JobStabilityRequest{
		JobID: job.ID, JobVersion: 0, Stable: true, WriteRequest: write(readOtherToken.SecretID),
	}, &structs.JobStabilityResponse{}))

	// Two deployments of version 1, one of them with auto_revert.
	index, err := st.LatestIndex()
	must.NoError(t, err)
	deployment := func(autoRevert bool) *structs.Deployment {
		d := mock.Deployment()
		d.Namespace, d.JobID, d.JobVersion = job.Namespace, job.ID, 1
		d.TaskGroups["web"].AutoRevert = autoRevert
		index++
		must.NoError(t, st.UpsertDeployment(index, d))
		return d
	}
	armed, unarmed := deployment(true), deployment(false)

	fail := func(d *structs.Deployment, token string) error {
		return msgpackrpc.CallWithCodec(codec, "Deployment.Fail", &structs.DeploymentFailRequest{
			DeploymentID: d.ID, WriteRequest: write(token),
		}, &structs.DeploymentUpdateResponse{})
	}
	healthy := func(d *structs.Deployment, token string) error {
		return msgpackrpc.CallWithCodec(codec, "Deployment.SetAllocHealth", &structs.DeploymentAllocHealthRequest{
			DeploymentID: d.ID, HealthyAllocationIDs: []string{uuid.Generate()}, WriteRequest: write(token),
		}, &structs.DeploymentUpdateResponse{})
	}
	unhealthy := func(d *structs.Deployment, token string) error {
		return msgpackrpc.CallWithCodec(codec, "Deployment.SetAllocHealth", &structs.DeploymentAllocHealthRequest{
			DeploymentID: d.ID, HealthyAllocationIDs: []string{uuid.Generate()},
			UnhealthyAllocationIDs: []string{uuid.Generate()}, WriteRequest: write(token),
		}, &structs.DeploymentUpdateResponse{})
	}
	denied := `Permission denied: the automatic revert of job "` + job.ID + `" would register version 0 again: ` +
		`scaling policy of group "web": check "cpu" reads namespace "other", which needs read-job there`

	// Healthy allocations cannot fail the deployment.
	mustPassGuard(t, healthy(armed, submitToken.SecretID))
	// An unhealthy allocation, or failing it, reverts the armed deployment.
	mustForbidden(t, unhealthy(armed, submitToken.SecretID), denied)
	mustForbidden(t, fail(armed, submitToken.SecretID), denied)
	// The other deployment reverts nothing when it fails.
	mustPassGuard(t, unhealthy(unarmed, submitToken.SecretID))
	mustPassGuard(t, fail(unarmed, submitToken.SecretID))

	// With read-job in the other namespace every request is allowed.
	mustPassGuard(t, healthy(armed, readOtherToken.SecretID))
	mustPassGuard(t, unhealthy(armed, readOtherToken.SecretID))

	// The deployment watcher also reverts when the job's current version
	// has auto_revert in the failed group: then a deployment without it in
	// its own state is guarded too.
	armedJob := job.Copy()
	armedJob.TaskGroups[0].Update = structs.DefaultUpdateStrategy.Copy()
	armedJob.TaskGroups[0].Update.AutoRevert = true
	register, _, _ = scalingACLCalls(t, codec, armedJob, readOtherToken.SecretID)
	must.NoError(t, register)
	mustForbidden(t, unhealthy(unarmed, submitToken.SecretID), denied)
	mustForbidden(t, fail(unarmed, submitToken.SecretID), denied)
	mustPassGuard(t, healthy(unarmed, submitToken.SecretID))

	mustPassGuard(t, fail(armed, readOtherToken.SecretID))
}

// TestJobEndpoint_ScalingNamespace_StableOnlyWhenArmed checks that Job.Stable
// needs the rights of a registration for the version a revert would register
// only when a revert can follow from it: the job's current version, or an
// active deployment of the job, has auto_revert. A later registration that
// arms auto_revert is checked against the revert target of its own time.
func TestJobEndpoint_ScalingNamespace_StableOnlyWhenArmed(t *testing.T) {
	ci.Parallel(t)

	s1, _, codec := scalingACLSetup(t)
	st := s1.fsm.State()
	submitToken := mock.CreatePolicyAndToken(t, st, 1010, "submit", submitPolicy())
	readOtherToken := mock.CreatePolicyAndToken(t, st, 1011, "submit-read-other",
		submitPolicy()+mock.NamespacePolicy("other", "", []string{acl.NamespaceCapabilityReadJob}))

	write := func(token string) structs.WriteRequest {
		return structs.WriteRequest{Region: "global", Namespace: structs.DefaultNamespace, AuthToken: token}
	}
	registerJob := func(j *structs.Job, token string) error {
		return msgpackrpc.CallWithCodec(codec, "Job.Register",
			&structs.JobRegisterRequest{Job: j.Copy(), WriteRequest: write(token)}, &structs.JobRegisterResponse{})
	}
	stable := func(j *structs.Job, version uint64, mark bool, token string) error {
		return msgpackrpc.CallWithCodec(codec, "Job.Stable", &structs.JobStabilityRequest{
			JobID: j.ID, JobVersion: version, Stable: mark, WriteRequest: write(token),
		}, &structs.JobStabilityResponse{})
	}
	denied := func(j *structs.Job) string {
		return `Permission denied: the automatic revert of job "` + j.ID + `" would register version 0 again: ` +
			`scaling policy of group "web": check "cpu" reads namespace "other", which needs read-job there`
	}
	armed := func(j *structs.Job) *structs.Job {
		out := j.Copy()
		out.TaskGroups[0].Update = structs.DefaultUpdateStrategy.Copy()
		out.TaskGroups[0].Update.AutoRevert = true
		return out
	}

	// Version 0 reads the other namespace, version 1 does not; neither has
	// auto_revert, and nothing is stable yet.
	job := scalingACLJob(metricCheck("app.orders/web/billing@other"), nil)
	must.NoError(t, registerJob(job, readOtherToken.SecretID))
	job.TaskGroups[0].Scaling.Policy = typedPolicyDocument(metricCheck("norca.cpu"))
	must.NoError(t, registerJob(job, submitToken.SecretID))

	// mustStay asserts that the job is still the version, whose live scaling
	// policy reads no other namespace: marking version 0 changed its flag
	// only.
	mustStay := func(version uint64) {
		t.Helper()
		stored, err := st.JobByID(nil, job.Namespace, job.ID)
		must.NoError(t, err)
		must.Eq(t, version, stored.Version)
		iter, err := st.ScalingPoliciesByJob(nil, job.Namespace, job.ID, "")
		must.NoError(t, err)
		for raw := iter.Next(); raw != nil; raw = iter.Next() {
			must.StrNotContains(t, fmt.Sprint(raw.(*structs.ScalingPolicy).Policy), "@other")
		}
	}

	// Nothing reverts: marking version 0 stable needs no more than submit-job,
	// and it does not make version 0 the job.
	must.NoError(t, stable(job, 0, true, submitToken.SecretID))
	mustStay(1)

	// The registration that arms auto_revert is checked against that target.
	mustForbidden(t, registerJob(armed(job), submitToken.SecretID), denied(job))
	must.NoError(t, registerJob(armed(job), readOtherToken.SecretID))

	// With an armed current version, Job.Stable is checked.
	must.NoError(t, stable(job, 0, false, readOtherToken.SecretID))
	mustForbidden(t, stable(job, 0, true, submitToken.SecretID), denied(job))

	// With an unarmed current version but an active deployment with
	// auto_revert, too; once the deployment is no longer active, not.
	must.NoError(t, registerJob(job, submitToken.SecretID))
	stored, err := st.JobByID(nil, job.Namespace, job.ID)
	must.NoError(t, err)
	index, err := st.LatestIndex()
	must.NoError(t, err)
	d := mock.Deployment()
	d.Namespace, d.JobID, d.JobVersion, d.JobCreateIndex = job.Namespace, job.ID, stored.Version, stored.CreateIndex
	d.TaskGroups["web"].AutoRevert = true
	must.NoError(t, st.UpsertDeployment(index+1, d))
	mustForbidden(t, stable(job, 0, true, submitToken.SecretID), denied(job))

	failed := d.Copy()
	failed.Status = structs.DeploymentStatusFailed
	must.NoError(t, st.UpsertDeployment(index+2, failed))
	must.NoError(t, stable(job, 0, true, submitToken.SecretID))
	mustStay(stored.Version)
}

// TestJobEndpoint_ScalingNamespace_StableOfAnOlderVersion checks that
// Job.Stable of a version other than the current one, allowed to a
// submit-only token while nothing can revert, changes only that version's
// flag: the older version does not take the job's place, so it neither arms
// auto_revert nor makes its scaling policy, which reads another namespace,
// the live one.
func TestJobEndpoint_ScalingNamespace_StableOfAnOlderVersion(t *testing.T) {
	ci.Parallel(t)

	s1, _, codec := scalingACLSetup(t)
	st := s1.fsm.State()
	submitToken := mock.CreatePolicyAndToken(t, st, 1010, "submit", submitPolicy())
	readOtherToken := mock.CreatePolicyAndToken(t, st, 1011, "submit-read-other",
		submitPolicy()+mock.NamespacePolicy("other", "", []string{acl.NamespaceCapabilityReadJob}))

	write := func(token string) structs.WriteRequest {
		return structs.WriteRequest{Region: "global", Namespace: structs.DefaultNamespace, AuthToken: token}
	}
	registerJob := func(j *structs.Job, token string) {
		t.Helper()
		must.NoError(t, msgpackrpc.CallWithCodec(codec, "Job.Register",
			&structs.JobRegisterRequest{Job: j.Copy(), WriteRequest: write(token)}, &structs.JobRegisterResponse{}))
	}
	stable := func(j *structs.Job, version uint64, mark bool, token string) error {
		return msgpackrpc.CallWithCodec(codec, "Job.Stable", &structs.JobStabilityRequest{
			JobID: j.ID, JobVersion: version, Stable: mark, WriteRequest: write(token),
		}, &structs.JobStabilityResponse{})
	}

	// v0 reads the other namespace, v1 has auto_revert, v2 is current and
	// has neither; v0 and v1 are stable.
	job := scalingACLJob(metricCheck("app.orders/web/billing@other"), nil)
	registerJob(job, readOtherToken.SecretID)
	job.TaskGroups[0].Scaling.Policy = typedPolicyDocument(metricCheck("norca.cpu"))
	armed := job.Copy()
	armed.TaskGroups[0].Update = structs.DefaultUpdateStrategy.Copy()
	armed.TaskGroups[0].Update.AutoRevert = true
	registerJob(armed, readOtherToken.SecretID)
	registerJob(job, readOtherToken.SecretID)
	must.NoError(t, stable(job, 0, true, readOtherToken.SecretID))
	must.NoError(t, stable(job, 1, true, readOtherToken.SecretID))

	// mustStayV2 asserts that v2 is still the job, without auto_revert, and
	// that the live scaling policy is v2's, which reads no other namespace.
	mustStayV2 := func() {
		t.Helper()
		stored, err := st.JobByID(nil, job.Namespace, job.ID)
		must.NoError(t, err)
		must.Eq(t, uint64(2), stored.Version)
		must.False(t, armsAutoRevert(stored))
		iter, err := st.ScalingPoliciesByJob(nil, job.Namespace, job.ID, "")
		must.NoError(t, err)
		raw := iter.Next()
		must.NotNil(t, raw)
		live := raw.(*structs.ScalingPolicy)
		must.Eq(t, stored.TaskGroups[0].Scaling.ID, live.ID)
		must.StrNotContains(t, fmt.Sprint(live.Policy), "@other")
	}
	mustStayV2()

	// Marking the armed v1 unstable moves the revert target to v0, but
	// nothing can revert: v1 does not become the job.
	must.NoError(t, stable(job, 1, false, submitToken.SecretID))
	mustStayV2()

	// Marking v0 stable again does not make its policy live.
	must.NoError(t, stable(job, 0, false, readOtherToken.SecretID))
	must.NoError(t, stable(job, 0, true, submitToken.SecretID))
	mustStayV2()
	versions, err := st.JobVersionsByID(nil, job.Namespace, job.ID)
	must.NoError(t, err)
	must.Len(t, 3, versions)
	must.True(t, armsAutoRevert(versions[1]))
	must.True(t, versions[2].Stable)
}

// TestJobEndpoint_Scale_SteerTheRevert checks that a Job.Scale that starts a
// deployment of a version with auto_revert, a scale up of a group with no
// allocation of the version, needs the rights of a registration for the
// version a failure of that deployment would register again; and that a
// scale that starts no such deployment, or the built-in autoscaler's own
// scale, needs nothing more.
func TestJobEndpoint_Scale_SteerTheRevert(t *testing.T) {
	ci.Parallel(t)

	s1, _, codec := scalingACLSetup(t)
	st := s1.fsm.State()
	scaleToken := mock.CreatePolicyAndToken(t, st, 1010, "scale",
		mock.NamespacePolicy(structs.DefaultNamespace, "", []string{acl.NamespaceCapabilityScaleJob}))
	scaleReadOtherToken := mock.CreatePolicyAndToken(t, st, 1011, "scale-read-other",
		mock.NamespacePolicy(structs.DefaultNamespace, "", []string{acl.NamespaceCapabilityScaleJob})+
			mock.NamespacePolicy("other", "", []string{acl.NamespaceCapabilityReadJob}))

	// Version 0 reads the other namespace and is stable.
	job := scalingACLJob(metricCheck("app.orders/web/billing@other"), nil)
	job.TaskGroups[0].Scaling.Min = 0
	index := uint64(1020)
	must.NoError(t, st.UpsertJob(structs.MsgTypeTestSetup, index, nil, job.Copy()))
	index++
	must.NoError(t, st.UpdateJobStability(index, job.Namespace, job.ID, 0, true))

	// upsert stores the next version of the job: it does not read the other
	// namespace, its group "web" is at count 0, and its update block arms
	// auto_revert when armed is set.
	upsert := func(armed bool) *structs.Job {
		t.Helper()
		next := job.Copy()
		next.TaskGroups[0].Scaling.Policy = typedPolicyDocument(metricCheck("norca.cpu"))
		next.TaskGroups[0].Count = 0
		next.TaskGroups[0].Update = structs.DefaultUpdateStrategy.Copy()
		next.TaskGroups[0].Update.AutoRevert = armed
		index++
		must.NoError(t, st.UpsertJob(structs.MsgTypeTestSetup, index, nil, next))
		stored, err := st.JobByID(nil, job.Namespace, job.ID)
		must.NoError(t, err)
		return stored
	}
	scale := func(count int64, token string) error {
		return msgpackrpc.CallWithCodec(codec, "Job.Scale", &structs.JobScaleRequest{
			JobID:  job.ID,
			Target: map[string]string{structs.ScalingTargetGroup: "web"},
			Count:  &count,
			WriteRequest: structs.WriteRequest{
				Region: "global", Namespace: job.Namespace, AuthToken: token,
			},
		}, &structs.JobRegisterResponse{})
	}

	// A scale up from 0 of an armed version starts its deployment, whose
	// failure registers version 0 again.
	v1 := upsert(true)
	must.Eq(t, uint64(1), v1.Version)
	mustForbidden(t, scale(1, scaleToken.SecretID), `Permission denied: the automatic revert of job "`+job.ID+
		`" would register version 0 again: scaling policy of group "web": check "cpu" reads namespace "other", which needs read-job there`)
	must.NoError(t, scale(1, scaleReadOtherToken.SecretID))

	// A scale down starts no deployment.
	must.NoError(t, scale(0, scaleToken.SecretID))

	// A group that runs allocations of the version gets no new deployment.
	alloc := mock.Alloc()
	alloc.Namespace, alloc.JobID, alloc.TaskGroup = job.Namespace, job.ID, "web"
	alloc.Job = v1
	alloc.ClientStatus = structs.AllocClientStatusRunning
	index++
	must.NoError(t, st.UpsertAllocs(structs.MsgTypeTestSetup, index, []*structs.Allocation{alloc}))
	must.NoError(t, scale(1, scaleToken.SecretID))

	// A version without auto_revert reverts nothing when its deployment
	// fails.
	upsert(false)
	must.NoError(t, scale(1, scaleToken.SecretID))

	// The built-in autoscaler scales with its own identity, as the server
	// does: its scale up of an armed version from 0 is not refused.
	upsert(true)
	secret := s1.getAutoscalerSecret()
	must.NotEq(t, "", secret)
	must.NoError(t, scale(1, secret))
}

// TestJobEndpoint_Scale_SteerTheRevert_BoundPolicies checks that a Job.Scale
// that starts a deployment of a version with auto_revert runs the whole
// steering guard of such a registration: for a job with ACL policies bound
// to it, the token must hold them, as for Job.Stable, Deployment.Fail and
// Deployment.SetAllocHealth; a scale that starts no such deployment does not
// need them.
func TestJobEndpoint_Scale_SteerTheRevert_BoundPolicies(t *testing.T) {
	ci.Parallel(t)

	s1, _, codec := scalingACLSetup(t)
	st := s1.fsm.State()

	// A job whose policy reads only its own namespace, with a policy bound
	// to it.
	job := scalingACLJob(metricCheck("norca.cpu"), nil)
	job.TaskGroups[0].Scaling.Min = 0
	job.TaskGroups[0].Count = 0
	job.TaskGroups[0].Update = structs.DefaultUpdateStrategy.Copy()
	job.TaskGroups[0].Update.AutoRevert = true
	must.NoError(t, st.UpsertJob(structs.MsgTypeTestSetup, 1010, nil, job.Copy()))
	bound := &structs.ACLPolicy{
		Name:   "job-policy",
		Rules:  `namespace "*" { policy = "write" }`,
		JobACL: &structs.JobACL{Namespace: job.Namespace, JobID: job.ID},
	}
	bound.SetHash()
	must.NoError(t, st.UpsertACLPolicies(structs.MsgTypeTestSetup, 1011, []*structs.ACLPolicy{bound}))
	scaleToken := mock.CreatePolicyAndToken(t, st, 1012, "scale",
		mock.NamespacePolicy(structs.DefaultNamespace, "", []string{acl.NamespaceCapabilityScaleJob}))
	holderToken := mock.CreateToken(t, st, 1013, []string{"scale", "job-policy"})

	scale := func(count int64, token string) error {
		return msgpackrpc.CallWithCodec(codec, "Job.Scale", &structs.JobScaleRequest{
			JobID:  job.ID,
			Target: map[string]string{structs.ScalingTargetGroup: "web"},
			Count:  &count,
			WriteRequest: structs.WriteRequest{
				Region: "global", Namespace: job.Namespace, AuthToken: token,
			},
		}, &structs.JobRegisterResponse{})
	}

	// The scale up from 0 starts the armed deployment.
	err := scale(1, scaleToken.SecretID)
	must.ErrorContains(t, err, "403,Permission denied")
	must.ErrorContains(t, err, `"job-policy"`)
	must.NoError(t, scale(1, holderToken.SecretID))

	// A scale down starts none.
	must.NoError(t, scale(0, scaleToken.SecretID))

	// Nor does a scale up of a version without auto_revert.
	unarmed := job.Copy()
	unarmed.TaskGroups[0].Update.AutoRevert = false
	must.NoError(t, st.UpsertJob(structs.MsgTypeTestSetup, 1020, nil, unarmed))
	must.NoError(t, scale(1, scaleToken.SecretID))
}

// TestJobEndpoint_Scale_SteerTheRevert_TargetIsCurrent checks that a scale
// that starts an armed deployment is not refused when the revert target is
// the job's current version itself: a failure of that deployment reverts
// nothing, so the policy of the current version, which reads another
// namespace and was checked when it was registered, does not stop a
// scale-job token.
func TestJobEndpoint_Scale_SteerTheRevert_TargetIsCurrent(t *testing.T) {
	ci.Parallel(t)

	s1, _, codec := scalingACLSetup(t)
	st := s1.fsm.State()
	scaleToken := mock.CreatePolicyAndToken(t, st, 1010, "scale",
		mock.NamespacePolicy(structs.DefaultNamespace, "", []string{acl.NamespaceCapabilityScaleJob}))

	// The only version reads the other namespace, has auto_revert, is
	// stable and is at count 0.
	job := scalingACLJob(metricCheck("app.orders/web/billing@other"), nil)
	job.TaskGroups[0].Scaling.Min = 0
	job.TaskGroups[0].Count = 0
	job.TaskGroups[0].Update = structs.DefaultUpdateStrategy.Copy()
	job.TaskGroups[0].Update.AutoRevert = true
	must.NoError(t, st.UpsertJob(structs.MsgTypeTestSetup, 1020, nil, job.Copy()))
	must.NoError(t, st.UpdateJobStability(1021, job.Namespace, job.ID, 0, true))

	count := int64(1)
	must.NoError(t, msgpackrpc.CallWithCodec(codec, "Job.Scale", &structs.JobScaleRequest{
		JobID:  job.ID,
		Target: map[string]string{structs.ScalingTargetGroup: "web"},
		Count:  &count,
		WriteRequest: structs.WriteRequest{
			Region: "global", Namespace: job.Namespace, AuthToken: scaleToken.SecretID,
		},
	}, &structs.JobRegisterResponse{}))
}

// TestDeployment_ScalingNamespace_HealthyMarksStable checks that a
// SetAllocHealth with healthy allocations only, which can make the
// deployment succeed and so mark its version stable, is checked like
// Job.Stable of that version: for a deployment of an older version it moves
// the revert target of an armed job, for one of the current version it does
// not.
func TestDeployment_ScalingNamespace_HealthyMarksStable(t *testing.T) {
	ci.Parallel(t)

	s1, _, codec := scalingACLSetup(t)
	st := s1.fsm.State()
	submitToken := mock.CreatePolicyAndToken(t, st, 1010, "submit", submitPolicy())
	readOtherToken := mock.CreatePolicyAndToken(t, st, 1011, "submit-read-other",
		submitPolicy()+mock.NamespacePolicy("other", "", []string{acl.NamespaceCapabilityReadJob}))
	write := func(token string) structs.WriteRequest {
		return structs.WriteRequest{Region: "global", Namespace: structs.DefaultNamespace, AuthToken: token}
	}

	// v0 reads the other namespace; v1, the current version, does not and
	// has auto_revert. Nothing is stable.
	job := scalingACLJob(metricCheck("app.orders/web/billing@other"), nil)
	register, _, _ := scalingACLCalls(t, codec, job, readOtherToken.SecretID)
	must.NoError(t, register)
	job.TaskGroups[0].Scaling.Policy = typedPolicyDocument(metricCheck("norca.cpu"))
	job.TaskGroups[0].Update = structs.DefaultUpdateStrategy.Copy()
	job.TaskGroups[0].Update.AutoRevert = true
	register, _, _ = scalingACLCalls(t, codec, job, readOtherToken.SecretID)
	must.NoError(t, register)

	index, err := st.LatestIndex()
	must.NoError(t, err)
	deployment := func(version uint64) *structs.Deployment {
		d := mock.Deployment()
		d.Namespace, d.JobID, d.JobVersion = job.Namespace, job.ID, version
		index++
		must.NoError(t, st.UpsertDeployment(index, d))
		return d
	}
	older, current := deployment(0), deployment(1)
	healthy := func(d *structs.Deployment, token string) error {
		return msgpackrpc.CallWithCodec(codec, "Deployment.SetAllocHealth", &structs.DeploymentAllocHealthRequest{
			DeploymentID: d.ID, HealthyAllocationIDs: []string{uuid.Generate()}, WriteRequest: write(token),
		}, &structs.DeploymentUpdateResponse{})
	}

	mustForbidden(t, healthy(older, submitToken.SecretID), `Permission denied: the automatic revert of job "`+job.ID+
		`" would register version 0 again: scaling policy of group "web": check "cpu" reads namespace "other", which needs read-job there`)
	mustPassGuard(t, healthy(older, readOtherToken.SecretID))
	mustPassGuard(t, healthy(current, submitToken.SecretID))
}

// TestDeployment_ScalingNamespace_PromoteMarksStable checks that
// Deployment.Promote, which can make the deployment succeed and so mark its
// version stable, is checked like Job.Stable of that version: promoting the
// healthy canaries of a superseded deployment moves the revert target of an
// armed job, promoting those of the current version's deployment does not.
func TestDeployment_ScalingNamespace_PromoteMarksStable(t *testing.T) {
	ci.Parallel(t)

	s1, _, codec := scalingACLSetup(t)
	st := s1.fsm.State()
	submitToken := mock.CreatePolicyAndToken(t, st, 1010, "submit", submitPolicy())
	readOtherToken := mock.CreatePolicyAndToken(t, st, 1011, "submit-read-other",
		submitPolicy()+mock.NamespacePolicy("other", "", []string{acl.NamespaceCapabilityReadJob}))
	write := func(token string) structs.WriteRequest {
		return structs.WriteRequest{Region: "global", Namespace: structs.DefaultNamespace, AuthToken: token}
	}

	// v0 reads the other namespace; v1, the current version, does not and
	// has auto_revert. Nothing is stable.
	job := scalingACLJob(metricCheck("app.orders/web/billing@other"), nil)
	register, _, _ := scalingACLCalls(t, codec, job, readOtherToken.SecretID)
	must.NoError(t, register)
	job.TaskGroups[0].Scaling.Policy = typedPolicyDocument(metricCheck("norca.cpu"))
	job.TaskGroups[0].Update = structs.DefaultUpdateStrategy.Copy()
	job.TaskGroups[0].Update.AutoRevert = true
	register, _, _ = scalingACLCalls(t, codec, job, readOtherToken.SecretID)
	must.NoError(t, register)

	// Each version has an active deployment with one healthy canary.
	index, err := st.LatestIndex()
	must.NoError(t, err)
	deployment := func(version uint64) *structs.Deployment {
		v, err := st.JobByIDAndVersion(nil, job.Namespace, job.ID, version)
		must.NoError(t, err)
		d := mock.Deployment()
		d.Namespace, d.JobID, d.JobVersion, d.JobCreateIndex = job.Namespace, job.ID, version, v.CreateIndex
		canary := mock.Alloc()
		canary.Namespace, canary.JobID, canary.Job, canary.TaskGroup = job.Namespace, job.ID, v, "web"
		canary.DeploymentID = d.ID
		canary.DeploymentStatus = &structs.AllocDeploymentStatus{Healthy: pointer.Of(true), Canary: true}
		canary.ClientStatus = structs.AllocClientStatusRunning
		d.TaskGroups["web"].DesiredCanaries = 1
		d.TaskGroups["web"].PlacedCanaries = []string{canary.ID}
		index++
		must.NoError(t, st.UpsertDeployment(index, d))
		index++
		must.NoError(t, st.UpsertAllocs(structs.MsgTypeTestSetup, index, []*structs.Allocation{canary}))
		return d
	}
	older, current := deployment(0), deployment(1)
	promote := func(d *structs.Deployment, token string) error {
		return msgpackrpc.CallWithCodec(codec, "Deployment.Promote", &structs.DeploymentPromoteRequest{
			DeploymentID: d.ID, All: true, WriteRequest: write(token),
		}, &structs.DeploymentUpdateResponse{})
	}

	mustForbidden(t, promote(older, submitToken.SecretID), `Permission denied: the automatic revert of job "`+job.ID+
		`" would register version 0 again: scaling policy of group "web": check "cpu" reads namespace "other", which needs read-job there`)
	must.NoError(t, promote(older, readOtherToken.SecretID))
	must.NoError(t, promote(current, submitToken.SecretID))
}

// TestCodedScalingNamespaceError checks that only a refusal of the token is
// answered with 403; any other error, such as one of the state, stays as it
// is.
func TestCodedScalingNamespaceError(t *testing.T) {
	ci.Parallel(t)

	must.NoError(t, codedScalingNamespaceError(nil))
	denied := fmt.Errorf("%w: scaling policy of group %q", structs.ErrPermissionDenied, "web")
	must.EqError(t, codedScalingNamespaceError(denied),
		structs.NewErrRPCCoded(http.StatusForbidden, denied.Error()).Error())
	other := errors.New("state lookup failed")
	must.Eq(t, other, codedScalingNamespaceError(other))
}

// TestCheckScalingNamespaces_NoForeignLookup checks that the refusal of a
// check naming another namespace is decided without the state: nothing of
// what exists there can show in the answer.
func TestCheckScalingNamespaces_NoForeignLookup(t *testing.T) {
	ci.Parallel(t)

	policy, err := acl.Parse(submitPolicy())
	must.NoError(t, err)
	aclObj, err := acl.NewACL(false, []*acl.Policy{policy})
	must.NoError(t, err)

	job := scalingACLJob(metricCheck("app.orders/web/billing@other"), nil)
	err = checkScalingNamespaces(aclObj, nil, job)
	must.ErrorIs(t, err, structs.ErrPermissionDenied)
	must.ErrorContains(t, err, `reads namespace "other"`)
}
