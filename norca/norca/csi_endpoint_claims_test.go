// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	msgpackrpc "github.com/hashicorp/net-rpc-msgpackrpc"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"

	"github.com/bacanoo-io/norca/norca/acl"
	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
)

const claimTestAccess = structs.CSIVolumeAccessModeMultiNodeSingleWriter

func claimTestCapabilities() []*structs.CSIVolumeCapability {
	return []*structs.CSIVolumeCapability{{AccessMode: claimTestAccess, AttachmentMode: structs.CSIVolumeAttachmentModeFilesystem}}
}

// csiACLServer returns a server with ACLs, a node with the plugin "minnie", and the
// namespaces dev and prod.
func csiACLServer(t *testing.T) (*Server, *structs.Node) {
	t.Helper()
	srv, shutdown := TestServer(t, func(c *Config) {
		c.NumSchedulers = 0
		c.ACLEnabled = true
	})
	t.Cleanup(shutdown)
	testutil.WaitForLeader(t, srv.RPC)
	store := srv.fsm.State()
	must.NoError(t, store.BootstrapACLTokens(structs.MsgTypeTestSetup, 1, 0, mock.ACLManagementToken()))
	node := mock.Node()
	node.CSINodePlugins = map[string]*structs.CSIInfo{"minnie": {PluginID: "minnie", Healthy: true, NodeInfo: &structs.CSINodeInfo{ID: "ext"}}}
	must.NoError(t, store.UpsertNode(structs.MsgTypeTestSetup, 1000, node))
	must.NoError(t, store.UpsertNamespaces(1001, []*structs.Namespace{{Name: "dev"}, {Name: "prod"}}))
	return srv, node
}

func csiWriteToken(t *testing.T, srv *Server, namespace string) string {
	return mock.CreatePolicyAndToken(t, srv.fsm.State(), 1002, "csi-"+namespace,
		mock.NamespacePolicy(namespace, "", []string{acl.NamespaceCapabilityCSIWriteVolume})+mock.PluginPolicy("read")).SecretID
}

// Only what a user sets is taken from the volume of a registration: not its claims,
// allocations and modes, nor what the servers find out.
func TestCSIVolumeEndpoint_Register_UserFields(t *testing.T) {
	ci.Parallel(t)
	srv, _ := csiACLServer(t)
	var req structs.CSIVolumeRegisterRequest
	must.NoError(t, json.Unmarshal([]byte(`{"Volumes": [{"ID": "x", "Name": "a name", "ExternalID": "ext-x", "PluginID": "minnie",
		"RequestedCapabilities": [{"AccessMode": "multi-node-single-writer", "AttachmentMode": "file-system"}],
		"Secrets": {"key": "value"}, "Parameters": {"p": "1"}, "Context": {"c": "2"}, "Capacity": 5,
		"MountOptions": {"FSType": "ext4"}, "RequestedTopologies": {"Required": [{"Segments": {"rack": "r1"}}]},
		"AccessMode": "single-node-writer", "AttachmentMode": "block-device", "CreateIndex": 7, "ResourceExhausted": "2050-01-01T00:00:00Z",
		"ReadAllocs": {"00000000-0000-0000-0000-000000000001": null},
		"WriteAllocs": {"00000000-0000-0000-0000-000000000002": null}}]}`), &req))
	req.WriteRequest = structs.WriteRequest{Region: "global", Namespace: "dev", AuthToken: csiWriteToken(t, srv, "dev")}
	req.Volumes[0].WriteClaims = map[string]*structs.CSIVolumeClaim{"a": {AllocationID: "a"}}
	must.NoError(t, msgpackrpc.CallWithCodec(rpcClient(t, srv), "CSIVolume.Register", &req, &structs.CSIVolumeRegisterResponse{}))

	vol, err := srv.fsm.State().CSIVolumeByID(nil, "dev", "x")
	must.NoError(t, err)
	must.False(t, vol.InUse())
	must.MapEmpty(t, vol.WriteClaims)
	must.Eq(t, structs.CSIVolumeAccessModeUnknown, vol.AccessMode)
	must.Eq(t, structs.CSIVolumeAttachmentModeUnknown, vol.AttachmentMode)
	must.True(t, vol.ResourceExhausted.IsZero())
	must.NotEq(t, 7, vol.CreateIndex)

	must.Eq(t, "a name", vol.Name)
	must.Eq(t, "ext-x", vol.ExternalID)
	must.Eq(t, "value", vol.Secrets["key"])
	must.Eq(t, map[string]string{"p": "1"}, vol.Parameters)
	must.Eq(t, map[string]string{"c": "2"}, vol.Context)
	must.Eq(t, 5, vol.Capacity)
	must.Eq(t, "ext4", vol.MountOptions.FSType)
	must.Eq(t, map[string]string{"rack": "r1"}, vol.Topologies[0].Segments)
}

func TestCSIVolumeEndpoint_NilVolumes(t *testing.T) {
	ci.Parallel(t)
	srv, _ := csiACLServer(t)
	codec := rpcClient(t, srv)
	write := structs.WriteRequest{Region: "global", Namespace: "dev", AuthToken: csiWriteToken(t, srv, "dev")}
	err := msgpackrpc.CallWithCodec(codec, "CSIVolume.Register", &structs.CSIVolumeRegisterRequest{
		Volumes: []*structs.CSIVolume{nil}, WriteRequest: write}, &structs.CSIVolumeRegisterResponse{})
	must.EqError(t, err, "missing volume definition")
	err = msgpackrpc.CallWithCodec(codec, "CSIVolume.Create", &structs.CSIVolumeCreateRequest{
		Volumes: []*structs.CSIVolume{nil}, WriteRequest: write}, &structs.CSIVolumeCreateResponse{})
	must.EqError(t, err, "missing volume definition")
}

// The right is checked for the namespace of each volume, which can differ from that of
// the request.
func TestCSIVolumeEndpoint_VolumeNamespace_ACL(t *testing.T) {
	ci.Parallel(t)
	srv, _ := csiACLServer(t)
	codec := rpcClient(t, srv)
	volume := func(id, namespace string) *structs.CSIVolume {
		return &structs.CSIVolume{ID: id, Namespace: namespace, PluginID: "minnie", RequestedCapabilities: claimTestCapabilities()}
	}
	must.NoError(t, srv.fsm.State().UpsertCSIVolume(1003, []*structs.CSIVolume{volume("db", "prod")}))
	dev, prod := csiWriteToken(t, srv, "dev"), csiWriteToken(t, srv, "prod")
	register := func(token string, volumes ...*structs.CSIVolume) error {
		return msgpackrpc.CallWithCodec(codec, "CSIVolume.Register", &structs.CSIVolumeRegisterRequest{Volumes: volumes,
			WriteRequest: structs.WriteRequest{Region: "global", Namespace: "dev", AuthToken: token}}, &structs.CSIVolumeRegisterResponse{})
	}
	create := func(token string, volumes ...*structs.CSIVolume) error {
		return msgpackrpc.CallWithCodec(codec, "CSIVolume.Create", &structs.CSIVolumeCreateRequest{Volumes: volumes,
			WriteRequest: structs.WriteRequest{Region: "global", Namespace: "dev", AuthToken: token}}, &structs.CSIVolumeCreateResponse{})
	}

	for name, volumes := range map[string][]*structs.CSIVolume{
		"a new volume":           {volume("new", "prod")},
		"a stored volume":        {volume("db", "prod")},
		"beside one that it may": {volume("own", ""), volume("new", "prod")},
	} {
		must.EqError(t, register(dev, volumes...), structs.ErrPermissionDenied.Error(), must.Sprint(name))
		must.EqError(t, create(dev, volumes...), structs.ErrPermissionDenied.Error(), must.Sprint(name))
	}
	own, err := srv.fsm.State().CSIVolumeByID(nil, "dev", "own")
	must.NoError(t, err)
	must.Nil(t, own)

	must.NoError(t, register(dev, volume("own", "")))
	// The CLI sends the namespace in the volume and not in the request.
	must.NoError(t, register(prod, volume("new", "prod")))
	must.EqError(t, create(prod, volume("made", "prod")), "plugin has no controller") // so it was let in
}

// A client node claims and releases volumes for its own allocations, as their job asks
// for them.
func TestCSIVolumeEndpoint_Claim_ClientNode(t *testing.T) {
	ci.Parallel(t)
	srv, node := csiACLServer(t)
	store := srv.fsm.State()
	other := mock.Node()
	must.NoError(t, store.UpsertNode(structs.MsgTypeTestSetup, 1003, other))
	must.NoError(t, store.UpsertCSIVolume(1004, []*structs.CSIVolume{
		{ID: "db", Namespace: "prod", PluginID: "minnie", RequestedCapabilities: claimTestCapabilities()},
		{ID: "logs", Namespace: "prod", PluginID: "minnie", RequestedCapabilities: claimTestCapabilities()}}))
	index := uint64(1005)
	alloc := func(namespace string, volumes ...*structs.VolumeRequest) *structs.Allocation {
		a := mock.Alloc()
		a.NodeID, a.Namespace, a.Job.Namespace = node.ID, namespace, namespace
		a.ClientStatus = structs.AllocClientStatusRunning
		a.Job.TaskGroups[0].Volumes = map[string]*structs.VolumeRequest{}
		for _, v := range volumes {
			a.Job.TaskGroups[0].Volumes[v.Name] = v
		}
		index++
		must.NoError(t, store.UpsertAllocs(structs.MsgTypeTestSetup, index, []*structs.Allocation{a}))
		return a
	}
	asks := &structs.VolumeRequest{Name: "data", Type: structs.VolumeTypeCSI, Source: "db", AccessMode: claimTestAccess,
		AttachmentMode: structs.CSIVolumeAttachmentModeFilesystem}
	owner, plain, foreign := alloc("prod", asks), alloc("prod"), alloc("dev", asks)

	codec := rpcClient(t, srv)
	write := func(n *structs.Node) structs.WriteRequest {
		return structs.WriteRequest{Region: "global", Namespace: "prod", AuthToken: n.SecretID}
	}
	claim := func(n *structs.Node, a *structs.Allocation, change func(*structs.CSIVolumeClaimRequest)) (*structs.CSIVolumeClaimResponse, error) {
		req := &structs.CSIVolumeClaimRequest{VolumeID: "db", AllocationID: a.ID, NodeID: a.NodeID, Claim: structs.CSIVolumeClaimWrite,
			AccessMode: claimTestAccess, AttachmentMode: structs.CSIVolumeAttachmentModeFilesystem, WriteRequest: write(n)}
		if change != nil {
			change(req)
		}
		resp := &structs.CSIVolumeClaimResponse{}
		return resp, msgpackrpc.CallWithCodec(codec, "CSIVolume.Claim", req, resp)
	}
	writers := func(id string) int {
		vol, err := store.CSIVolumeByID(nil, "prod", id)
		must.NoError(t, err)
		return len(vol.WriteClaims)
	}

	for name, tc := range map[string]struct {
		node   *structs.Node
		alloc  *structs.Allocation
		change func(*structs.CSIVolumeClaimRequest)
	}{
		"an allocation of another node":        {other, owner, nil},
		"of another node, by its own name":     {other, owner, func(r *structs.CSIVolumeClaimRequest) { r.NodeID = other.ID }},
		"an allocation of another namespace":   {node, foreign, nil},
		"a job that asks for no volume":        {node, plain, nil},
		"a volume that the job does not name":  {node, owner, func(r *structs.CSIVolumeClaimRequest) { r.VolumeID = "logs" }},
		"another mode than the job asks for":   {node, owner, func(r *structs.CSIVolumeClaimRequest) { r.Claim = structs.CSIVolumeClaimRead }},
		"a release in place of a claim":        {node, owner, func(r *structs.CSIVolumeClaimRequest) { r.State = structs.CSIVolumeClaimStateReadyToFree }},
		"the request of the garbage collector": {node, owner, func(r *structs.CSIVolumeClaimRequest) { r.Claim = structs.CSIVolumeClaimGC }},
	} {
		resp, err := claim(tc.node, tc.alloc, tc.change)
		must.EqError(t, err, structs.ErrPermissionDenied.Error(), must.Sprint(name))
		must.Nil(t, resp.Volume, must.Sprint(name))
		must.Zero(t, writers("db")+writers("logs"), must.Sprint(name))
	}

	resp, err := claim(node, owner, func(r *structs.CSIVolumeClaimRequest) { r.ExternalNodeID = "ext-of-another-node" })
	must.NoError(t, err)
	must.Eq(t, "db", resp.Volume.ID)
	vol, err := store.CSIVolumeByID(nil, "prod", "db")
	must.NoError(t, err)
	must.Eq(t, "", vol.WriteClaims[owner.ID].ExternalNodeID, must.Sprint("the servers look it up themselves"))

	release := func(n *structs.Node, c structs.CSIVolumeClaim) error {
		return msgpackrpc.CallWithCodec(codec, "CSIVolume.Unpublish", &structs.CSIVolumeUnpublishRequest{VolumeID: "db", Claim: &c,
			WriteRequest: write(n)}, &structs.CSIVolumeUnpublishResponse{})
	}
	detached := structs.CSIVolumeClaim{AllocationID: owner.ID, NodeID: node.ID, State: structs.CSIVolumeClaimStateNodeDetached}
	must.EqError(t, release(other, detached), structs.ErrPermissionDenied.Error())
	lie := detached
	lie.NodeID = other.ID
	must.EqError(t, release(other, lie), structs.ErrPermissionDenied.Error())
	for _, state := range []structs.CSIVolumeClaimState{structs.CSIVolumeClaimStateControllerDetached, structs.CSIVolumeClaimStateReadyToFree} {
		skip := detached
		skip.State = state // what the controller did is not for a client to say
		must.EqError(t, release(node, skip), structs.ErrPermissionDenied.Error())
	}
	must.EqError(t, release(node, structs.CSIVolumeClaim{NodeID: node.ID}), structs.ErrPermissionDenied.Error())
	must.Eq(t, 1, writers("db"))
	must.NoError(t, release(node, detached))
	must.Zero(t, writers("db"))
	must.NoError(t, release(node, detached), must.Sprint("a second release finds nothing to do"))

	// No client reads a volume but by its claim: the answer has the secrets.
	got := &structs.CSIVolumeGetResponse{}
	err = msgpackrpc.CallWithCodec(codec, "CSIVolume.Get", &structs.CSIVolumeGetRequest{ID: "db",
		QueryOptions: structs.QueryOptions{Region: "global", Namespace: "prod", AuthToken: node.SecretID}}, got)
	must.EqError(t, err, structs.ErrPermissionDenied.Error())
	must.Nil(t, got.Volume)
}

// csiClaims has the volume "db" and allocations on a client with a CSI plugin.
type csiClaims struct {
	*testing.T
	srv    *Server
	plugin *MockClientCSI
	nodeID string
	index  uint64
}

func newCSIClaims(t *testing.T) *csiClaims {
	t.Helper()
	srv, shutdown := TestServer(t, func(c *Config) { c.NumSchedulers = 0 })
	t.Cleanup(shutdown)
	testutil.WaitForLeader(t, srv.RPC)
	c, plugin, pluginID, _ := testClientWithCSI(t, srv)
	must.NoError(t, srv.RPC("CSIVolume.Register", &structs.CSIVolumeRegisterRequest{
		Volumes:      []*structs.CSIVolume{{ID: "db", PluginID: pluginID, RequestedCapabilities: claimTestCapabilities()}},
		WriteRequest: structs.WriteRequest{Region: "global", Namespace: "default"}}, &structs.CSIVolumeRegisterResponse{}))
	return &csiClaims{T: t, srv: srv, plugin: plugin, nodeID: c.NodeID(), index: 5000}
}

func (c *csiClaims) store(a *structs.Allocation) *structs.Allocation {
	c.Helper()
	c.index++
	must.NoError(c, c.srv.fsm.State().UpsertAllocs(structs.MsgTypeTestSetup, c.index, []*structs.Allocation{a}))
	return a
}

// alloc returns an allocation that the client runs. After it has to stop, it goes on
// for the delay.
func (c *csiClaims) alloc(delay time.Duration) *structs.Allocation {
	a := mock.Alloc()
	a.NodeID, a.ClientStatus = c.nodeID, structs.AllocClientStatusPending
	tg := a.Job.TaskGroups[0]
	tg.Services, tg.Networks = nil, nil
	tg.Tasks[0].Services = nil
	tg.Tasks[0].Driver = "mock_driver"
	tg.Tasks[0].Config = map[string]any{"run_for": "10m"}
	tg.Tasks[0].ShutdownDelay = delay
	return c.store(a)
}

func (c *csiClaims) claim(a *structs.Allocation, mode structs.CSIVolumeClaimMode) error {
	return c.srv.RPC("CSIVolume.Claim", &structs.CSIVolumeClaimRequest{VolumeID: "db", AllocationID: a.ID, NodeID: a.NodeID, Claim: mode,
		AccessMode: claimTestAccess, AttachmentMode: structs.CSIVolumeAttachmentModeFilesystem,
		WriteRequest: structs.WriteRequest{Region: "global", Namespace: "default"}}, &structs.CSIVolumeClaimResponse{})
}

func (c *csiClaims) release(a *structs.Allocation, state structs.CSIVolumeClaimState) error {
	return c.srv.RPC("CSIVolume.Unpublish", &structs.CSIVolumeUnpublishRequest{VolumeID: "db",
		Claim:        &structs.CSIVolumeClaim{AllocationID: a.ID, NodeID: a.NodeID, State: state},
		WriteRequest: structs.WriteRequest{Region: "global", Namespace: "default"}}, &structs.CSIVolumeUnpublishResponse{})
}

func (c *csiClaims) volume() *structs.CSIVolume {
	c.Helper()
	vol, err := c.srv.fsm.State().CSIVolumeByID(nil, "default", "db")
	must.NoError(c, err)
	return vol
}

// A volume that the node could not detach stays claimed, however often it is tried, and
// is freed once the node lets go of it.
func TestCSIVolumeEndpoint_Unpublish_NodeDetachFails(t *testing.T) {
	ci.Parallel(t)
	c := newCSIClaims(t)
	a := c.alloc(0)
	must.NoError(t, c.claim(a, structs.CSIVolumeClaimWrite))

	c.plugin.setNodeDetachError(errors.New("the volume is busy"))
	for range 3 {
		must.ErrorContains(t, c.release(a, structs.CSIVolumeClaimStateUnpublishing), "the volume is busy")
	}
	vol := c.volume()
	must.MapContainsKey(t, vol.WriteClaims, a.ID)
	past := vol.PastClaims[a.ID]
	must.NotNil(t, past)
	must.Eq(t, structs.CSIVolumeClaimStateUnpublishing, past.State)
	must.Eq(t, claimTestAccess, past.AccessMode)
	must.Eq(t, structs.CSIVolumeAttachmentModeFilesystem, past.AttachmentMode)
	must.Eq(t, structs.CSIVolumeClaimWrite, past.Mode)

	// The volume watcher goes on by itself.
	time.Sleep(500 * time.Millisecond)
	must.MapContainsKey(t, c.volume().WriteClaims, a.ID)
	c.plugin.setNodeDetachError(nil)
	must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool { return !c.volume().InUse() }),
		wait.Timeout(30*time.Second), wait.Gap(100*time.Millisecond)))
}

// A client that unmounted the volume says so, and is not asked to do it again.
func TestCSIVolumeEndpoint_Unpublish_DetachedByClient(t *testing.T) {
	ci.Parallel(t)
	c := newCSIClaims(t)
	a := c.alloc(0)
	must.NoError(t, c.claim(a, structs.CSIVolumeClaimWrite))
	c.plugin.setNodeDetachError(errors.New("must not be asked"))
	must.NoError(t, c.release(a, structs.CSIVolumeClaimStateNodeDetached))
	must.False(t, c.volume().InUse())
}

// The controller detaches a volume from the node only when no allocation there has it
// mounted: neither one that runs, nor one whose unmount failed so far.
func TestCSIVolumeEndpoint_Unpublish_ControllerWaitsForTheNode(t *testing.T) {
	ci.Parallel(t)
	c := newCSIClaims(t)
	reader, writer := c.alloc(0), c.alloc(0)
	must.NoError(t, c.claim(reader, structs.CSIVolumeClaimRead))
	must.NoError(t, c.claim(writer, structs.CSIVolumeClaimWrite))

	c.plugin.setNodeDetachError(errors.New("the volume is busy"))
	must.Error(t, c.release(reader, structs.CSIVolumeClaimStateUnpublishing))
	must.NoError(t, c.release(writer, structs.CSIVolumeClaimStateNodeDetached))
	must.Zero(t, c.plugin.controllerDetached())
	must.MapNotContainsKey(t, c.volume().WriteClaims, writer.ID)

	c.plugin.setNodeDetachError(nil)
	must.NoError(t, c.release(reader, structs.CSIVolumeClaimStateUnpublishing))
	must.Positive(t, c.plugin.controllerDetached())
	must.False(t, c.volume().InUse())
}

// A writer that has to stop keeps the volume until its client says that it is done,
// whatever else happens to the volume in the meantime.
func TestCSIVolumeEndpoint_Claim_StoppingWriter(t *testing.T) {
	ci.Parallel(t)
	c := newCSIClaims(t)
	writer, reader, next := c.alloc(15*time.Second), c.alloc(0), c.alloc(0)
	must.NoError(t, c.claim(writer, structs.CSIVolumeClaimWrite))
	stop := writer.Copy()
	stop.DesiredStatus = structs.AllocDesiredStatusStop
	c.store(stop)

	must.NoError(t, c.claim(reader, structs.CSIVolumeClaimRead)) // writes the volume, which wakes the watcher
	time.Sleep(time.Second)
	must.ErrorContains(t, c.claim(next, structs.CSIVolumeClaimWrite), structs.ErrCSIVolumeMaxClaims.Error())
	must.MapContainsKey(t, c.volume().WriteClaims, writer.ID)

	must.NoError(t, c.release(writer, structs.CSIVolumeClaimStateNodeDetached))
	must.NoError(t, c.claim(next, structs.CSIVolumeClaimWrite))
}

// The release of a claim that the volume does not have writes nothing.
func TestCSIVolumeEndpoint_Unpublish_NoClaim(t *testing.T) {
	ci.Parallel(t)
	c := newCSIClaims(t)
	before := c.volume().ModifyIndex
	c.plugin.setNodeDetachError(errors.New("must not be asked"))
	must.NoError(t, c.release(c.alloc(0), structs.CSIVolumeClaimStateUnpublishing))
	must.Eq(t, before, c.volume().ModifyIndex)
	must.MapEmpty(t, c.volume().PastClaims)
}

// The volume of a node that goes down is free for the replacement at once, not at the
// next garbage collection of the claims: nobody else writes the volume.
func TestCSIVolumeEndpoint_NodeDown(t *testing.T) {
	ci.Parallel(t)
	srv, shutdown := TestServer(t, nil)
	t.Cleanup(shutdown)
	testutil.WaitForLeader(t, srv.RPC)
	store := srv.fsm.State()

	node := mock.Node()
	node.CSINodePlugins = map[string]*structs.CSIInfo{"minnie": {PluginID: "minnie", Healthy: true, NodeInfo: &structs.CSINodeInfo{ID: "ext"}}}
	must.NoError(t, store.UpsertNode(structs.MsgTypeTestSetup, 1000, node))
	alloc := mock.Alloc()
	alloc.NodeID, alloc.ClientStatus = node.ID, structs.AllocClientStatusRunning
	must.NoError(t, store.UpsertJob(structs.MsgTypeTestSetup, 1001, nil, alloc.Job))
	must.NoError(t, store.UpsertAllocs(structs.MsgTypeTestSetup, 1002, []*structs.Allocation{alloc}))

	write := structs.WriteRequest{Region: "global", Namespace: "default"}
	must.NoError(t, srv.RPC("CSIVolume.Register", &structs.CSIVolumeRegisterRequest{
		Volumes:      []*structs.CSIVolume{{ID: "db", PluginID: "minnie", RequestedCapabilities: claimTestCapabilities()}},
		WriteRequest: write}, &structs.CSIVolumeRegisterResponse{}))
	must.NoError(t, srv.RPC("CSIVolume.Claim", &structs.CSIVolumeClaimRequest{VolumeID: "db", AllocationID: alloc.ID, NodeID: node.ID,
		Claim: structs.CSIVolumeClaimWrite, AccessMode: claimTestAccess, AttachmentMode: structs.CSIVolumeAttachmentModeFilesystem,
		WriteRequest: write}, &structs.CSIVolumeClaimResponse{}))
	inUse := func() bool {
		vol, err := store.CSIVolumeByID(nil, "default", "db")
		must.NoError(t, err)
		return vol.InUse()
	}
	must.True(t, inUse())

	must.NoError(t, srv.RPC("Node.UpdateStatus", &structs.NodeUpdateStatusRequest{NodeID: node.ID, Status: structs.NodeStatusDown,
		WriteRequest: structs.WriteRequest{Region: "global"}}, &structs.NodeUpdateResponse{}))
	must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool { return !inUse() }),
		wait.Timeout(30*time.Second), wait.Gap(50*time.Millisecond)))
}
