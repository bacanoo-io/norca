// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
	"github.com/hashicorp/go-hclog"
	msgpackrpc "github.com/hashicorp/net-rpc-msgpackrpc"
	"github.com/hashicorp/raft"
	"github.com/shoenig/test/must"
)

// The address of the image in the source of vmStoreObject.
const testVMImageURL = "https://images.example.com/debian-13.qcow2"

// imageSource asks as the client does, over the wire.
func (c *certTest) imageSource(token, allocID, task string) (*structs.VMImageSource, error) {
	var resp structs.VMImageSourceResponse
	err := msgpackrpc.CallWithCodec(rpcClient(c.t, c.s), "VM.ImageSource", &structs.VMImageSourceRequest{
		AllocID: allocID, Task: task, QueryOptions: structs.QueryOptions{Region: "global", AuthToken: token},
	}, &resp)
	return resp.Image, err
}

// vmNode adds a node to the state.
func (c *certTest) vmNode() *structs.Node {
	c.t.Helper()
	node := mock.Node()
	must.NoError(c.t, c.s.State().UpsertNode(structs.MsgTypeTestSetup, 2000, node))
	return node
}

// vmAlloc adds an allocation of the job to the state, as the job is stored now.
func (c *certTest) vmAlloc(job *structs.Job, node *structs.Node, change func(*structs.Allocation)) *structs.Allocation {
	c.t.Helper()
	alloc := newVMAlloc(c.storedJob(job), node)
	if change != nil {
		change(alloc)
	}
	must.NoError(c.t, c.s.State().UpsertAllocs(structs.MsgTypeTestSetup, 2001, []*structs.Allocation{alloc}))
	return alloc
}

func newVMAlloc(job *structs.Job, node *structs.Node) *structs.Allocation {
	alloc := mock.Alloc()
	alloc.Job, alloc.JobID, alloc.Namespace = job, job.ID, job.Namespace
	alloc.TaskGroup, alloc.NodeID = "vm", node.ID
	alloc.Name = structs.AllocName(job.ID, "vm", 0)
	return alloc
}

// Two refusals for the node of the allocation. The last words tell the client
// that it is refused.
const (
	allocationHasEnded = "the allocation has ended: Permission denied"
	allocationHasNoVM  = "the allocation has no VM with this name: Permission denied"
)

// mustRefuse checks an answer that is final for the client.
func mustRefuse(t *testing.T, err error, code int, text string) {
	t.Helper()
	got, msg, ok := structs.CodeFromRPCCodedErr(err)
	must.True(t, ok, must.Sprintf("%v", err))
	must.Eq(t, code, got)
	must.StrContains(t, msg, text)
	must.StrNotContains(t, msg, "://")
}

// Only the node of the allocation gets the address. All others get one answer,
// also for an allocation that is not there.
func TestVMImageSource_OwnAllocationOnly(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := vmJobServer(t)
	defer cleanup()

	job := vmJob(nil)
	_, err := c.registerVMJob(job)
	must.NoError(t, err)
	node, other := c.vmNode(), c.vmNode()
	alloc := c.vmAlloc(job, node, nil)

	image, err := c.imageSource(node.SecretID, alloc.ID, "vm")
	must.NoError(t, err)
	must.Eq(t, &structs.VMImageSource{Name: "company/debian-13", Digest: testVMImageDigest, URL: testVMImageURL, Format: "qcow2"}, image)

	submitter := mock.CreatePolicyAndToken(t, c.s.State(), 2002, "submitter", `namespace "default" { policy = "write" }`)
	workload, _, err := c.s.encrypter.SignClaims(alloc.ToTaskIdentityClaims(nil, "vm"))
	must.NoError(t, err)
	for name, token := range map[string]string{
		"another node": other.SecretID, "administrator": c.token, "submitter": submitter.SecretID, "the task": workload,
		"nobody": "", "unknown": uuid.Generate(), "the ID of the node": node.ID, "no token": "x",
	} {
		for _, id := range []string{alloc.ID, uuid.Generate(), alloc.ID[:8], ""} {
			image, err := c.imageSource(token, id, "vm")
			must.EqError(t, err, structs.ErrPermissionDenied.Error(), must.Sprintf("%s, allocation %q", name, id))
			must.Nil(t, image)
		}
		// Nor does a task that is not there give another answer.
		_, err := c.imageSource(token, alloc.ID, "other")
		must.EqError(t, err, structs.ErrPermissionDenied.Error(), must.Sprint(name))
	}
	for _, id := range []string{uuid.Generate(), alloc.ID[:8], ""} {
		_, err := c.imageSource(node.SecretID, id, "vm")
		must.EqError(t, err, structs.ErrPermissionDenied.Error(), must.Sprint(id))
	}
}

// Without ACLs the secret of the node is asked for too.
func TestVMImageSource_WithoutACLs(t *testing.T) {
	ci.Parallel(t)
	s, cleanup := TestServer(t, func(c *Config) { c.NumSchedulers = 0 })
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)
	waitOperatorKinds(t, s)
	c := &certTest{t: t, s: s}
	c.writeVMStore("company", func(spec map[string]any) { spec["default"] = true })

	job := vmJob(nil)
	_, err := c.registerVMJob(job)
	must.NoError(t, err)
	node, other := c.vmNode(), c.vmNode()
	alloc := c.vmAlloc(job, node, nil)
	image, err := c.imageSource(node.SecretID, alloc.ID, "vm")
	must.NoError(t, err)
	must.Eq(t, testVMImageURL, image.URL)
	for _, token := range []string{"", other.SecretID, uuid.Generate()} {
		_, err := c.imageSource(token, alloc.ID, "vm")
		must.EqError(t, err, structs.ErrPermissionDenied.Error())
	}
}

// The digest is that of the version of the job that the allocation runs, not of
// the newest one.
func TestVMImageSource_FromTheJobOfTheAllocation(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := vmJobServer(t)
	defer cleanup()
	node := c.vmNode()

	const newURL = "https://images.example.com/debian-13-new.qcow2"
	newImage := func(spec map[string]any) {
		setVMImage(testVMImageDigest2)(spec)
		spec["image"].(map[string]any)["debian-13"].(map[string]any)["url"] = newURL
	}
	job := vmJob(nil)
	_, err := c.registerVMJob(job)
	must.NoError(t, err)
	before := c.vmAlloc(job, node, nil)
	c.writeVMStore("company", newImage)
	_, err = c.registerVMJob(job)
	must.NoError(t, err)
	after := c.vmAlloc(job, node, nil)

	image, err := c.imageSource(node.SecretID, after.ID, "vm")
	must.NoError(t, err)
	must.Eq(t, testVMImageDigest2, image.Digest)
	must.Eq(t, newURL, image.URL)
	_, err = c.imageSource(node.SecretID, before.ID, "vm")
	mustRefuse(t, err, 404, `the source "company" has another image with the name "debian-13" now`)

	// The source has the old image again: now it is the other way round.
	c.writeVMStore("company", setVMImage(testVMImageDigest))
	image, err = c.imageSource(node.SecretID, before.ID, "vm")
	must.NoError(t, err)
	must.Eq(t, testVMImageDigest, image.Digest)
	must.Eq(t, testVMImageURL, image.URL)
	_, err = c.imageSource(node.SecretID, after.ID, "vm")
	mustRefuse(t, err, 404, `the source "company" has another image with the name "debian-13" now`)
}

func TestVMImageSource_DigestIsGone(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := vmJobServer(t)
	defer cleanup()
	node := c.vmNode()
	job := vmJob(nil)
	_, err := c.registerVMJob(job)
	must.NoError(t, err)
	alloc := c.vmAlloc(job, node, nil)

	c.writeVMStore("company", setVMImage(testVMImageDigest2))
	_, err = c.imageSource(node.SecretID, alloc.ID, "vm")
	mustRefuse(t, err, 404, `the source "company" has another image with the name "debian-13" now: submit the job again`)

	c.writeVMStore("company", func(spec map[string]any) {
		images := spec["image"].(map[string]any)
		images["debian-14"] = images["debian-13"]
		delete(images, "debian-13")
	})
	_, err = c.imageSource(node.SecretID, alloc.ID, "vm")
	mustRefuse(t, err, 404, `the source "company" has no image "debian-13"`)
}

func TestVMImageSource_NamespaceTakenAway(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := vmJobServer(t)
	defer cleanup()
	node := c.vmNode()
	job := vmJob(nil)
	_, err := c.registerVMJob(job)
	must.NoError(t, err)
	alloc := c.vmAlloc(job, node, nil)

	const refusal = `the namespace "default" can use no source of images with the name "company"`
	c.writeVMStore("company", func(spec map[string]any) { spec["namespaces"] = []any{"prod"} })
	_, denied := c.imageSource(node.SecretID, alloc.ID, "vm")
	mustRefuse(t, denied, structs.VMImageNoSourceCode, refusal)
	c.deleteVMStore("company")
	_, err = c.imageSource(node.SecretID, alloc.ID, "vm")
	must.EqError(t, err, denied.Error())

	// It does not matter if the source is the default one still.
	c.writeVMStore("company", func(spec map[string]any) { spec["namespaces"] = []any{"default"} })
	_, err = c.imageSource(node.SecretID, alloc.ID, "vm")
	must.NoError(t, err)
}

// An allocation that has ended loads no image. One that the servers do not hear
// of for some time, or on a node that is down or drained, can still run.
func TestVMImageSource_EndedAllocation(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := vmJobServer(t)
	defer cleanup()
	job := vmJob(nil)
	last := vmJob(func(_ *structs.TaskGroup, task *structs.Task) {
		task.Lifecycle = &structs.TaskLifecycleConfig{Hook: structs.TaskLifecycleHookPoststop}
	})
	last.TaskGroups[0].Tasks = append(last.TaskGroups[0].Tasks, otherTask("main"))
	last.Canonicalize()
	for _, job := range []*structs.Job{job, last} {
		_, err := c.registerVMJob(job)
		must.NoError(t, err)
	}

	const run, stop, evict = structs.AllocDesiredStatusRun, structs.AllocDesiredStatusStop, structs.AllocDesiredStatusEvict
	const pending, running, dead = structs.TaskStatePending, structs.TaskStateRunning, structs.TaskStateDead
	tests := []struct {
		job             *structs.Job
		desired, client string
		state           string // of the VM, as the client has told it
		ended           bool
	}{
		{job, run, structs.AllocClientStatusPending, pending, false},
		{job, run, structs.AllocClientStatusRunning, running, false},
		{job, run, structs.AllocClientStatusUnknown, running, false},
		// "alloc restart -all-tasks" starts a dead task again, and the servers
		// hear of it later.
		{job, run, structs.AllocClientStatusRunning, dead, false},
		{job, run, structs.AllocClientStatusComplete, dead, true},
		{job, run, structs.AllocClientStatusFailed, dead, true},
		{job, run, structs.AllocClientStatusFailed, pending, true}, // its client ends it
		{job, run, structs.AllocClientStatusLost, running, true},
		{job, stop, structs.AllocClientStatusRunning, running, true},
		{job, evict, structs.AllocClientStatusRunning, running, true},

		// The VM starts when the other tasks have ended: after the servers
		// have stopped the allocation, and also after one of the others has
		// failed, which the client reports as the end of the allocation.
		{last, run, structs.AllocClientStatusFailed, pending, false},
		{last, run, structs.AllocClientStatusFailed, running, false},
		{last, run, structs.AllocClientStatusFailed, "", false},
		{last, run, structs.AllocClientStatusFailed, dead, true},
		{last, run, structs.AllocClientStatusComplete, dead, true},
		{last, stop, structs.AllocClientStatusRunning, pending, false},
		{last, run, structs.AllocClientStatusRunning, dead, false},
		{last, evict, structs.AllocClientStatusRunning, pending, false},
		{last, stop, structs.AllocClientStatusFailed, pending, false},
		{last, stop, structs.AllocClientStatusFailed, dead, true},
		{last, stop, structs.AllocClientStatusComplete, dead, true},
		{last, stop, structs.AllocClientStatusComplete, "", true},
		// The node is back, and ends what it has.
		{last, stop, structs.AllocClientStatusLost, pending, false},
		{last, stop, structs.AllocClientStatusLost, dead, true},
	}
	for _, node := range []func(*structs.Node){
		func(*structs.Node) {},
		func(n *structs.Node) { n.Status = structs.NodeStatusDown },
		func(n *structs.Node) {
			n.DrainStrategy = &structs.DrainStrategy{}
			n.SchedulingEligibility = structs.NodeSchedulingIneligible
		},
	} {
		n := mock.Node()
		node(n)
		must.NoError(t, c.s.State().UpsertNode(structs.MsgTypeTestSetup, 2000, n))
		for _, tc := range tests {
			alloc := c.vmAlloc(tc.job, n, func(a *structs.Allocation) {
				a.DesiredStatus, a.ClientStatus = tc.desired, tc.client
				if tc.state != "" {
					a.TaskStates = map[string]*structs.TaskState{"vm": {State: tc.state}}
				}
			})
			image, err := c.imageSource(n.SecretID, alloc.ID, "vm")
			if tc.ended {
				must.EqError(t, err, allocationHasEnded, must.Sprintf("%s, %s, %s", tc.desired, tc.client, tc.state))
				must.Nil(t, image)
				continue
			}
			must.NoError(t, err, must.Sprintf("%s, %s, %s", tc.desired, tc.client, tc.state))
			must.Eq(t, testVMImageURL, image.URL)
		}
	}
}

// A node gets nothing for a task that is no VM, or whose image the servers did
// not check.
func TestVMImageSource_OtherTasks(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := vmJobServer(t)
	defer cleanup()
	node := c.vmNode()
	job := vmJob(func(tg *structs.TaskGroup, _ *structs.Task) {
		tg.Tasks = append(tg.Tasks, otherTask("logs"))
		tg.Tasks[1].Config = map[string]any{"image": "company/debian-13", "image_digest": testVMImageDigest}
	})
	_, err := c.registerVMJob(job)
	must.NoError(t, err)
	alloc := c.vmAlloc(job, node, nil)
	for _, task := range []string{"logs", "other", ""} {
		_, err := c.imageSource(node.SecretID, alloc.ID, task)
		must.EqError(t, err, allocationHasNoVM)
	}

	for name, config := range map[string]map[string]any{
		"no config":      nil,
		"no digest":      {"image": "company/debian-13"},
		"no source":      {"image": "debian-13", "image_digest": testVMImageDigest},
		"an address":     {"image": "https://u:s3cret@h/d.qcow2", "image_digest": testVMImageDigest},
		"no text":        {"image": 5, "image_digest": testVMImageDigest},
		"a wrong digest": {"image": "company/debian-13", "image_digest": "s3cret"},
	} {
		alloc := c.vmAlloc(job, node, func(a *structs.Allocation) {
			a.Job = a.Job.Copy()
			a.Job.TaskGroups[0].Tasks[0].Config = config
		})
		image, err := c.imageSource(node.SecretID, alloc.ID, "vm")
		want := "has no image with its source and its digest: submit the job again"
		if name == "a wrong digest" {
			want = "another image with the name"
		}
		mustRefuse(t, err, 404, want)
		must.StrNotContains(t, err.Error(), "s3cret", must.Sprint(name))
		must.Nil(t, image)
	}

	// Another fault in the config does not matter: the servers that stored the
	// job knew the key.
	alloc = c.vmAlloc(job, node, func(a *structs.Allocation) {
		a.Job = a.Job.Copy()
		a.Job.TaskGroups[0].Tasks[0].Config["later"] = true
	})
	_, err = c.imageSource(node.SecretID, alloc.ID, "vm")
	must.NoError(t, err)
}

// A refusal is final for the client. So only the leader refuses: a server that
// is behind passes the request on, also if it may give an old answer.
func TestVMImageSource_ForwardedToTheLeader(t *testing.T) {
	ci.Parallel(t)
	leader, root, cleanup := TestACLServer(t, func(c *Config) { c.NumSchedulers = 0 })
	defer cleanup()
	testutil.WaitForLeader(t, leader.RPC)
	follower, _, cleanupFollower := TestACLServer(t, func(c *Config) { c.NumSchedulers, c.BootstrapExpect = 0, 0 })
	defer cleanupFollower()
	TestJoin(t, leader, follower)
	waitForSuffrage(t, leader, map[*Server]raft.ServerSuffrage{follower: raft.Voter})
	testutil.WaitForLeader(t, follower.RPC)
	waitOperatorKinds(t, leader)
	c := &certTest{t: t, s: leader, token: root.SecretID}
	c.writeVMStore("company", func(spec map[string]any) { spec["default"] = true })
	job := vmJob(nil)
	_, err := c.registerVMJob(job)
	must.NoError(t, err)

	// Only the state of the leader has the node and the allocation.
	node := c.vmNode()
	alloc := c.vmAlloc(job, node, nil)
	gone := c.vmAlloc(job, node, func(a *structs.Allocation) {
		a.Job = a.Job.Copy()
		a.Job.TaskGroups[0].Tasks[0].Config["image_digest"] = testVMImageDigest2
	})
	missing, err := follower.State().AllocByID(nil, alloc.ID)
	must.NoError(t, err)
	must.Nil(t, missing)

	codec := rpcClient(t, follower)
	for _, stale := range []bool{false, true} {
		req := &structs.VMImageSourceRequest{AllocID: alloc.ID, Task: "vm",
			QueryOptions: structs.QueryOptions{Region: "global", AuthToken: node.SecretID, AllowStale: stale}}
		var resp structs.VMImageSourceResponse
		must.NoError(t, msgpackrpc.CallWithCodec(codec, "VM.ImageSource", req, &resp), must.Sprintf("stale: %v", stale))
		must.Eq(t, &structs.VMImageSource{Name: "company/debian-13", Digest: testVMImageDigest, URL: testVMImageURL, Format: "qcow2"}, resp.Image)
		must.True(t, resp.KnownLeader)

		// The client knows a refusal by its code, or by this text.
		req.Task = "other"
		must.ErrorContains(t, msgpackrpc.CallWithCodec(codec, "VM.ImageSource", req, &resp), allocationHasNoVM)
		req.Task, req.AllocID = "vm", gone.ID
		mustRefuse(t, msgpackrpc.CallWithCodec(codec, "VM.ImageSource", req, &resp), 404, "another image")
		req.AllocID = uuid.Generate()
		must.True(t, structs.IsErrPermissionDenied(msgpackrpc.CallWithCodec(codec, "VM.ImageSource", req, &resp)))
	}

	// Only the leader has the list with the image.
	security := vmStoreObject("security", setBlocked(testVMImageDigest))
	security.ID, security.Generation = uuid.Generate(), 1
	must.NoError(t, leader.State().UpsertCustomObject(structs.MsgTypeTestSetup, 3000, security, 0))
	missingList, err := follower.State().CustomObjectByName(nil, structs.VMGroup, structs.VMStoreKind, "", "security")
	must.NoError(t, err)
	must.Nil(t, missingList)
	req := &structs.VMImageSourceRequest{AllocID: alloc.ID, Task: "vm",
		QueryOptions: structs.QueryOptions{Region: "global", AuthToken: node.SecretID, AllowStale: true}}
	var resp structs.VMImageSourceResponse
	mustRefuse(t, msgpackrpc.CallWithCodec(codec, "VM.ImageSource", req, &resp), structs.VMImageBlockedCode, "is blocked by the administrator")
	must.Nil(t, resp.Image)
	req.AllocID = gone.ID // its digest is not in the list
	mustRefuse(t, msgpackrpc.CallWithCodec(codec, "VM.ImageSource", req, &resp), 404, "another image")
}

// The node can have its allocation from another server a moment before the leader has it in its
// state. That is no refusal, so the node asks again.
func TestVMImageSource_LeaderIsBehindTheNode(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := vmJobServer(t)
	defer cleanup()
	job := vmJob(nil)
	_, err := c.registerVMJob(job)
	must.NoError(t, err)
	node := c.vmNode()
	alloc := mock.Alloc()
	alloc.Job, alloc.JobID, alloc.TaskGroup, alloc.NodeID = c.storedJob(job), job.ID, "vm", node.ID
	id := alloc.ID
	ask := func(index uint64) (*structs.VMImageSource, error) {
		var resp structs.VMImageSourceResponse
		err := c.s.RPC("VM.ImageSource", &structs.VMImageSourceRequest{AllocID: id, Task: "vm", MinIndex: index,
			QueryOptions: structs.QueryOptions{Region: "global", AuthToken: node.SecretID}}, &resp)
		return resp.Image, err
	}

	const index = 5000
	_, err = ask(0)
	must.EqError(t, err, structs.ErrPermissionDenied.Error())
	_, err = ask(index)
	must.ErrorContains(t, err, "the state of the servers is behind")
	must.False(t, structs.IsErrPermissionDenied(err))
	must.False(t, structs.IsErrRPCCoded(err))

	must.NoError(t, c.s.State().UpsertAllocs(structs.MsgTypeTestSetup, index, []*structs.Allocation{alloc}))
	image, err := ask(index)
	must.NoError(t, err)
	must.Eq(t, testVMImageURL, image.URL)

	// A state that has the index and not the allocation is an answer.
	id = uuid.Generate()
	_, err = ask(index)
	must.EqError(t, err, structs.ErrPermissionDenied.Error())
}

// Like every RPC of a node, it stays in the region, and a certificate that is not
// one of a client or a server gets no answer.
func TestVMImageSource_OnlyInTheRegion(t *testing.T) {
	ci.Parallel(t)
	certs := newRegionTestCerts(t)
	s := startRegionServer(t, "alpha", certs.tlsConfig(t, "server.alpha.norca"))
	ask := func(certificate, region string) error {
		codec := rpcClientWithTLS(t, s, certs.tlsConfig(t, certificate))
		defer codec.Close()
		return msgpackrpc.CallWithCodec(codec, "VM.ImageSource", &structs.VMImageSourceRequest{AllocID: uuid.Generate(), Task: "vm",
			QueryOptions: structs.QueryOptions{Region: region, AuthToken: uuid.Generate()}}, &structs.VMImageSourceResponse{})
	}
	must.EqError(t, ask("client.alpha.norca", "alpha"), structs.ErrPermissionDenied.Error())
	must.ErrorContains(t, ask("client.alpha.norca", "beta"), nodeRPCRegionErr)
	must.ErrorContains(t, ask("cli.alpha.norca", "alpha"), "bad certificate")
}

// A leader that does not know yet if its state is the last one gives no refusal,
// nor does one that has lost the others.
func TestVMImageSource_LeaderIsNotSure(t *testing.T) {
	ci.Parallel(t)
	servers := make([]*Server, 2)
	for i := range servers {
		s, cleanup := TestServer(t, func(c *Config) {
			c.NumSchedulers = 0
			c.BootstrapExpect = 1 - i // only the first one starts a region
			c.RPCHoldTimeout = 50 * time.Millisecond
			c.RaftConfig.HeartbeatTimeout = time.Second
			c.RaftConfig.ElectionTimeout = time.Second
			c.RaftConfig.LeaderLeaseTimeout = time.Second
		})
		t.Cleanup(cleanup)
		servers[i] = s
	}
	leader, follower := servers[0], servers[1]
	testutil.WaitForLeader(t, leader.RPC)
	TestJoin(t, leader, follower)
	waitForSuffrage(t, leader, map[*Server]raft.ServerSuffrage{follower: raft.Voter})

	ask := func() error {
		return leader.RPC("VM.ImageSource", &structs.VMImageSourceRequest{AllocID: uuid.Generate(), Task: "vm",
			QueryOptions: structs.QueryOptions{Region: "global", AuthToken: uuid.Generate(), AllowStale: true}}, &structs.VMImageSourceResponse{})
	}
	notFinal := func(err error) {
		t.Helper()
		must.Error(t, err)
		must.False(t, structs.IsErrPermissionDenied(err), must.Sprint(err))
		must.False(t, structs.IsErrRPCCoded(err), must.Sprint(err))
	}
	must.True(t, structs.IsErrPermissionDenied(ask()))

	term := leader.consistentReadTerm.Load()
	leader.resetConsistentReadReady()
	notFinal(ask())
	leader.setConsistentReadReady(term)
	must.True(t, structs.IsErrPermissionDenied(ask()))

	must.NoError(t, follower.Shutdown())
	notFinal(ask())
}

// The address can have a password or a token in it. Only the answer has it.
func TestVMImageSource_AddressIsNotLogged(t *testing.T) {
	ci.Parallel(t)
	logs := &syncBuffer{}
	s, root, cleanup := TestACLServer(t, func(c *Config) {
		c.NumSchedulers = 0
		c.Logger = hclog.NewInterceptLogger(&hclog.LoggerOptions{Name: "server", Level: hclog.Trace, Output: logs})
	})
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)
	waitOperatorKinds(t, s)
	c := &certTest{t: t, s: s, token: root.SecretID}
	const address = "https://images.example.com/debian-13.qcow2?token=s3cret"
	c.writeVMStore("company", func(spec map[string]any) {
		spec["default"] = true
		spec["image"].(map[string]any)["debian-13"].(map[string]any)["url"] = address
	})
	job := vmJob(nil)
	_, err := c.registerVMJob(job)
	must.NoError(t, err)
	node := c.vmNode()
	alloc := c.vmAlloc(job, node, nil)

	image, err := c.imageSource(node.SecretID, alloc.ID, "vm")
	must.NoError(t, err)
	must.Eq(t, address, image.URL)
	c.writeVMStore("company", func(spec map[string]any) {
		setVMImage(testVMImageDigest2)(spec)
		spec["image"].(map[string]any)["debian-13"].(map[string]any)["url"] = address
	})
	_, err = c.imageSource(node.SecretID, alloc.ID, "vm")
	mustRefuse(t, err, 404, "another image")
	must.StrContains(t, logs.String(), "job mutate results") // the log has the traces
	must.False(t, strings.Contains(logs.String(), "s3cret"))
}

// A node hears "blocked" before anything about the source, and only for its own
// allocations that can still start.
func TestVMImageSource_Blocked(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := vmJobServer(t)
	defer cleanup()
	job := vmJob(nil)
	_, err := c.registerVMJob(job)
	must.NoError(t, err)
	node := c.vmNode()
	alloc := c.vmAlloc(job, node, nil)
	ended := c.vmAlloc(job, node, func(a *structs.Allocation) { a.ClientStatus = structs.AllocClientStatusFailed })

	c.applyVMStore("company", false, setBlocked(testVMImageDigest))
	_, err = c.imageSource(node.SecretID, alloc.ID, "vm")
	mustRefuse(t, err, structs.VMImageBlockedCode, blockedByCompany)

	c.blockVMImages(testVMImageDigest)
	for _, change := range []func(){
		func() { c.writeVMStore("company", setVMImage(testVMImageDigest2)) },
		func() {
			c.writeVMStore("company", func(spec map[string]any) {
				spec["namespaces"] = []any{"secret"}
				setBlocked(testVMImageDigest)(spec)
			})
		},
		func() { c.deleteVMStore("company") },
	} {
		change()
		_, err = c.imageSource(node.SecretID, alloc.ID, "vm")
		mustRefuse(t, err, structs.VMImageBlockedCode, blockedBySomeone)
		must.StrNotContains(t, err.Error(), "VMStore")
	}

	_, err = c.imageSource(node.SecretID, ended.ID, "vm")
	must.EqError(t, err, allocationHasEnded)
	_, err = c.imageSource(uuid.Generate(), alloc.ID, "vm")
	must.EqError(t, err, structs.ErrPermissionDenied.Error())

	c.deleteVMStore("security")
	_, err = c.imageSource(node.SecretID, alloc.ID, "vm")
	mustRefuse(t, err, structs.VMImageNoSourceCode, `can use no source of images with the name "company"`)
}

// A task can have anything as its image if its job came to the servers another way. An
// address, which can hold a password, is not repeated.
func TestBlockedVMImage_AddressStaysHidden(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := vmJobServer(t)
	defer cleanup()
	job := vmJob(nil)
	_, err := c.registerVMJob(job)
	must.NoError(t, err)
	node := c.vmNode()
	c.blockVMImages(testVMImageDigest)
	alloc := c.vmAlloc(job, node, func(a *structs.Allocation) {
		a.Job = a.Job.Copy()
		a.Job.TaskGroups[0].Tasks[0].Config["image"] = "https://u:s3cret@h/d.qcow2"
		a.Job.TaskGroups[0].Tasks[0].Config["image_digest"] = testVMImageDigest
	})
	_, err = c.imageSource(node.SecretID, alloc.ID, "vm")
	mustRefuse(t, err, structs.VMImageBlockedCode, "the image is blocked by an administrator")
	must.StrNotContains(t, err.Error(), "s3cret")
}

// A list can change at any time. A plan promises nothing for the registration, and a
// node asks although the job was stored before.
func TestBlockedVMImage_ListChangesMeanwhile(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := vmJobServer(t)
	defer cleanup()

	job := vmJob(nil)
	must.NoError(t, c.callJob("Plan", &structs.JobPlanRequest{Job: job, WriteRequest: c.write("default")}, &structs.JobPlanResponse{}))
	c.blockVMImages(testVMImageDigest)
	_, err := c.registerVMJob(job)
	must.ErrorContains(t, err, blockedBySomeone)
	c.blockVMImages(testVMImageDigest2)
	_, err = c.registerVMJob(job)
	must.NoError(t, err)

	node := c.vmNode()
	alloc := c.vmAlloc(job, node, nil)
	_, err = c.imageSource(node.SecretID, alloc.ID, "vm")
	must.NoError(t, err)
	c.blockVMImages(testVMImageDigest)
	_, err = c.imageSource(node.SecretID, alloc.ID, "vm")
	mustRefuse(t, err, structs.VMImageBlockedCode, blockedBySomeone)
	c.blockVMImages(testVMImageDigest2)
	_, err = c.imageSource(node.SecretID, alloc.ID, "vm")
	must.NoError(t, err)
}
