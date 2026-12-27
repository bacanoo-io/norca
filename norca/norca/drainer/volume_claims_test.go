// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package drainer

import (
	"fmt"
	"testing"
	"time"

	memdb "github.com/hashicorp/go-memdb"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// claimNode is a node with the CSI plugins "p" and "q", whose drain the real drainer
// handles on a state store.
type claimNode struct {
	t    *testing.T
	s    *state.StateStore
	raft *MockRaftApplierShim
	id   string
}

func newClaimNode(t *testing.T) *claimNode {
	t.Helper()
	s := state.TestStateStore(t)
	c := &claimNode{t: t, s: s, raft: &MockRaftApplierShim{state: s}}
	node := mock.Node()
	node.CSINodePlugins = map[string]*structs.CSIInfo{}
	for _, id := range []string{"p", "q"} {
		node.CSINodePlugins[id] = &structs.CSIInfo{PluginID: id, Healthy: true, NodeInfo: &structs.CSINodeInfo{ID: node.ID}}
	}
	c.id = node.ID
	c.write(func(index uint64) error { return s.UpsertNode(structs.MsgTypeTestSetup, index, node) })
	return c
}

// write makes a change at the next index. The drainer writes too.
func (c *claimNode) write(f func(index uint64) error) {
	c.t.Helper()
	c.raft.lock.Lock()
	defer c.raft.lock.Unlock()
	index, err := c.s.LatestIndex()
	must.NoError(c.t, err)
	must.NoError(c.t, f(index+1))
}

// run places a running allocation of the job on the node.
func (c *claimNode) run(job *structs.Job) *structs.Allocation {
	c.t.Helper()
	job.ID += "-" + uuid.Short()
	tg := job.TaskGroups[0]
	tg.Count = 1
	alloc := mock.Alloc()
	alloc.Job, alloc.JobID, alloc.Namespace, alloc.NodeID = job, job.ID, job.Namespace, c.id
	alloc.TaskGroup, alloc.Name = tg.Name, structs.AllocName(job.ID, tg.Name, 0)
	alloc.ClientStatus = structs.AllocClientStatusRunning
	alloc.DeploymentStatus = &structs.AllocDeploymentStatus{Healthy: pointer.Of(true)}
	c.write(func(index uint64) error { return c.s.UpsertJob(structs.MsgTypeTestSetup, index, nil, job) })
	c.write(func(index uint64) error {
		return c.s.UpsertAllocs(structs.MsgTypeTestSetup, index, []*structs.Allocation{alloc})
	})
	return alloc
}

func (c *claimNode) plugin(kind structs.CSIPluginType, id string) *structs.Allocation {
	c.t.Helper()
	return c.run(mock.CSIPluginJob(kind, id))
}

// claimed runs an allocation of the job that has a claim on a new volume of the plugin.
func (c *claimNode) claimed(job *structs.Job, pluginID string) *structs.Allocation {
	c.t.Helper()
	const access, attachment = structs.CSIVolumeAccessModeSingleNodeWriter, structs.CSIVolumeAttachmentModeFilesystem
	job.TaskGroups[0].Volumes = map[string]*structs.VolumeRequest{
		"data": {Name: "data", Type: structs.VolumeTypeCSI, Source: "vol-" + uuid.Short(), AccessMode: access, AttachmentMode: attachment},
	}
	alloc := c.run(job)
	vol := &structs.CSIVolume{
		ID: volumeOf(alloc), Namespace: alloc.Namespace, PluginID: pluginID,
		RequestedCapabilities: []*structs.CSIVolumeCapability{{AccessMode: access, AttachmentMode: attachment}},
	}
	c.write(func(index uint64) error { return c.s.UpsertCSIVolume(index, []*structs.CSIVolume{vol}) })
	c.claim(alloc, structs.CSIVolumeClaimStateTaken)
	return alloc
}

func volumeOf(alloc *structs.Allocation) string {
	return alloc.Job.TaskGroups[0].Volumes["data"].Source
}

func (c *claimNode) claim(alloc *structs.Allocation, state structs.CSIVolumeClaimState) {
	c.t.Helper()
	c.write(func(index uint64) error {
		return c.s.CSIVolumeClaim(index, alloc.Namespace, volumeOf(alloc), &structs.CSIVolumeClaim{
			AllocationID: alloc.ID, NodeID: c.id, Mode: structs.CSIVolumeClaimWrite, State: state,
			AccessMode: structs.CSIVolumeAccessModeSingleNodeWriter, AttachmentMode: structs.CSIVolumeAttachmentModeFilesystem,
		})
	})
}

func (c *claimNode) release(alloc *structs.Allocation) {
	c.t.Helper()
	c.claim(alloc, structs.CSIVolumeClaimStateReadyToFree)
}

// end is the report of the client that the tasks of the allocation are dead.
func (c *claimNode) end(alloc *structs.Allocation) {
	c.t.Helper()
	ended := c.alloc(alloc).Copy()
	ended.ClientStatus = structs.AllocClientStatusComplete
	c.write(func(index uint64) error {
		return c.s.UpdateAllocsFromClient(structs.MsgTypeTestSetup, index, []*structs.Allocation{ended})
	})
}

func (c *claimNode) drain(spec *structs.DrainSpec) {
	c.t.Helper()
	c.startDrain(spec, false)
}

func (c *claimNode) startDrain(spec *structs.DrainSpec, shutdown bool) {
	c.t.Helper()
	var strategy *structs.DrainStrategy
	if spec != nil {
		strategy = &structs.DrainStrategy{DrainSpec: *spec, StartedAt: time.Now(), Shutdown: shutdown}
		if spec.Deadline > 0 {
			strategy.ForceDeadline = time.Now().Add(spec.Deadline)
		}
	}
	event := structs.NewNodeEvent().SetSubsystem(structs.NodeEventSubsystemDrain).SetMessage("drain update")
	c.write(func(index uint64) error {
		return c.s.UpdateNodeDrain(structs.MsgTypeTestSetup, index, c.id, strategy, false, time.Now().Unix(), event, nil, "")
	})
}

// start runs a drainer, as a new leader does.
func (c *claimNode) start() *NodeDrainer {
	d := NewNodeDrainer(&NodeDrainerConfig{
		Logger: testlog.HCLogger(c.t), Raft: c.raft, JobFactory: GetDrainingJobWatcher, NodeFactory: GetNodeWatcherFactory(),
		DrainDeadlineFactory: GetDeadlineNotifier, StateQueriesPerSecond: 100, BatchUpdateInterval: 10 * time.Millisecond,
	})
	d.SetEnabled(true, c.s)
	c.t.Cleanup(func() { d.SetEnabled(false, nil) })
	return d
}

// stop ends a drainer, as the loss of the leadership does. What it writes after that Raft
// refuses, but not this test, so stop waits for the end of its work.
func (c *claimNode) stop(d *NodeDrainer) {
	d.SetEnabled(false, nil)
	d.work.Wait()
}

func (c *claimNode) node() *structs.Node {
	c.t.Helper()
	node, err := c.s.NodeByID(nil, c.id)
	must.NoError(c.t, err)
	must.NotNil(c.t, node)
	return node
}

func (c *claimNode) alloc(alloc *structs.Allocation) *structs.Allocation {
	c.t.Helper()
	now, err := c.s.AllocByID(nil, alloc.ID)
	must.NoError(c.t, err)
	must.NotNil(c.t, now)
	return now
}

// marked returns whether the drain stops the allocation.
func (c *claimNode) marked(alloc *structs.Allocation) bool {
	c.t.Helper()
	return c.alloc(alloc).DesiredTransition.ShouldMigrate()
}

// told returns the events of what the drain waits for.
func (c *claimNode) told() []*structs.NodeEvent {
	c.t.Helper()
	var out []*structs.NodeEvent
	for _, event := range c.node().Events {
		if event.Message == NodeDrainEventWaiting {
			out = append(out, event)
		}
	}
	return out
}

func (c *claimNode) until(what string, f func() bool) {
	c.t.Helper()
	must.Wait(c.t, wait.InitialSuccess(wait.BoolFunc(f), wait.Timeout(10*time.Second), wait.Gap(10*time.Millisecond)),
		must.Sprint(what))
}

// waits checks that the drain goes on for the volumes, and says so.
func (c *claimNode) waits() {
	c.t.Helper()
	c.until("the drain does not say that it waits", func() bool {
		must.NotNil(c.t, c.node().DrainStrategy, must.Sprint("the drain ended while a volume was claimed"))
		return len(c.told()) > 0
	})
}

// keeps checks that the drain goes on and leaves the plugins alone.
func (c *claimNode) keeps(plugins ...*structs.Allocation) {
	c.t.Helper()
	must.Wait(c.t, wait.ContinualSuccess(wait.ErrorFunc(func() error {
		if c.node().DrainStrategy == nil {
			return fmt.Errorf("the drain ended while a volume was claimed")
		}
		for _, plugin := range plugins {
			if c.marked(plugin) {
				return fmt.Errorf("the plugin %s is stopped while a volume is claimed", plugin.JobID)
			}
		}
		return nil
	}), wait.Timeout(1500*time.Millisecond), wait.Gap(20*time.Millisecond)))
}

// ends checks that the drain ends, and stops the allocations.
func (c *claimNode) ends(stopped ...*structs.Allocation) {
	c.t.Helper()
	c.until("the drain does not end", func() bool { return c.node().DrainStrategy == nil })
	for _, alloc := range stopped {
		must.True(c.t, c.marked(alloc), must.Sprintf("%s is not stopped", alloc.JobID))
	}
	events := c.node().Events
	must.Eq(c.t, NodeDrainEventComplete, events[len(events)-1].Message)
}

// TestDrainer_VolumeClaims: the client reports the end of an allocation when its tasks are
// dead, and unmounts its volumes after that. The drain keeps the plugins for it until the
// volumes are released. Everything else moves as before.
func TestDrainer_VolumeClaims(t *testing.T) {
	ci.Parallel(t)
	c := newClaimNode(t)
	plugin := c.plugin(structs.CSIPluginTypeNode, "p")
	controller := c.plugin(structs.CSIPluginTypeController, "p")
	other := c.plugin(structs.CSIPluginTypeNode, "q") // no volume needs it
	system := c.run(mock.SystemJob())
	first, second := c.claimed(mock.Job(), "p"), c.claimed(mock.BatchJob(), "p")
	c.drain(&structs.DrainSpec{}) // without a deadline
	c.start()

	c.until("the service is not stopped", func() bool { return c.marked(first) })
	c.end(first)
	c.keeps(plugin, controller, other, system) // the batch allocation runs
	must.SliceEmpty(t, c.told())

	c.end(second)
	c.waits()
	c.until("what no volume needs is not stopped", func() bool { return c.marked(other) && c.marked(system) })
	told := c.told()[0]
	must.Eq(t, structs.NodeEventSubsystemDrain, told.Subsystem)
	must.Eq(t, "2", told.Details["volumes"])
	must.Eq(t, "p", told.Details["plugins"])
	must.StrContains(t, told.Details["allocations"], first.ID)
	must.StrContains(t, told.Details["allocations"], second.ID)

	c.release(second)
	c.keeps(plugin, controller)
	// The node is done, and the controller, which may be the one here, detaches the volume
	c.claim(first, structs.CSIVolumeClaimStateNodeDetached)
	c.keeps(plugin, controller)
	must.Len(t, 1, c.told())

	c.release(first)
	c.ends(plugin, controller)
}

// TestDrainer_VolumeClaims_AtStart: the drain starts when only system jobs and plugins are
// left. A system job can have a volume too, which is released when it has stopped.
func TestDrainer_VolumeClaims_AtStart(t *testing.T) {
	ci.Parallel(t)
	c := newClaimNode(t)
	plugin := c.plugin(structs.CSIPluginTypeMonolith, "p")
	system := c.claimed(mock.SystemJob(), "p")
	c.start()
	c.drain(&structs.DrainSpec{Deadline: time.Hour})
	c.waits()
	c.until("the system job is not stopped", func() bool { return c.marked(system) })
	c.end(system)
	c.keeps(plugin)
	c.release(system)
	c.ends(plugin)
}

// A drain that ignores the system jobs leaves their plugins on the node, so it has nothing
// to wait for. A plugin of a service job is stopped, once no ended allocation needs it.
func TestDrainer_VolumeClaims_IgnoreSystem(t *testing.T) {
	ci.Parallel(t)
	spec := &structs.DrainSpec{IgnoreSystemJobs: true}

	t.Run("system plugin", func(t *testing.T) {
		ci.Parallel(t)
		c := newClaimNode(t)
		plugin := c.plugin(structs.CSIPluginTypeNode, "p")
		c.end(c.claimed(mock.Job(), "p"))
		c.drain(spec)
		c.start()
		c.ends()
		must.False(t, c.marked(plugin))
		must.SliceEmpty(t, c.told())
	})

	t.Run("service plugin", func(t *testing.T) {
		ci.Parallel(t)
		c := newClaimNode(t)
		plugin := c.plugin(structs.CSIPluginTypeController, "p")
		system := c.claimed(mock.SystemJob(), "p") // stays, with its volume
		alloc := c.claimed(mock.Job(), "p")
		c.end(alloc)
		c.drain(spec)
		c.start()
		c.waits()
		c.keeps(plugin)
		must.Eq(t, alloc.ID, c.told()[0].Details["allocations"])
		c.release(alloc)
		c.ends(plugin)
		must.False(t, c.marked(system))
	})
}

// The client shuts down after the drain, and the plugins with it: the drain waits for the
// volumes although it stops no plugin. A system job that stays keeps its volume, and is not
// waited for.
func TestDrainer_VolumeClaims_IgnoreSystemShutdown(t *testing.T) {
	ci.Parallel(t)
	c := newClaimNode(t)
	plugin := c.plugin(structs.CSIPluginTypeNode, "p")
	system := c.claimed(mock.SystemJob(), "p")
	alloc := c.claimed(mock.Job(), "p")
	c.end(alloc)
	c.startDrain(&structs.DrainSpec{IgnoreSystemJobs: true}, true)
	c.start()
	c.waits()
	must.Eq(t, alloc.ID, c.told()[0].Details["allocations"])
	c.release(alloc)
	c.ends()
	must.False(t, c.marked(plugin))
	must.False(t, c.marked(system))

	// The same drain becomes one of an operator: nothing is waited for any more.
	c = newClaimNode(t)
	c.plugin(structs.CSIPluginTypeNode, "p")
	c.end(c.claimed(mock.Job(), "p"))
	c.startDrain(&structs.DrainSpec{IgnoreSystemJobs: true}, true)
	c.start()
	c.waits()
	c.startDrain(&structs.DrainSpec{IgnoreSystemJobs: true}, false)
	c.ends()
}

// TestDrainer_VolumeClaims_WaitEnds: what ends the wait other than the release of the
// volume.
func TestDrainer_VolumeClaims_WaitEnds(t *testing.T) {
	ci.Parallel(t)

	// setup returns a node whose drain waits for a volume, and sleeps until something changes.
	setup := func(t *testing.T, spec *structs.DrainSpec) (c *claimNode, d *NodeDrainer, plugin, alloc *structs.Allocation) {
		c = newClaimNode(t)
		plugin = c.plugin(structs.CSIPluginTypeNode, "p")
		alloc = c.claimed(mock.Job(), "p")
		c.end(alloc)
		c.drain(spec)
		d = c.start()
		c.waits()
		c.keeps(plugin)
		return c, d, plugin, alloc
	}

	t.Run("deadline", func(t *testing.T) {
		ci.Parallel(t)
		c, _, plugin, _ := setup(t, &structs.DrainSpec{Deadline: 4 * time.Second})
		c.ends(plugin)
		events := c.node().Events
		must.Eq(t, "true", events[len(events)-1].Details[NodeDrainEventDetailDeadlined])
	})

	t.Run("forced", func(t *testing.T) {
		ci.Parallel(t)
		c, _, plugin, _ := setup(t, &structs.DrainSpec{})
		c.drain(&structs.DrainSpec{Deadline: -1})
		c.ends(plugin)
	})

	t.Run("system jobs ignored", func(t *testing.T) {
		ci.Parallel(t)
		c, _, plugin, _ := setup(t, &structs.DrainSpec{})
		c.drain(&structs.DrainSpec{IgnoreSystemJobs: true})
		c.ends()
		must.False(t, c.marked(plugin))
	})

	t.Run("updated deadline", func(t *testing.T) {
		ci.Parallel(t)
		c, _, plugin, _ := setup(t, &structs.DrainSpec{})
		c.drain(&structs.DrainSpec{Deadline: 3 * time.Second})
		// The last event of the drain says again what it waits for
		c.until("the updated drain does not say that it waits", func() bool { return len(c.told()) == 2 })
		c.keeps(plugin)
		c.ends(plugin)
	})

	t.Run("canceled", func(t *testing.T) {
		ci.Parallel(t)
		c, d, plugin, alloc := setup(t, &structs.DrainSpec{})
		c.drain(nil)
		c.until("the node is still tracked", func() bool { return len(d.TrackedNodes()) == 0 })
		c.release(alloc)
		must.Wait(t, wait.ContinualSuccess(wait.BoolFunc(func() bool { return !c.marked(plugin) }),
			wait.Timeout(1500*time.Millisecond), wait.Gap(20*time.Millisecond)))
		events := c.node().Events
		must.Eq(t, "drain update", events[len(events)-1].Message)
	})

	t.Run("node down", func(t *testing.T) {
		ci.Parallel(t)
		c, _, _, _ := setup(t, &structs.DrainSpec{})
		c.write(func(index uint64) error {
			return c.s.UpdateNodeStatus(structs.MsgTypeTestSetup, index, c.id, structs.NodeStatusDown, time.Now().Unix(), nil)
		})
		c.ends()
	})

	t.Run("node removed", func(t *testing.T) {
		ci.Parallel(t)
		c, d, _, _ := setup(t, &structs.DrainSpec{})
		c.write(func(index uint64) error {
			return c.s.DeleteNode(structs.MsgTypeTestSetup, index, []string{c.id})
		})
		c.until("the node is still tracked", func() bool { return len(d.TrackedNodes()) == 0 })
	})

	t.Run("plugin ended", func(t *testing.T) {
		ci.Parallel(t)
		c, _, plugin, _ := setup(t, &structs.DrainSpec{})
		c.end(plugin)
		c.ends()
	})

	// Its job was stopped: the drain cannot keep it
	t.Run("plugin stopped", func(t *testing.T) {
		ci.Parallel(t)
		c, _, plugin, _ := setup(t, &structs.DrainSpec{})
		stopped := c.alloc(plugin).Copy()
		stopped.DesiredStatus = structs.AllocDesiredStatusStop
		c.write(func(index uint64) error {
			return c.s.UpsertAllocs(structs.MsgTypeTestSetup, index, []*structs.Allocation{stopped})
		})
		c.ends()
	})

	t.Run("volume deregistered", func(t *testing.T) {
		ci.Parallel(t)
		c, _, plugin, alloc := setup(t, &structs.DrainSpec{})
		c.write(func(index uint64) error {
			return c.s.CSIVolumeDeregister(index, alloc.Namespace, []string{volumeOf(alloc)}, true)
		})
		c.ends(plugin)
	})
}

// A forced drain stops everything at once, also what a volume needs.
func TestDrainer_VolumeClaims_Force(t *testing.T) {
	ci.Parallel(t)
	c := newClaimNode(t)
	plugin := c.plugin(structs.CSIPluginTypeNode, "p")
	c.end(c.claimed(mock.Job(), "p"))
	c.drain(&structs.DrainSpec{Deadline: -1})
	c.start()
	c.ends(plugin)
	must.SliceEmpty(t, c.told())
}

// A new leader starts from the state: it goes on with the wait and does not tell it again,
// and finds a volume that was released while there was no leader.
func TestDrainer_VolumeClaims_NewLeader(t *testing.T) {
	ci.Parallel(t)
	c := newClaimNode(t)
	plugin := c.plugin(structs.CSIPluginTypeNode, "p")
	first, second := c.claimed(mock.Job(), "p"), c.claimed(mock.Job(), "p")
	c.end(first)
	c.end(second)
	c.drain(&structs.DrainSpec{})
	c.stop(c.start())
	d := c.start()
	c.waits()
	c.stop(d)

	d = c.start()
	c.keeps(plugin)
	c.release(first)
	c.keeps(plugin)
	must.Len(t, 1, c.told())
	c.stop(d)

	c.release(second)
	must.False(t, c.marked(plugin))
	c.start()
	c.ends(plugin)
}

// An allocation that comes to the node late, during the wait, has to end too.
func TestDrainer_VolumeClaims_LateAllocation(t *testing.T) {
	ci.Parallel(t)
	c := newClaimNode(t)
	plugin := c.plugin(structs.CSIPluginTypeNode, "p")
	alloc := c.claimed(mock.Job(), "p")
	c.end(alloc)
	c.drain(&structs.DrainSpec{})
	c.start()
	c.waits()

	late := c.claimed(mock.Job(), "p")
	c.release(alloc)
	c.keeps(plugin)
	c.end(late)
	c.keeps(plugin)
	c.release(late)
	c.ends(plugin)
}

// TestDrainingNode_Leftover_Watch: only what the wait depends on wakes it, also when there
// are many volumes and nodes.
func TestDrainingNode_Leftover_Watch(t *testing.T) {
	ci.Parallel(t)
	c := newClaimNode(t)
	c.plugin(structs.CSIPluginTypeNode, "p")
	alloc := c.claimed(mock.Job(), "p")
	c.end(alloc)
	c.drain(&structs.DrainSpec{})

	// The same on another node, and a volume that nobody uses
	elsewhere := &claimNode{t: t, s: c.s, raft: c.raft}
	node := mock.Node()
	// With the same first character the two nodes can share a branch of the state, and a
	// change of one may wake the watch of the other. That costs a look, no more.
	first := "a"
	if c.id[0] == 'a' {
		first = "b"
	}
	node.ID = first + node.ID[1:]
	elsewhere.id = node.ID
	c.write(func(index uint64) error { return c.s.UpsertNode(structs.MsgTypeTestSetup, index, node) })
	foreign := elsewhere.claimed(mock.Job(), "p")

	dn := NewDrainingNode(c.node(), c.s)
	ws := memdb.NewWatchSet()
	left, err := dn.leftover(ws)
	must.NoError(t, err)
	must.Len(t, 1, left.claims)
	must.Eq(t, alloc.ID, left.claims[0].allocID)

	elsewhere.end(foreign)
	elsewhere.release(foreign)
	must.True(t, ws.Watch(time.After(100*time.Millisecond)), must.Sprint("another node and volume woke the wait"))

	c.release(alloc)
	must.False(t, ws.Watch(time.After(5*time.Second)), must.Sprint("the release did not wake the wait"))
	left, err = dn.leftover(nil)
	must.NoError(t, err)
	must.SliceEmpty(t, left.claims)
	must.Len(t, 1, left.drain)

	// The drainer has not seen the end of the drain yet
	c.drain(nil)
	left, err = dn.leftover(nil)
	must.NoError(t, err)
	must.Nil(t, left)
}
