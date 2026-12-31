// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"fmt"
	"math/rand/v2"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/scheduler/simtest"
	"github.com/bacanoo-io/norca/norca/testutil"
)

// TestBlockedEvals_SharedClasses runs random events on a real server with nodes of few
// computed classes, and once more with a class for each node. After each event, when the
// server has come to rest, no evaluation may wait for a job that a new evaluation would
// place: it was not woken by what made the room.
//
// NORCA_SCHED_SEEDS=n runs so many seeds.
func TestBlockedEvals_SharedClasses(t *testing.T) {
	ci.Parallel(t)
	seeds := 6
	if n, err := strconv.Atoi(os.Getenv("NORCA_SCHED_SEEDS")); err == nil {
		seeds = n
	}
	for name, perNode := range map[string]bool{"shared classes": false, "a class for each node": true} {
		t.Run(name, func(t *testing.T) {
			ci.Parallel(t)
			events, waiting := 0, 0
			for seed := range uint64(seeds) {
				c := newClassCluster(t, seed, perNode)
				for step := range 40 {
					what := c.event()
					events++
					blocked, missed := c.asleep()
					waiting += blocked
					if len(missed) > 0 {
						t.Errorf("seed %d, event %d (%s): not woken: %s", seed, step, what, strings.Join(missed, "; "))
						break
					}
				}
				c.stop()
			}
			t.Logf("%d events, %d times a job waited after one", events, waiting)
			must.Positive(t, waiting)
		})
	}
}

type classCluster struct {
	t       *testing.T
	s       *Server
	stop    func()
	g       *rand.Rand
	perNode bool
	nodes   []*structs.Node
	jobs    []*structs.Job
	made    int
	policy  bool // a policy selects the jobs with the tier "web"
}

func newClassCluster(t *testing.T, seed uint64, perNode bool) *classCluster {
	s, cleanup := TestServer(t, func(c *Config) {
		c.MinHeartbeatTTL, c.HeartbeatGrace = time.Hour, time.Hour
		c.LogOutput = nil
	})
	testutil.WaitForLeader(t, s.RPC)
	c := &classCluster{t: t, s: s, stop: cleanup, g: rand.New(rand.NewPCG(seed, 7)), perNode: perNode}
	c.setQuota()
	c.apply(structs.NamespaceUpsertRequestType, &structs.NamespaceUpsertRequest{Namespaces: []*structs.Namespace{{Name: "team", Quota: "q"}}})
	for range 6 {
		c.addNode()
	}
	return c
}

func (c *classCluster) chance(percent int) bool { return c.g.IntN(100) < percent }

func (c *classCluster) rpc(method string, req, resp any) {
	c.t.Helper()
	must.NoError(c.t, c.s.RPC(method, req, resp), must.Sprint(method))
}

func (c *classCluster) apply(kind structs.MessageType, req any) {
	c.t.Helper()
	resp, _, err := c.s.raftApply(kind, req)
	must.NoError(c.t, err)
	if err, ok := resp.(error); ok {
		must.NoError(c.t, err)
	}
}

func (c *classCluster) setQuota() string {
	limit := 1000 * c.g.IntN(5) // 0 is no limit
	c.apply(structs.QuotaSpecUpsertRequestType, &structs.QuotaSpecUpsertRequest{Quotas: []*structs.QuotaSpec{{Name: "q",
		Limits: []*structs.QuotaLimit{{Region: "global", RegionLimit: &structs.Resources{CPU: limit}}}}}})
	return fmt.Sprint("quota of ", limit)
}

func (c *classCluster) switchPolicy() string {
	c.policy = !c.policy
	if !c.policy {
		c.apply(structs.NetworkPolicyDeleteRequestType, &structs.NetworkPolicyDeleteRequest{Names: []string{"deny"}, WriteRequest: classWrite})
		return "end of the network policy"
	}
	c.apply(structs.NetworkPolicyUpsertRequestType, &structs.NetworkPolicyUpsertRequest{NetworkPolicies: []*structs.NetworkPolicy{{
		Name: "deny", Namespace: structs.DefaultNamespace, Selector: map[string]string{"tier": "web"},
		DefaultDeny: []string{"ingress"}, Enforcement: structs.NetworkPolicyEnforcementRequired}}})
	return "network policy"
}

// drain does at once what the drainer does in steps: the node gets no more work, and what runs
// there is moved.
func (c *classCluster) drain(n *structs.Node) string {
	n.SchedulingEligibility = structs.NodeSchedulingIneligible
	c.apply(structs.NodeUpdateDrainRequestType, &structs.NodeUpdateDrainRequest{NodeID: n.ID, WriteRequest: classWrite,
		DrainStrategy: &structs.DrainStrategy{DrainSpec: structs.DrainSpec{Deadline: time.Hour, IgnoreSystemJobs: true}}})
	allocs, err := c.s.State().AllocsByNode(nil, n.ID)
	must.NoError(c.t, err)
	req := &structs.AllocUpdateDesiredTransitionRequest{Allocs: map[string]*structs.DesiredTransition{}, WriteRequest: classWrite}
	jobs := map[string]bool{}
	for _, a := range allocs {
		if a.TerminalStatus() || a.Job.Type == structs.JobTypeSystem {
			continue
		}
		req.Allocs[a.ID] = &structs.DesiredTransition{Migrate: pointer.Of(true)}
		if !jobs[a.JobID] {
			jobs[a.JobID] = true
			req.Evals = append(req.Evals, &structs.Evaluation{ID: uuid.Generate(), Namespace: a.Namespace, Priority: a.Job.Priority,
				Type: a.Job.Type, TriggeredBy: structs.EvalTriggerNodeDrain, JobID: a.JobID, Status: structs.EvalStatusPending})
		}
	}
	if len(req.Allocs) > 0 {
		c.apply(structs.AllocUpdateDesiredTransitionRequestType, req)
		c.rest()
		c.finish()
	}
	return "drain of " + n.Name
}

// finish lets the clients stop what the servers want stopped, one after the other.
func (c *classCluster) finish() {
	c.t.Helper()
	iter, err := c.s.State().Allocs(nil, state.SortDefault)
	must.NoError(c.t, err)
	for raw := iter.Next(); raw != nil; raw = iter.Next() {
		a := raw.(*structs.Allocation)
		if !a.ServerTerminalStatus() || a.ClientTerminalStatus() {
			continue
		}
		a = a.Copy()
		a.ClientStatus = structs.AllocClientStatusComplete
		c.apply(structs.AllocClientUpdateRequestType, &structs.AllocUpdateRequest{Alloc: []*structs.Allocation{a}})
	}
}

var classWrite = structs.WriteRequest{Region: "global", Namespace: structs.DefaultNamespace}

func (c *classCluster) addNode() {
	i := len(c.nodes)
	n := mock.Node()
	n.ID, n.Name, n.Status = simtest.ID("class node", i, c.g.Uint64()), fmt.Sprint("n", i), structs.NodeStatusInit
	n.NodeClass = []string{"a", "b"}[c.g.IntN(2)]
	n.Attributes["unique.hostname"] = n.Name
	if c.chance(50) {
		n.Attributes[structs.NetworkPolicyNftablesAttr] = "true"
	}
	n.HostVolumes, n.NodeResources.Devices = map[string]*structs.ClientHostVolumeConfig{}, nil
	if n.NodeClass == "b" {
		dev := &structs.NodeDeviceResource{Vendor: "v", Type: "gpu", Name: "m"}
		for d := range 2 {
			dev.Instances = append(dev.Instances, &structs.NodeDevice{ID: fmt.Sprint("d", i, "-", d), Healthy: true})
		}
		n.NodeResources.Devices = []*structs.NodeDeviceResource{dev}
	}
	n.NodeResources.Networks = []*structs.NetworkResource{{Mode: "host", Device: "eth0", IP: "192.168.0.100", CIDR: "192.168.0.100/32"}}
	n.NodeResources.Cpu.CpuShares, n.ReservedResources = 1000, nil
	if c.perNode {
		n.Attributes["address"] = n.Name
	}
	for range 4 {
		c.change(n)
	}
	c.nodes = append(c.nodes, n)
	c.register(n)
	c.status(n, structs.NodeStatusReady)
}

func (c *classCluster) register(n *structs.Node) {
	c.rpc("Node.Register", &structs.NodeRegisterRequest{Node: n.Copy(), WriteRequest: classWrite}, &structs.NodeUpdateResponse{})
}

func (c *classCluster) status(n *structs.Node, status string) {
	n.Status = status
	c.rpc("Node.UpdateStatus", &structs.NodeUpdateStatusRequest{NodeID: n.ID, Status: status,
		WriteRequest: structs.WriteRequest{Region: "global", AuthToken: n.SecretID}}, &structs.NodeUpdateResponse{})
}

// change changes something of the node that is not in its class.
func (c *classCluster) change(n *structs.Node) string {
	switch c.g.IntN(7) {
	case 0:
		if _, ok := n.HostVolumes["data"]; ok {
			n.HostVolumes = map[string]*structs.ClientHostVolumeConfig{}
		} else {
			n.HostVolumes = map[string]*structs.ClientHostVolumeConfig{"data": {Name: "data"}}
		}
		return "host volume"
	case 1:
		n.Drivers["exec"] = &structs.DriverInfo{Detected: true, Healthy: !n.Drivers["exec"].Healthy}
		return "health of a driver"
	case 2:
		n.NodeResources.Cpu.CpuShares = int64(500 * (1 + c.g.IntN(4)))
		return "size"
	case 3:
		if len(n.NodeResources.Networks) > 1 {
			n.NodeResources.Networks = n.NodeResources.Networks[:1]
		} else {
			n.NodeResources.Networks = append(n.NodeResources.Networks, &structs.NetworkResource{Mode: "bridge"})
		}
		return "bridge network"
	case 4:
		name := []string{"memory.totalbytes", "cpu.frequency", "cpu.totalcompute"}[c.g.IntN(3)]
		n.Attributes[name] = fmt.Sprint(1000 + c.g.IntN(3))
		return name
	case 5:
		if n.Meta[structs.NodeMetaInstance] == "" {
			n.Meta[structs.NodeMetaInstance], n.Meta[structs.NodeMetaRequest] = n.Name, "request-"+n.Name
			n.Meta[structs.NodeMetaCreatedAt], n.Meta[structs.NodeMetaCertExpires] = "2026-12-01T00:00:00Z", "2027-02-01T00:00:00Z"
		} else {
			delete(n.Meta, structs.NodeMetaInstance)
		}
		return "instance"
	default:
		for _, dev := range n.NodeResources.Devices {
			for _, instance := range dev.Instances {
				instance.Healthy = c.chance(50)
			}
		}
		return "health of devices"
	}
}

func (c *classCluster) addJob() string {
	c.made++
	job := affJob(fmt.Sprint("app", c.made))
	kind := "service"
	if c.chance(20) {
		kind, job = "system", mock.SystemJob()
		job.TaskGroups[0].Networks = nil
	}
	job.ID, job.Priority, job.Constraints = fmt.Sprint("job", c.made), 50, nil
	if c.chance(30) {
		job.Namespace = "team"
	} else if c.chance(60) {
		job.Meta = map[string]string{"tier": "web"}
	}
	bridge := 25
	if job.Meta["tier"] == "web" {
		bridge = 70 // a policy has something to refuse
	}
	first := job.TaskGroups[0]
	job.TaskGroups = nil
	for i := range 1 + c.g.IntN(2) {
		tg := first.Copy()
		tg.Name, tg.Constraints = fmt.Sprint("g", i), nil
		if kind == "service" {
			tg.Count = 1 + c.g.IntN(4)
		}
		task := tg.Tasks[0]
		task.Driver, task.Services, task.Constraints = "exec", nil, nil
		task.Resources = &structs.Resources{CPU: 200 * (1 + c.g.IntN(6)), MemoryMB: 32}
		if c.chance(30) {
			tg.Constraints = append(tg.Constraints, &structs.Constraint{LTarget: "${node.class}", Operand: "=", RTarget: []string{"a", "b"}[c.g.IntN(2)]})
		}
		if c.chance(5) {
			tg.Constraints = append(tg.Constraints, &structs.Constraint{LTarget: "${attr.unique.hostname}", Operand: "!=", RTarget: "n0"})
		}
		if c.chance(25) {
			tg.Constraints = append(tg.Constraints, []*structs.Constraint{
				{LTarget: "${attr.memory.totalbytes}", Operand: ">=", RTarget: "1001"},
				{LTarget: "1001", Operand: ">=", RTarget: "${attr.cpu.frequency}"},
				{LTarget: "${attr.cpu.totalcompute}", Operand: "=", RTarget: "${attr.memory.totalbytes}"},
				{LTarget: "${meta.norca.instance}", Operand: structs.ConstraintAttributeIsNotSet},
				{LTarget: "${meta.norca.instance}", Operand: "=", RTarget: fmt.Sprint("n", c.g.IntN(6))},
				{LTarget: "${meta.norca.created_at}", Operand: "<", RTarget: "2026-12-02T00:00:00Z"},
			}[c.g.IntN(6)])
		}
		if kind == "service" && c.chance(30) {
			tg.Constraints = append(tg.Constraints, &structs.Constraint{Operand: structs.ConstraintDistinctHosts})
		}
		if c.chance(25) {
			tg.Volumes = map[string]*structs.VolumeRequest{"data": {Name: "data", Type: structs.VolumeTypeHost, Source: "data"}}
		}
		if c.chance(bridge) {
			tg.Networks = []*structs.NetworkResource{{Mode: "bridge"}}
		}
		if c.chance(25) {
			task.Resources.Devices = []*structs.RequestedDevice{{Name: "gpu", Count: uint64(1 + c.g.IntN(2))}}
		}
		job.TaskGroups = append(job.TaskGroups, tg)
	}
	c.jobs = append(c.jobs, job)
	c.rpc("Job.Register", &structs.JobRegisterRequest{Job: job,
		WriteRequest: structs.WriteRequest{Region: "global", Namespace: job.Namespace}}, &structs.JobRegisterResponse{})
	return kind + " job"
}

// oneOf returns mostly a node that is out, so that nodes also come back, and else the given one.
func (c *classCluster) oneOf(n *structs.Node, out func(*structs.Node) bool) *structs.Node {
	if i := slices.IndexFunc(c.nodes, out); i >= 0 && c.chance(60) {
		return c.nodes[i]
	}
	return n
}

func (c *classCluster) event() string {
	n := c.nodes[c.g.IntN(len(c.nodes))]
	if c.chance(8) {
		// The change comes while no tracker is on, as around a change of the leader
		c.s.blockedEvals.SetEnabled(false)
		what := c.change(n)
		c.register(n)
		c.rest()
		c.s.blockedEvals.SetEnabled(true)
		must.NoError(c.t, c.s.restoreEvals())
		return what + " of " + n.Name + " without a tracker"
	}
	switch p := c.g.IntN(100); {
	case p < 22 || len(c.jobs) == 0:
		return c.addJob()
	case p < 44:
		what := c.change(n)
		c.register(n)
		return what + " of " + n.Name
	case p < 50:
		return c.drain(n)
	case p < 58:
		return c.setQuota()
	case p < 66:
		return c.switchPolicy()
	case p < 76:
		n = c.oneOf(n, func(n *structs.Node) bool { return n.SchedulingEligibility == structs.NodeSchedulingIneligible })
		to := structs.NodeSchedulingIneligible
		if n.SchedulingEligibility == to {
			// A drain may not have ended yet, so that is what is taken back
			n.SchedulingEligibility = structs.NodeSchedulingEligible
			c.rpc("Node.UpdateDrain", &structs.NodeUpdateDrainRequest{NodeID: n.ID, MarkEligible: true, WriteRequest: classWrite}, &structs.NodeDrainUpdateResponse{})
			return n.Name + " eligible"
		}
		n.SchedulingEligibility = to
		c.rpc("Node.UpdateEligibility", &structs.NodeUpdateEligibilityRequest{NodeID: n.ID, Eligibility: to, WriteRequest: classWrite}, &structs.NodeEligibilityUpdateResponse{})
		return n.Name + " " + to
	case p < 83:
		n = c.oneOf(n, func(n *structs.Node) bool { return n.Status == structs.NodeStatusDown })
		to := structs.NodeStatusReady
		if n.Status == structs.NodeStatusReady {
			to = structs.NodeStatusDown
		}
		c.status(n, to)
		return n.Name + " " + to
	case p < 86:
		c.addNode()
		return "new node"
	default:
		i := c.g.IntN(len(c.jobs))
		job := c.jobs[i]
		c.jobs = slices.Delete(c.jobs, i, i+1)
		c.rpc("Job.Deregister", &structs.JobDeregisterRequest{JobID: job.ID,
			WriteRequest: structs.WriteRequest{Region: "global", Namespace: job.Namespace}}, &structs.JobDeregisterResponse{})
		c.rest()
		c.finish()
		return "end of " + job.ID
	}
}

// rest waits until no evaluation is on its way.
func (c *classCluster) rest() {
	c.t.Helper()
	calm := 0
	for deadline := time.Now().Add(20 * time.Second); calm < 3; time.Sleep(5 * time.Millisecond) {
		must.True(c.t, time.Now().Before(deadline), must.Sprint("the server does not come to rest"))
		stats := c.s.evalBroker.Stats()
		if len(c.s.blockedEvals.capacityChangeCh) > 0 || stats.TotalReady+stats.TotalUnacked+stats.TotalPending > 0 {
			calm = 0
			continue
		}
		calm++
	}
}

// asleep returns how many jobs wait, and those of them that a new evaluation places. What was
// only on its way to be woken is not one of them, so it looks again for a while.
func (c *classCluster) asleep() (waiting int, missed []string) {
	c.t.Helper()
	for deadline := time.Now().Add(5 * time.Second); ; {
		c.rest()
		waiting, missed = c.look()
		if len(missed) == 0 || time.Now().After(deadline) {
			return waiting, missed
		}
	}
}

func (c *classCluster) look() (waiting int, missed []string) {
	c.t.Helper()
	snap, err := c.s.State().Snapshot()
	must.NoError(c.t, err)
	for _, job := range c.jobs {
		evals, err := snap.EvalsByJob(nil, job.Namespace, job.ID)
		must.NoError(c.t, err)
		i := slices.IndexFunc(evals, func(e *structs.Evaluation) bool { return e.Status == structs.EvalStatusBlocked })
		if i < 0 {
			continue
		}
		waiting++
		out := simtest.Decide(snap, &structs.Evaluation{ID: uuid.Generate(), Namespace: job.Namespace, JobID: job.ID, Type: job.Type,
			Priority: job.Priority, TriggeredBy: structs.EvalTriggerJobRegister, Status: structs.EvalStatusPending})
		must.NoError(c.t, out.Err)
		if out.Plan != nil && len(out.Plan.NodeAllocation) > 0 {
			missed = append(missed, fmt.Sprintf("%s (%s), classes %v, short %v, plan %v", job.ID, job.Type, evals[i].ClassEligibility, evals[i].DeviceShortClasses, out.Parts))
		}
	}
	return waiting, missed
}
