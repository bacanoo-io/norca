// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"strings"
	"testing"

	msgpackrpc "github.com/hashicorp/net-rpc-msgpackrpc"
	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/acl"
	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
)

// callJobRequests sends the job to the three endpoints that work on the job of
// a request and returns their errors.
func callJobRequests(call func(method string, args, reply any) error, job *structs.Job, token string) map[string]error {
	wr := structs.WriteRequest{Region: "global", Namespace: structs.DefaultNamespace, AuthToken: token}
	return map[string]error{
		"Job.Validate": call("Job.Validate", &structs.JobValidateRequest{Job: job, WriteRequest: wr}, &structs.JobValidateResponse{}),
		"Job.Plan":     call("Job.Plan", &structs.JobPlanRequest{Job: job, WriteRequest: wr}, &structs.JobPlanResponse{}),
		"Job.Plan with DryRunCapacity": call("Job.Plan",
			&structs.JobPlanRequest{Job: job, DryRunCapacity: true, WriteRequest: wr}, &structs.JobPlanResponse{}),
		"Job.Register": call("Job.Register", &structs.JobRegisterRequest{Job: job, WriteRequest: wr}, &structs.JobRegisterResponse{}),
		"Job.Register with DryRunCapacity": call("Job.Register",
			&structs.JobRegisterRequest{Job: job, DryRunCapacity: true, WriteRequest: wr}, &structs.JobRegisterResponse{}),
	}
}

func TestJob_NilEntries_Refused(t *testing.T) {
	ci.Parallel(t)

	s1, root, cleanup := TestACLServer(t, func(c *Config) { c.NumSchedulers = 0 })
	defer cleanup()
	testutil.WaitForLeader(t, s1.RPC)
	codec := rpcClient(t, s1)
	call := func(method string, args, reply any) error {
		return msgpackrpc.CallWithCodec(codec, method, args, reply)
	}

	cases := map[string]func(j *structs.Job){
		"TaskGroups[0]":             func(j *structs.Job) { j.TaskGroups = []*structs.TaskGroup{nil} },
		"TaskGroups[0].Tasks[0]":    func(j *structs.Job) { j.TaskGroups[0].Tasks = []*structs.Task{nil} },
		"Constraints[0]":            func(j *structs.Job) { j.Constraints = []*structs.Constraint{nil} },
		"Spreads[0]":                func(j *structs.Job) { j.Spreads = []*structs.Spread{nil} },
		"TaskGroups[0].Networks[0]": func(j *structs.Job) { j.TaskGroups[0].Networks = structs.Networks{nil} },
		"TaskGroups[0].Services[0]": func(j *structs.Job) { j.TaskGroups[0].Services = []*structs.Service{nil} },
		"TaskGroups[0].Colocate[0]": func(j *structs.Job) { j.TaskGroups[0].Colocate = []*structs.AllocAffinity{nil} },
		`TaskGroups[0].Volumes["data"]`: func(j *structs.Job) {
			j.TaskGroups[0].Volumes = map[string]*structs.VolumeRequest{"data": nil}
		},
		"TaskGroups[0].Tasks[0].Templates[0]": func(j *structs.Job) {
			j.TaskGroups[0].Tasks[0].Templates = []*structs.Template{nil}
		},
		"TaskGroups[0].Tasks[0].Resources.Devices[0]": func(j *structs.Job) {
			j.TaskGroups[0].Tasks[0].Resources.Devices = structs.ResourceDevices{nil}
		},
	}
	for path, change := range cases {
		job := mock.Job()
		change(job)
		for request, err := range callJobRequests(call, job, root.SecretID) {
			must.ErrorContains(t, err, "empty entry: "+path, must.Sprint(request))
		}
	}
	for request, err := range callJobRequests(call, nil, root.SecretID) {
		must.ErrorContains(t, err, "ob", must.Sprint(request)) // "missing job", "Job required"
		must.StrNotContains(t, err.Error(), errRPCPanic.Error(), must.Sprint(request))
	}
}

// A caller without the capability learns nothing about its job and costs the
// servers no work on it, also at a server that is not the leader.
func TestJob_CapabilityBeforeTheJob(t *testing.T) {
	ci.Parallel(t)

	conf := func(c *Config) {
		c.NumSchedulers = 0
		c.BootstrapExpect = 2
		c.ACLEnabled = true
	}
	s1, cleanup1 := TestServer(t, conf)
	defer cleanup1()
	s2, cleanup2 := TestServer(t, conf)
	defer cleanup2()
	TestJoin(t, s1, s2)
	testutil.WaitForLeader(t, s1.RPC)
	testutil.WaitForLeader(t, s2.RPC)
	leader, follower := s1, s2
	if !s1.IsLeader() {
		leader, follower = s2, s1
	}
	root := mock.ACLManagementToken()
	must.NoError(t, leader.RPC("ACL.Bootstrap", &structs.ACLTokenBootstrapRequest{
		BootstrapSecret: root.SecretID, WriteRequest: structs.WriteRequest{Region: "global"}}, &structs.ACLTokenUpsertResponse{}))
	testutil.WaitForResult(func() (bool, error) {
		token, err := follower.State().ACLTokenBySecretID(nil, root.SecretID)
		return token != nil, err
	}, func(err error) { t.Fatalf("the token is not at the follower: %v", err) })
	reader := mock.CreatePolicyAndToken(t, leader.State(), 1000, "reader",
		mock.NamespacePolicy(structs.DefaultNamespace, "", []string{acl.NamespaceCapabilityReadJob}))

	bad := mock.Job()
	bad.TaskGroups[0].ReschedulePolicy = &structs.ReschedulePolicy{Attempts: 1, DelayFunction: "no such function"}
	for _, s := range []*Server{leader, follower} {
		for request, err := range callJobRequests(s.RPC, bad, "") {
			what := must.Sprintf("%s, leader %v", request, s == leader)
			must.Error(t, err, what)
			// The error of the leader has a prefix at the follower.
			must.Eq(t, structs.ErrPermissionDenied.Error(), strings.TrimPrefix(err.Error(), "rpc error: "), what)
		}
	}
	for request, err := range callJobRequests(leader.RPC, bad, reader.SecretID) {
		if request == "Job.Validate" {
			must.NoError(t, err) // the errors of the job are in the answer
			continue
		}
		must.EqError(t, err, structs.ErrPermissionDenied.Error(), must.Sprint(request))
	}
	for _, s := range []*Server{leader, follower} {
		for request, err := range callJobRequests(s.RPC, bad, root.SecretID) {
			if request == "Job.Validate" {
				must.NoError(t, err)
				continue
			}
			must.ErrorContains(t, err, "Invalid delay function", must.Sprint(request))
		}
	}
}

// A client node is not trusted: what it sends is checked before it is stored.
func TestNode_UnusableData_Refused(t *testing.T) {
	ci.Parallel(t)

	s1, cleanup := TestServer(t, func(c *Config) { c.NumSchedulers = 0 })
	defer cleanup()
	testutil.WaitForLeader(t, s1.RPC)
	codec := rpcClient(t, s1)
	wr := structs.WriteRequest{Region: "global"}

	cases := []struct {
		want   string
		change func(n *structs.Node)
	}{
		{"NodeResources.Devices[0]", func(n *structs.Node) { n.NodeResources.Devices = []*structs.NodeDeviceResource{nil} }},
		{"NodeResources.NodeNetworks[0]", func(n *structs.Node) { n.NodeResources.NodeNetworks = []*structs.NodeNetworkResource{nil} }},
		{"has no address", func(n *structs.Node) {
			n.NodeResources.NodeNetworks = []*structs.NodeNetworkResource{{Mode: "host", Device: "eth9"}}
		}},
		{"is not a single address", func(n *structs.Node) { n.NodeResources.Networks[0].CIDR = "0.0.0.0/0" }},
	}
	for _, tc := range cases {
		node := mock.Node()
		tc.change(node)
		err := msgpackrpc.CallWithCodec(codec, "Node.Register",
			&structs.NodeRegisterRequest{Node: node, WriteRequest: wr}, &structs.NodeUpdateResponse{})
		must.ErrorContains(t, err, tc.want)
		stored, err := s1.State().NodeByID(nil, node.ID)
		must.NoError(t, err)
		must.Nil(t, stored)
	}

	node := mock.Node()
	must.NoError(t, msgpackrpc.CallWithCodec(codec, "Node.Register",
		&structs.NodeRegisterRequest{Node: node, WriteRequest: wr}, &structs.NodeUpdateResponse{}))
	err := msgpackrpc.CallWithCodec(codec, "Node.EmitEvents", &structs.EmitNodeEventsRequest{
		NodeEvents: map[string][]*structs.NodeEvent{node.ID: {nil}}, WriteRequest: wr}, &structs.EmitNodeEventsResponse{})
	must.ErrorContains(t, err, "empty entry")

	alloc := mock.Alloc()
	alloc.NodeID = node.ID
	alloc.TaskStates = map[string]*structs.TaskState{"web": nil}
	for _, allocs := range [][]*structs.Allocation{{nil}, {alloc}} {
		err = msgpackrpc.CallWithCodec(codec, "Node.UpdateAlloc",
			&structs.AllocUpdateRequest{Alloc: allocs, WriteRequest: wr}, &structs.GenericResponse{})
		must.ErrorContains(t, err, "empty entry")
	}

	// A task without a lifecycle has a nil entry in the resources.
	alloc.TaskStates = map[string]*structs.TaskState{"web": {State: structs.TaskStateRunning}}
	alloc.AllocatedResources.TaskLifecycles = map[string]*structs.TaskLifecycleConfig{"web": nil}
	must.NoError(t, s1.State().UpsertJobSummary(999, mock.JobSummary(alloc.JobID)))
	must.NoError(t, s1.State().UpsertAllocs(structs.MsgTypeTestSetup, 1000, []*structs.Allocation{alloc}))
	must.NoError(t, s1.State().UpdateNodeStatus(structs.MsgTypeTestSetup, 1001, node.ID, structs.NodeStatusReady, 0, nil))
	must.NoError(t, msgpackrpc.CallWithCodec(codec, "Node.UpdateAlloc",
		&structs.AllocUpdateRequest{Alloc: []*structs.Allocation{alloc}, WriteRequest: wr}, &structs.GenericResponse{}))
}
