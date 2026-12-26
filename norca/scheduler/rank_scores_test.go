// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"fmt"
	"maps"
	"math"
	"math/rand"
	"slices"
	"testing"
	"time"

	"github.com/hashicorp/go-set"
	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// The tests of this file check the scores by which the generic scheduler chooses a
// node: tables calculated by hand, properties of random states, and what the scores
// do to a cluster. All IDs come from a seed, and the order of the nodes from the ID
// of the evaluation, so a test places the same way each time.

// scoreCluster is a cluster with IDs from a seed.
type scoreCluster struct {
	t     *testing.T
	h     *Harness
	nodes []*structs.Node
	ids   int
}

func newScoreCluster(t *testing.T, seed, nodes int, edit func(i int, n *structs.Node)) *scoreCluster {
	t.Helper()
	c := &scoreCluster{t: t, h: NewHarness(t), ids: seed * 100_000}
	for i := range nodes {
		n := mock.Node()
		n.ID, n.Name = c.id(), fmt.Sprintf("n%d", i)
		if edit != nil {
			edit(i, n)
		}
		c.upsertNode(n)
		c.nodes = append(c.nodes, n)
	}
	return c
}

func (c *scoreCluster) id() string {
	c.ids++
	return fmt.Sprintf("%08x-0000-4000-8000-%012x", c.ids, c.ids*7919)
}

func (c *scoreCluster) upsertNode(n *structs.Node) {
	c.t.Helper()
	must.NoError(c.t, n.ComputeClass())
	must.NoError(c.t, c.h.State.UpsertNode(structs.MsgTypeTestSetup, c.h.NextIndex(), n))
}

func (c *scoreCluster) upsertJob(job *structs.Job) {
	c.t.Helper()
	must.NoError(c.t, job.Validate())
	must.NoError(c.t, c.h.State.UpsertJob(structs.MsgTypeTestSetup, c.h.NextIndex(), nil, job))
}

// running stores the job, and running allocations of its first group on the nodes.
func (c *scoreCluster) running(job *structs.Job, nodes ...*structs.Node) []*structs.Allocation {
	c.t.Helper()
	c.upsertJob(job)
	res := job.TaskGroups[0].Tasks[0].Resources
	var allocs []*structs.Allocation
	for i, n := range nodes {
		a := affinityAlloc(job, n, i, res.CPU)
		a.ID = c.id()
		a.AllocatedResources.Tasks["web"].Memory.MemoryMB = int64(res.MemoryMB)
		allocs = append(allocs, a)
	}
	c.store(allocs...)
	return allocs
}

func (c *scoreCluster) store(allocs ...*structs.Allocation) {
	c.t.Helper()
	must.NoError(c.t, c.h.State.UpsertAllocs(structs.MsgTypeTestSetup, c.h.NextIndex(), allocs))
}

// fail ends the allocation as failed, as its client reports it, and returns it as it
// is stored.
func (c *scoreCluster) fail(a *structs.Allocation, ago time.Duration) *structs.Allocation {
	c.t.Helper()
	failed := a.Copy()
	failed.ClientStatus = structs.AllocClientStatusFailed
	failed.TaskStates = map[string]*structs.TaskState{
		"web": {State: structs.TaskStateDead, Failed: true, FinishedAt: time.Now().Add(-ago)}}
	must.NoError(c.t, c.h.State.UpdateAllocsFromClient(structs.MsgTypeTestSetup, c.h.NextIndex(), []*structs.Allocation{failed}))
	stored, err := c.h.State.AllocByID(nil, a.ID)
	must.NoError(c.t, err)
	return stored
}

// place stores the job, evaluates it once and returns the new allocations.
func (c *scoreCluster) place(job *structs.Job) []*structs.Allocation {
	c.t.Helper()
	c.upsertJob(job)
	eval := &structs.Evaluation{
		ID: c.id(), Namespace: job.Namespace, JobID: job.ID, Priority: job.Priority,
		TriggeredBy: structs.EvalTriggerJobRegister, Status: structs.EvalStatusPending,
	}
	must.NoError(c.t, c.h.State.UpsertEvals(structs.MsgTypeTestSetup, c.h.NextIndex(), []*structs.Evaluation{eval}))
	must.NoError(c.t, c.h.Process(NewServiceScheduler, eval))
	must.Len(c.t, 1, c.h.Plans)
	return placedAllocs(c.h.Plans[0])
}

// count counts the allocations by a property of their node.
func (c *scoreCluster) count(allocs []*structs.Allocation, key func(*structs.Node) string) map[string]int {
	c.t.Helper()
	out := make(map[string]int)
	for _, a := range allocs {
		n, err := c.h.State.NodeByID(nil, a.NodeID)
		must.NoError(c.t, err)
		out[key(n)]++
	}
	return out
}

func nodeName(n *structs.Node) string       { return n.Name }
func nodeDatacenter(n *structs.Node) string { return n.Datacenter }

// datacenters gives the nodes the datacenters dc0, dc1, ... in turn.
func datacenters(count int) func(int, *structs.Node) {
	return func(i int, n *structs.Node) { n.Datacenter = fmt.Sprintf("dc%d", i%count) }
}

// scoreJob is a service job with one group "web" of one task.
func scoreJob(id string, count, cpu, memory int) *structs.Job {
	job := affinityJob(id, count)
	job.ID, job.Name = id, id
	job.Datacenters = []string{"*"}
	job.Constraints = nil
	tg := job.TaskGroups[0]
	tg.Constraints = nil
	tg.Tasks[0].Constraints = nil
	tg.Tasks[0].Resources = &structs.Resources{CPU: cpu, MemoryMB: memory}
	return job
}

func evenSpread(attribute string, weight int8) *structs.Spread {
	return &structs.Spread{Attribute: attribute, Weight: weight}
}

func targetSpread(attribute string, weight int8, percents map[string]uint8) *structs.Spread {
	s := evenSpread(attribute, weight)
	for _, value := range slices.Sorted(maps.Keys(percents)) {
		s.SpreadTarget = append(s.SpreadTarget, &structs.SpreadTarget{Value: value, Percent: percents[value]})
	}
	return s
}

// scoreStack returns the stack of the scheduler for the job, with an empty plan.
func (c *scoreCluster) scoreStack(job *structs.Job) (*GenericStack, *EvalContext) {
	c.t.Helper()
	plan := (&structs.Evaluation{ID: c.id(), Priority: job.Priority}).MakePlan(job)
	ctx := NewEvalContext(nil, c.h.State, plan, testlog.HCLogger(c.t))
	stack := NewGenericStack(false, ctx)
	stack.SetNodes(slices.Clone(c.nodes))
	stack.SetJob(job)
	return stack, ctx
}

// scores returns the scores of one node, by scorer, with the final one.
func scores(t *testing.T, stack *GenericStack, tg *structs.TaskGroup, node *structs.Node) (map[string]float64, float64) {
	t.Helper()
	option := stack.Select(tg, &SelectOptions{Nodes: []*structs.Node{node}})
	must.NotNil(t, option)
	metrics := stack.ctx.Metrics()
	metrics.PopulateScoreMetaData()
	meta := metrics.MaxNormScore()
	must.NotNil(t, meta)
	must.Eq(t, option.FinalScore, meta.NormScore)
	return meta.Scores, option.FinalScore
}

// TestNodeAffinity_Table: the score is the sum of the weights that match, divided by
// the sum of the absolute weights. It counts for a node that matches nothing too.
func TestNodeAffinity_Table(t *testing.T) {
	ci.Parallel(t)

	affinity := func(rack string, weight int8) *structs.Affinity {
		return &structs.Affinity{LTarget: "${meta.rack}", RTarget: rack, Operand: "=", Weight: weight}
	}
	for _, tc := range []struct {
		name       string
		affinities []*structs.Affinity
		r1, r2, no float64 // nodes of rack r1, of rack r2, and without a rack
	}{
		{"one", []*structs.Affinity{affinity("r1", 1)}, 1, 0, 0},                                                              // 1/1
		{"negative", []*structs.Affinity{affinity("r1", -100)}, -1, 0, 0},                                                     // -100/100
		{"two", []*structs.Affinity{affinity("r1", 100), affinity("r2", 50)}, 2. / 3, 1. / 3, 0},                              // 100/150, 50/150
		{"mixed", []*structs.Affinity{affinity("r1", 25), affinity("r2", -75)}, 0.25, -0.75, 0},                               // 25/100, -75/100
		{"cancel", []*structs.Affinity{affinity("r1", 40), affinity("r1", -40)}, 0, 0, 0},                                     // 0/80
		{"limits", []*structs.Affinity{affinity("r1", 100), affinity("r1", 100)}, 1, 0, 0},                                    // 200/200
		{"job, group and task", []*structs.Affinity{affinity("r1", 10), affinity("r1", 30), affinity("r2", 60)}, 0.4, 0.6, 0}, // 40/100, 60/100
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newScoreCluster(t, 1, 3, func(i int, n *structs.Node) {
				if i < 2 {
					n.Meta["rack"] = fmt.Sprintf("r%d", i+1)
				}
			})
			job := scoreJob("web", 1, 500, 500)
			// The levels of the job file: one after the other
			for i, a := range tc.affinities {
				switch i {
				case 0:
					job.Affinities = append(job.Affinities, a)
				case 1:
					job.TaskGroups[0].Affinities = append(job.TaskGroups[0].Affinities, a)
				default:
					job.TaskGroups[0].Tasks[0].Affinities = append(job.TaskGroups[0].Tasks[0].Affinities, a)
				}
			}
			stack, _ := c.scoreStack(job)
			for i, want := range []float64{tc.r1, tc.r2, tc.no} {
				got, final := scores(t, stack, job.TaskGroups[0], c.nodes[i])
				must.InDelta(t, want, got["node-affinity"], 1e-9, must.Sprintf("node %d", i))
				// The mean of two scores, also when one is 0
				must.InDelta(t, (got["binpack"]+want)/2, final, 1e-9)
			}
		})
	}
}

// TestJobAntiAffinity_Table: -(n+1)/count for n allocations of the group on the node, and
// nothing without one. Those of another group or job do not count.
func TestJobAntiAffinity_Table(t *testing.T) {
	ci.Parallel(t)

	for _, tc := range []struct {
		count, own int
		want       float64
	}{
		{10, 0, 0},
		{10, 1, -0.2},  // -2/10
		{10, 3, -0.4},  // -4/10
		{100, 1, -.02}, // -2/100
		{2, 1, -1},     // -2/2
		{1, 1, -2},     // -2/1: below -1, for the canary of a group of one
		{0, 1, -2},     // the same for the canary of a group that was scaled to 0
	} {
		t.Run(fmt.Sprintf("count %d, %d on the node", tc.count, tc.own), func(t *testing.T) {
			c := newScoreCluster(t, 1, 1, nil)
			node := c.nodes[0]
			c.running(scoreJob("other", 1, 100, 100), node)
			job := scoreJob("web", tc.count, 100, 100)
			group := job.TaskGroups[0].Copy()
			group.Name = "api"
			job.TaskGroups = append(job.TaskGroups, group)
			c.running(job, slices.Repeat([]*structs.Node{node}, tc.own)...)
			api := affinityAlloc(job, node, 0, 100)
			api.TaskGroup = "api"
			c.store(api)

			stack, _ := c.scoreStack(job)
			got, final := scores(t, stack, job.TaskGroups[0], node)
			must.InDelta(t, tc.want, got["job-anti-affinity"], 1e-9)
			want := got["binpack"]
			if tc.own > 0 {
				want = (want + tc.want) / 2
			}
			must.InDelta(t, want, final, 1e-9)
		})
	}
}

// TestJobAntiAffinity_Namespace: a job of the same name in another namespace is another
// job. Four nodes have the ssd that the job prefers, and each runs a "db" of the
// namespace dev. The job "db" of the namespace default has nothing on them, so it is placed
// on one of the four: (binpack + 1) / 2 there, binpack / 2 elsewhere.
func TestJobAntiAffinity_Namespace(t *testing.T) {
	ci.Parallel(t)

	c := newScoreCluster(t, 1, 20, func(i int, n *structs.Node) {
		if i < 4 {
			n.Meta["disk"] = "ssd"
		}
	})
	must.NoError(t, c.h.State.UpsertNamespaces(c.h.NextIndex(), []*structs.Namespace{{Name: "dev"}}))
	dev := scoreJob("db", 4, 100, 100)
	dev.Namespace = "dev"
	c.running(dev, c.nodes[:4]...)

	job := scoreJob("db", 1, 500, 500)
	job.Affinities = []*structs.Affinity{{LTarget: "${meta.disk}", RTarget: "ssd", Operand: "=", Weight: 100}}
	placed := c.place(job)
	must.Eq(t, map[string]int{"ssd": 1}, c.count(placed, func(n *structs.Node) string { return n.Meta["disk"] }))
}

// TestNormalizedScore_Table: the mean m of the preferences, and with penalties of the sum p
// m - (|m| + |p|)/(n + 1).
func TestNormalizedScore_Table(t *testing.T) {
	ci.Parallel(t)

	for _, tc := range []struct {
		name        string
		preferences []float64
		penalty     float64
		want        float64
	}{
		{"one", []float64{0.4}, 0, 0.4},
		{"mean", []float64{0.4, 1, -0.5}, 0, 0.3},           // 0.9/3
		{"mean below 0", []float64{0, -1}, 0, -0.5},         // -1/2
		{"penalty, above 0", []float64{0.4}, -0.2, 0.1},     // (0.4 - 0.2)/2
		{"penalty, two", []float64{0.4, 1}, -0.2, 0.4},      // (1.4 - 0.2)/3
		{"penalty, at 0", []float64{0.5, -0.5}, -0.6, -0.2}, // -0.6/3
		{"penalty, below 0", []float64{0, -1}, -0.1, -0.7},  // -0.5 - 0.6/3
		{"only a penalty", nil, -0.75, -0.75},
		{"nothing", nil, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			must.InDelta(t, tc.want, normalizedScore(tc.preferences, tc.penalty), 1e-9)
		})
	}
}

// TestNormalizedScore_Properties checks on random nodes, with all scorers that come after
// bin packing, what a user may expect of the final score:
//
//   - without a penalty it is the mean of the preferences
//   - a penalty lowers it: a failed allocation on the node, one of the group, one more
//   - a better preference raises it, with the same penalties
//   - it has the range that the comment of normalizedScore gives
//   - it does not depend on the order of the nodes
func TestNormalizedScore_Properties(t *testing.T) {
	ci.Parallel(t)

	const seed = 1
	random := rand.New(rand.NewSource(seed))
	c := newScoreCluster(t, 1, 12, datacenters(3))
	for round := range 300 {
		msg := must.Sprintf("seed %d, round %d", seed, round)
		job := scoreJob("web", 1+random.Intn(100), 100, 100)
		if random.Intn(2) == 0 {
			job.Spreads = []*structs.Spread{evenSpread("${node.datacenter}", 50)}
		}
		if random.Intn(2) == 0 {
			job.Affinities = []*structs.Affinity{{LTarget: "${node.datacenter}", RTarget: "dc1", Operand: "=", Weight: int8(1 - 2*random.Intn(2))}}
		}
		tg := job.TaskGroups[0]
		_, ctx := c.scoreStack(job)

		// The nodes with their bin packing score, some with the group and some
		// where an allocation would be preempted
		type input struct {
			binpack   float64
			own       int
			preempted []*structs.Allocation
		}
		inputs := make(map[string]input)
		failed := make(map[string]struct{})
		for _, n := range c.nodes {
			in := input{binpack: random.Float64(), own: max(0, random.Intn(6)-3)}
			if random.Intn(3) == 0 {
				in.preempted = []*structs.Allocation{{Job: &structs.Job{Priority: 1 + random.Intn(100)}}}
			}
			inputs[n.ID] = in
			if random.Intn(3) == 0 {
				failed[n.ID] = struct{}{}
			}
			for i := range in.own {
				a := affinityAlloc(job, n, i, 100)
				a.ID = c.id()
				ctx.Plan().AppendAlloc(a, nil)
			}
		}
		rank := func(nodes []*structs.Node, failed map[string]struct{}, edit func(*input)) map[string]*RankedNode {
			var options []*RankedNode
			for _, n := range nodes {
				in := inputs[n.ID]
				edit(&in)
				option := &RankedNode{Node: n, Scores: []float64{in.binpack}, Proposed: []*structs.Allocation{}, PreemptedAllocs: in.preempted}
				for i := range in.own {
					option.Proposed = append(option.Proposed, affinityAlloc(job, n, i, 100))
				}
				options = append(options, option)
			}
			antiAffinity := NewJobAntiAffinityIterator(ctx, NewStaticRankIterator(ctx, options), "")
			antiAffinity.SetJob(job)
			antiAffinity.SetTaskGroup(tg)
			penalty := NewNodeReschedulingPenaltyIterator(ctx, antiAffinity)
			penalty.SetPenaltyNodes(failed)
			affinity := NewNodeAffinityIterator(ctx, penalty)
			affinity.SetJob(job)
			affinity.SetTaskGroup(tg)
			spread := NewSpreadIterator(ctx, affinity)
			spread.SetJob(job)
			spread.SetTaskGroup(tg)
			out := make(map[string]*RankedNode)
			for _, option := range collectRanked(NewScoreNormalizationIterator(ctx, NewPreemptionScoringIterator(ctx, spread))) {
				out[option.Node.ID] = option
			}
			must.MapLen(t, len(nodes), out)
			return out
		}

		same := func(*input) {}
		all := make(map[string]struct{})
		for _, n := range c.nodes {
			all[n.ID] = struct{}{}
		}
		got := rank(c.nodes, failed, same)
		clean := rank(c.nodes, nil, func(in *input) { in.own = 0 })
		crowded := rank(c.nodes, failed, func(in *input) { in.own++ })
		failedToo := rank(c.nodes, all, same)
		better := rank(c.nodes, failed, func(in *input) { in.binpack += 0.1 })
		shuffled := slices.Clone(c.nodes)
		random.Shuffle(len(shuffled), func(i, j int) { shuffled[i], shuffled[j] = shuffled[j], shuffled[i] })
		reordered := rank(shuffled, failed, same)

		for _, n := range c.nodes {
			score := got[n.ID].FinalScore
			sum := 0.0
			for _, preference := range clean[n.ID].Scores {
				sum += preference
			}
			mean := sum / float64(len(clean[n.ID].Scores))
			must.InDelta(t, mean, clean[n.ID].FinalScore, 1e-9, msg)
			_, hasFailed := failed[n.ID]
			if inputs[n.ID].own > 0 || hasFailed {
				must.Less(t, mean, score, msg)
			}
			must.Less(t, score, crowded[n.ID].FinalScore, msg)
			if !hasFailed {
				must.Less(t, score, failedToo[n.ID].FinalScore, msg)
			}
			must.Greater(t, score, better[n.ID].FinalScore, msg)
			must.Eq(t, score, reordered[n.ID].FinalScore, msg)

			preferences := got[n.ID].Scores
			low, high := slices.Min(preferences), slices.Max(preferences)
			lowest := low - (max(math.Abs(low), math.Abs(high))+math.Abs(got[n.ID].Penalty))/float64(len(preferences)+1)
			must.Between(t, lowest-1e-9, score, high+1e-9, msg)
		}
	}
}

// TestServiceSched_InstancesApart: with twice as many equal empty nodes as instances, no
// two instances share a node, whatever else the job prefers.
func TestServiceSched_InstancesApart(t *testing.T) {
	ci.Parallel(t)

	for _, tc := range []struct {
		name        string
		datacenters int
		edit        func(*structs.Job)
	}{
		{"plain", 1, func(*structs.Job) {}},
		{"spread over the only datacenter", 1, func(job *structs.Job) {
			job.Spreads = []*structs.Spread{evenSpread("${node.datacenter}", 50)}
		}},
		{"spread over three datacenters", 3, func(job *structs.Job) {
			job.Spreads = []*structs.Spread{evenSpread("${node.datacenter}", 50)}
		}},
		{"avoids what every node has", 1, func(job *structs.Job) {
			job.Affinities = []*structs.Affinity{{LTarget: "${attr.kernel.name}", RTarget: "linux", Operand: "=", Weight: -100}}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newScoreCluster(t, 1, 60, datacenters(tc.datacenters))
			job := scoreJob("web", 30, 100, 100)
			tc.edit(job)
			nodes := c.count(c.place(job), nodeName)
			must.MapLen(t, 30, nodes, must.Sprintf("30 instances on %d of 60 nodes: %v", len(nodes), nodes))
		})
	}
}

// TestServiceSched_RescheduleElsewhere: the only instance of a group failed. With 25 % for each of four
// datacenters the wanted count is 0.25, so the boost is (0.25 - 1) / 0.25 = -3 in every one.
// The failed node has -1 more, so another one is better.
func TestServiceSched_RescheduleElsewhere(t *testing.T) {
	ci.Parallel(t)

	c := newScoreCluster(t, 1, 40, datacenters(4))
	job := scoreJob("web", 1, 500, 500)
	job.Spreads = []*structs.Spread{targetSpread("${node.datacenter}", 50,
		map[string]uint8{"dc0": 25, "dc1": 25, "dc2": 25, "dc3": 25})}
	failed := c.fail(c.running(job, c.nodes[7])[0], time.Minute)
	placed := c.place(job)
	must.Len(t, 1, placed)
	must.Eq(t, failed.ID, placed[0].PreviousAllocation)
	must.NotEq(t, c.nodes[7].Name, placed[0].NodeName, must.Sprint("placed again on the node it failed on"))
}

// evenBoost is the boost of a datacenter with the counts. ready are the datacenters with a ready
// node, all of the counts if none is given.
func evenBoost(counts map[string]uint64, datacenter string, ready ...string) float64 {
	if len(ready) == 0 {
		ready = slices.Collect(maps.Keys(counts))
	}
	return evenSpreadScoreBoost(&propertySet{
		existingValues:  counts,
		targetAttribute: "${node.datacenter}",
		targetValues:    set.From([]string{}),
	}, &structs.Node{Datacenter: datacenter}, ready)
}

// TestEvenSpread_Table: from a count to the next larger one the boost falls by
// 2*(larger-smaller)/smaller, at most 1. The range is 2, half above 0, or 1 below 0 when a ready
// value is unused. When the steps need more, the widest are cut to one limit. Without any the
// boost is 1, and -1 without the attribute.
func TestEvenSpread_Table(t *testing.T) {
	ci.Parallel(t)

	dcs := func(numbers ...int) (out []string) {
		for _, n := range numbers {
			out = append(out, fmt.Sprintf("dc%d", n))
		}
		return out
	}
	for _, tc := range []struct {
		name   string
		counts []uint64 // of dc0, dc1, ...
		ready  []string
		want   []float64
	}{
		{"nothing in use", []uint64{0}, dcs(0), []float64{0}},
		{"all cleared", []uint64{0, 0}, dcs(0, 1), []float64{0, 0}},
		{"even", []uint64{2, 2}, dcs(0, 1), []float64{0, 0}},
		{"even and one unused", []uint64{3, 3, 0}, dcs(0, 1, 2), []float64{0, 0, 1}},
		{"even and one lost", []uint64{3, 0}, dcs(0), []float64{0}},
		{"10 and 11", []uint64{10, 11}, dcs(0, 1), []float64{0.1, -0.1}},
		{"10, 11 and one unused", []uint64{10, 11, 0}, dcs(0, 1, 2), []float64{0, -0.2, 1}},
		{"3 and 4", []uint64{3, 4}, dcs(0, 1), []float64{1. / 3, -1. / 3}},
		{"1 and 20", []uint64{1, 20}, dcs(0, 1), []float64{0.5, -0.5}},
		{"1, 20 and one unused", []uint64{1, 20, 0}, dcs(0, 1, 2), []float64{0, -1, 1}},
		{"2, 5 and 100", []uint64{2, 5, 100}, dcs(0, 1, 2), []float64{1, 0, -1}},
		{"3, 20 and 21", []uint64{3, 20, 21}, dcs(0, 1, 2), []float64{0.55, -0.45, -0.55}},
		{"cleared and unused", []uint64{0, 5, 20, 0}, dcs(0, 1, 2, 3), []float64{1, 0, -1, 1}},
		// Steps of 1, 1, 1 and 0.2: 0.2 stays, the others share 1.8
		{"1, 3, 9, 30 and 33", []uint64{1, 3, 9, 30, 33}, dcs(0, 1, 2, 3, 4), []float64{1, 0.4, -0.2, -0.8, -1}},
		// The same with a range of 1: the others share 0.8
		{"those and one unused", []uint64{1, 3, 9, 30, 33, 0}, dcs(0, 1, 2, 3, 4, 5), []float64{0, -0.8 / 3, -1.6 / 3, -0.8, -1, 1}},
		// Those that are not ready change nothing, and dc2 is asked for an allocation that runs there
		{"30 and 33, others not ready", []uint64{30, 33, 9, 1, 0}, dcs(0, 1), []float64{0.1, -0.1, 0.6}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			counts := make(map[string]uint64)
			for i, count := range tc.counts {
				counts[fmt.Sprintf("dc%d", i)] = count
			}
			for i, want := range tc.want {
				datacenter := fmt.Sprintf("dc%d", i)
				must.InDelta(t, want, evenBoost(counts, datacenter, tc.ready...), 1e-9, must.Sprint(datacenter))
			}
		})
	}

	racks := &propertySet{
		existingValues:  map[string]uint64{"r0": 2, "r1": 3},
		targetAttribute: "${meta.rack}",
		targetValues:    set.From([]string{}),
	}
	must.Eq(t, -1, evenSpreadScoreBoost(racks, mock.Node(), nil))
}

// TestTargetSpread_BelowShareIsBetter: a value that is below its share after the placement has a
// higher boost than one that is above it, whatever the shares are.
func TestTargetSpread_BelowShareIsBetter(t *testing.T) {
	ci.Parallel(t)

	const seed = 5
	random := rand.New(rand.NewSource(seed))
	for range 10_000 {
		count := 1 + random.Intn(100)
		a, b := float64(1+random.Intn(100))/100*float64(count), float64(1+random.Intn(100))/100*float64(count)
		usedA, usedB := 1+random.Intn(count), 1+random.Intn(count)
		if float64(usedA) < a && float64(usedB) > b {
			must.Greater(t, targetBoost(b, uint64(usedB)), targetBoost(a, uint64(usedA)), must.Sprintf("seed %d", seed))
		}
	}
}

// TestStack_LimitTable: the number of nodes to score is ceil(log2 n), at least 2, and 2 for batch.
func TestStack_LimitTable(t *testing.T) {
	ci.Parallel(t)

	for _, tc := range []struct{ nodes, service int }{
		{1, 2}, {2, 2}, {4, 2}, {5, 3}, {8, 3}, {9, 4}, {1000, 10}, {1024, 10}, {1025, 11},
	} {
		for _, batch := range []bool{false, true} {
			_, ctx := testContext(t)
			stack := NewGenericStack(batch, ctx)
			nodes := make([]*structs.Node, tc.nodes)
			for i := range nodes {
				nodes[i] = &structs.Node{ID: fmt.Sprint(i)}
			}
			stack.SetNodes(nodes)
			want := tc.service
			if batch {
				want = 2
			}
			must.Eq(t, want, stack.limit.limit, must.Sprintf("%d nodes, batch %v", tc.nodes, batch))
		}
	}
}

// TestEvenSpread_FewerIsBetter: a value with fewer allocations has a higher boost than
// one with more, those with the same number have the same, and all are from -1 to 1. The
// values without any are among them: unused, or emptied by a planned stop.
func TestEvenSpread_FewerIsBetter(t *testing.T) {
	ci.Parallel(t)

	const seed = 2
	random := rand.New(rand.NewSource(seed))
	for range 5000 {
		counts := make(map[string]uint64)
		most := 1 + random.Intn(200)
		for i := range 1 + random.Intn(5) {
			counts[fmt.Sprintf("dc%d", i)] = uint64(max(0, random.Intn(most+most/4+1)-most/4))
		}
		values := append(slices.Sorted(maps.Keys(counts)), "unused")
		for _, a := range values {
			boost := evenBoost(counts, a, values...)
			must.Between(t, -1, boost, 1, must.Sprintf("seed %d: %v, %s", seed, counts, a))
			for _, b := range values {
				switch msg := must.Sprintf("seed %d: %v, %s against %s", seed, counts, a, b); {
				case counts[a] < counts[b]:
					must.Greater(t, evenBoost(counts, b, values...), boost, msg)
				case counts[a] == counts[b]:
					must.Eq(t, evenBoost(counts, b, values...), boost, msg)
				}
			}
		}
	}
}

// TestEvenSpread_NodesWithoutTheAttribute: half of the nodes have no rack. They get the lowest
// boost, so with room for all instances in the racks none is outside.
func TestEvenSpread_NodesWithoutTheAttribute(t *testing.T) {
	ci.Parallel(t)

	c := newScoreCluster(t, 1, 40, func(i int, n *structs.Node) {
		if i%4 < 2 {
			n.Meta["rack"] = fmt.Sprintf("r%d", i%2)
		}
	})
	job := scoreJob("web", 12, 500, 500)
	job.Constraints = []*structs.Constraint{{Operand: structs.ConstraintDistinctHosts, RTarget: "true"}}
	job.Spreads = []*structs.Spread{evenSpread("${meta.rack}", 50)}
	must.Eq(t, map[string]int{"r0": 6, "r1": 6},
		c.count(c.place(job), func(n *structs.Node) string { return n.Meta["rack"] }))
}

// TestEvenSpread_Weight: dc1 has one rack, dc0 has nine. Even datacenters are 10 and 10, even
// racks 18 and 2. With the weights 100 and 1 the datacenters decide.
func TestEvenSpread_Weight(t *testing.T) {
	ci.Parallel(t)

	c := newScoreCluster(t, 1, 90, func(i int, n *structs.Node) {
		n.Datacenter, n.Meta["rack"] = "dc0", fmt.Sprintf("r%d", i%9)
		if i%2 == 1 {
			n.Datacenter, n.Meta["rack"] = "dc1", "r9"
		}
	})
	job := scoreJob("web", 20, 100, 100)
	job.Constraints = []*structs.Constraint{{Operand: structs.ConstraintDistinctHosts, RTarget: "true"}}
	job.Spreads = []*structs.Spread{evenSpread("${node.datacenter}", 100), evenSpread("${meta.rack}", 1)}
	got := c.count(c.place(job), nodeDatacenter)
	must.GreaterEq(t, 8, got["dc1"], must.Sprintf("%v", got))
}

// TestTargetSpread_Table: the boost is (wanted - (used + 1)) / wanted, times the weight, divided by
// the sum of the weights, with wanted = percent * count. count is 10.
func TestTargetSpread_Table(t *testing.T) {
	ci.Parallel(t)

	for _, tc := range []struct {
		name    string
		spreads []*structs.Spread
		used    []int // in dc0, dc1, dc2
		want    []float64
	}{
		{"nothing placed", []*structs.Spread{targetSpread("${node.datacenter}", 50, map[string]uint8{"dc0": 50, "dc1": 30, "dc2": 20})},
			[]int{0, 0, 0}, []float64{0.8, 2. / 3, 0.5}}, // 4/5, 2/3, 1/2
		{"below, at and above the share", []*structs.Spread{targetSpread("${node.datacenter}", 50, map[string]uint8{"dc0": 50, "dc1": 30, "dc2": 20})},
			[]int{4, 3, 6}, []float64{0, -1. / 3, -2.5}}, // 0/5, -1/3, (2-7)/2
		{"the rest is one share", []*structs.Spread{targetSpread("${node.datacenter}", 1, map[string]uint8{"dc0": 50})},
			[]int{0, 2, 1}, []float64{0.8, 0.2, 0.2}}, // (5-(2+1+1))/5 for both
		{"no share left", []*structs.Spread{targetSpread("${node.datacenter}", 100, map[string]uint8{"dc0": 60, "dc1": 40})},
			[]int{0, 0, 0}, []float64{5. / 6, 0.75, -1}},
		{"zero percent", []*structs.Spread{targetSpread("${node.datacenter}", 100, map[string]uint8{"dc0": 60, "dc1": 40, "dc2": 0})},
			[]int{0, 0, 0}, []float64{5. / 6, 0.75, -1}},
		{"only zero percent", []*structs.Spread{targetSpread("${node.datacenter}", 100, map[string]uint8{"dc2": 0})},
			[]int{1, 2, 0}, []float64{0.6, 0.6, -1}}, // (10-(3+1))/10 for both
		{"two spreads", []*structs.Spread{
			targetSpread("${node.datacenter}", 75, map[string]uint8{"dc0": 50, "dc1": 50}),
			targetSpread("${node.unique.name}", 25, map[string]uint8{"n0": 50, "n1": 50})},
			// n0: (5-2)/5 * 3/4 + (5-2)/5 * 1/4; n2 is in no share of either: -3/4 - 1/4
			[]int{1, 0, 0}, []float64{0.6, 0.8, -1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newScoreCluster(t, 1, 3, datacenters(3))
			job := scoreJob("web", 10, 50, 50)
			job.Spreads = tc.spreads
			var nodes []*structs.Node
			for i, n := range tc.used {
				nodes = append(nodes, slices.Repeat([]*structs.Node{c.nodes[i]}, n)...)
			}
			c.running(job, nodes...)
			stack, _ := c.scoreStack(job)
			for i, want := range tc.want {
				got, _ := scores(t, stack, job.TaskGroups[0], c.nodes[i])
				must.InDelta(t, want, got["allocation-spread"], 1e-9, must.Sprintf("dc%d", i))
			}
		})
	}
}

// TestTargetSpread_ZeroCounts: a boost of 0 is a score like any other. dc0 has 4 of its 5 instances,
// so its boost is (5-5)/5 = 0, that of dc1 with 3 is (5-4)/5 = 0.2. The nodes are
// equal otherwise, so dc1 is better.
func TestTargetSpread_ZeroCounts(t *testing.T) {
	ci.Parallel(t)

	c := newScoreCluster(t, 1, 60, datacenters(2))
	job := scoreJob("web", 10, 500, 500)
	job.Spreads = []*structs.Spread{targetSpread("${node.datacenter}", 50, map[string]uint8{"dc0": 50, "dc1": 50})}
	c.running(job, c.nodes[0], c.nodes[2], c.nodes[4], c.nodes[6], c.nodes[1], c.nodes[3], c.nodes[5])
	stack, _ := c.scoreStack(job)
	_, dc0 := scores(t, stack, job.TaskGroups[0], c.nodes[20])
	_, dc1 := scores(t, stack, job.TaskGroups[0], c.nodes[21])
	must.Greater(t, dc0, dc1)
}

// TestTargetSpread_OnlyZeroPercent: a target of 0 percent for dc2, and nothing else: all
// instances belong to the other two.
func TestTargetSpread_OnlyZeroPercent(t *testing.T) {
	ci.Parallel(t)

	c := newScoreCluster(t, 1, 60, datacenters(3))
	job := scoreJob("web", 12, 500, 500)
	job.Constraints = []*structs.Constraint{{Operand: structs.ConstraintDistinctHosts, RTarget: "true"}}
	job.Spreads = []*structs.Spread{targetSpread("${node.datacenter}", 50, map[string]uint8{"dc2": 0})}
	got := c.count(c.place(job), nodeDatacenter)
	must.Zero(t, got["dc2"], must.Sprintf("%v", got))
}

// TestTargetSpread_NoRest: percents with a sum of 100 leave nothing for other values,
// so these have a boost of -1, whatever the sum of the fractions rounds to.
func TestTargetSpread_NoRest(t *testing.T) {
	ci.Parallel(t)

	var wrong []string
	lowest := 0.0
	for a := uint8(1); a < 98; a++ {
		for b := uint8(1); a+b < 99; b++ {
			iter := NewSpreadIterator(nil, nil)
			tg := &structs.TaskGroup{Name: "web", Count: 10, Spreads: []*structs.Spread{
				targetSpread("${node.datacenter}", 50, map[string]uint8{"dc0": a, "dc1": b, "dc2": 100 - a - b})}}
			iter.computeSpreadInfo(tg)
			for _, info := range iter.tgSpreadInfo["web"].blocks {
				if rest, ok := info.desiredCounts[implicitTarget]; ok {
					wrong = append(wrong, fmt.Sprintf("%d %d %d", a, b, 100-a-b))
					lowest = min(lowest, targetBoost(rest, 1))
				}
			}
		}
	}
	if len(wrong) > 0 {
		t.Fatalf("%d of 4753 sums of 100 leave a rest, such as %s; the lowest boost is %g", len(wrong), wrong[0], lowest)
	}
}

// TestSpread_GroupsAlike: eight equal groups of ten, with a spread of the job over two
// datacenters. The nodes of dc0 are busier, so bin packing prefers them. Each
// group is spread like the first one.
func TestSpread_GroupsAlike(t *testing.T) {
	ci.Parallel(t)

	c := newScoreCluster(t, 1, 40, datacenters(2))
	var busy []*structs.Node
	for i := range 20 {
		busy = append(busy, c.nodes[2*i])
	}
	c.running(scoreJob("other", 20, 2000, 4000), busy...)

	job := scoreJob("web", 10, 100, 100)
	job.Spreads = []*structs.Spread{targetSpread("${node.datacenter}", 50, map[string]uint8{"dc0": 50, "dc1": 50})}
	group := job.TaskGroups[0]
	job.TaskGroups = nil
	for i := range 8 {
		tg := group.Copy()
		tg.Name = fmt.Sprintf("g%d", i)
		job.TaskGroups = append(job.TaskGroups, tg)
	}
	byGroup := make(map[string]int)
	for _, a := range c.place(job) {
		if node, err := c.h.State.NodeByID(nil, a.NodeID); err == nil && node.Datacenter == "dc1" {
			byGroup[a.TaskGroup]++
		}
	}
	for _, tg := range job.TaskGroups {
		must.InDelta(t, float64(byGroup["g0"]), float64(byGroup[tg.Name]), 1,
			must.Sprintf("instances of 10 in dc1, by group: %v", byGroup))
	}
}

// TestStack_GroupAfterAnother: the score of a node for a group is the same when another
// group was placed before it, and the same as in the placement simulation, which
// has a stack for each question.
func TestStack_GroupAfterAnother(t *testing.T) {
	ci.Parallel(t)

	for _, tc := range []struct {
		name string
		edit func(*structs.Job)
	}{
		{"plain", func(*structs.Job) {}},
		{"affinity", func(job *structs.Job) {
			job.Affinities = []*structs.Affinity{{LTarget: "${node.datacenter}", RTarget: "dc1", Operand: "=", Weight: 30}}
			job.TaskGroups[0].Affinities = []*structs.Affinity{{LTarget: "${node.datacenter}", RTarget: "dc0", Operand: "=", Weight: 70}}
		}},
		{"separate", func(job *structs.Job) {
			job.TaskGroups[1].Separate = []*structs.AllocAffinity{{
				Selector: map[string]string{"app": "web"}, Scope: "${node.datacenter}", Weight: 50}}
		}},
		{"even spread", func(job *structs.Job) {
			job.Spreads = []*structs.Spread{evenSpread("${node.datacenter}", 50)}
		}},
		{"spread with targets", func(job *structs.Job) {
			job.Spreads = []*structs.Spread{targetSpread("${node.datacenter}", 50, map[string]uint8{"dc0": 30, "dc1": 70})}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newScoreCluster(t, 1, 4, datacenters(2))
			job := scoreJob("web", 10, 100, 100)
			second := job.TaskGroups[0].Copy()
			second.Name = "api"
			job.TaskGroups = append(job.TaskGroups, second)
			tc.edit(job)
			moving := c.running(job, c.nodes[0], c.nodes[3])[1].Copy()
			moving.ID, moving.TaskGroup = c.id(), "api"
			moving.Name = structs.AllocName(job.ID, "api", 0)
			c.store(moving)
			job, err := c.h.State.JobByID(nil, job.Namespace, job.ID)
			must.NoError(t, err)

			alone, ctxAlone := c.scoreStack(job)
			after, ctxAfter := c.scoreStack(job)
			for _, ctx := range []*EvalContext{ctxAlone, ctxAfter} {
				ctx.Plan().AppendStoppedAlloc(moving, allocMigrating, "", "")
			}
			must.NotNil(t, after.Select(job.TaskGroups[0], &SelectOptions{}))
			check := simCheck(t, newSim(t, c.h), moving)
			for _, node := range c.nodes {
				_, want := scores(t, alone, job.TaskGroups[1], node)
				_, got := scores(t, after, job.TaskGroups[1], node)
				must.InDelta(t, want, got, 1e-9, must.Sprintf("in %s, after another group", node.Datacenter))
				must.InDelta(t, want, check.On(node).Score, 1e-9, must.Sprintf("in %s, simulated", node.Datacenter))
			}
		})
	}
}

// TestStack_LimitOfTheNextGroup: a group without preferences is scored on log2(128) = 7 nodes,
// also after one with a spread, which looks at 100.
func TestStack_LimitOfTheNextGroup(t *testing.T) {
	ci.Parallel(t)

	c := newScoreCluster(t, 1, 128, nil)
	job := scoreJob("web", 1, 100, 100)
	second := job.TaskGroups[0].Copy()
	second.Name = "api"
	job.TaskGroups = append(job.TaskGroups, second)
	job.TaskGroups[0].Spreads = []*structs.Spread{evenSpread("${node.datacenter}", 50)}
	stack, ctx := c.scoreStack(job)
	must.NotNil(t, stack.Select(job.TaskGroups[1], &SelectOptions{}))
	must.Eq(t, 7, ctx.Metrics().NodesEvaluated)
	must.NotNil(t, stack.Select(job.TaskGroups[0], &SelectOptions{}))
	must.Eq(t, 100, ctx.Metrics().NodesEvaluated)
	must.NotNil(t, stack.Select(job.TaskGroups[1], &SelectOptions{}))
	must.Eq(t, 7, ctx.Metrics().NodesEvaluated)
}

// TestSpread_JobAndGroupOneAttribute: the job spreads evenly over the datacenters, the group
// asks for 80 % in dc0. Both count by their weight: with 1 and 100 the group gets about 8
// and 2, with 100 and 1 it is even.
func TestSpread_JobAndGroupOneAttribute(t *testing.T) {
	ci.Parallel(t)

	for _, tc := range []struct {
		job, group int8
		low, high  int // instances in dc0
	}{{1, 100, 7, 8}, {100, 1, 5, 6}} {
		c := newScoreCluster(t, 1, 60, datacenters(2))
		job := scoreJob("web", 10, 100, 100)
		job.Spreads = []*structs.Spread{evenSpread("${node.datacenter}", tc.job)}
		job.TaskGroups[0].Spreads = []*structs.Spread{
			targetSpread("${node.datacenter}", tc.group, map[string]uint8{"dc0": 80, "dc1": 20})}
		got := c.count(c.place(job), nodeDatacenter)
		must.Between(t, tc.low, got["dc0"], tc.high, must.Sprintf("weights %d and %d: %v", tc.job, tc.group, got))
	}

	// One instance, in dc0: 0 of the even spread for dc0, and (8-2)/8 of the targets
	c := newScoreCluster(t, 1, 2, datacenters(2))
	job := scoreJob("web", 10, 100, 100)
	job.Spreads = []*structs.Spread{evenSpread("${node.datacenter}", 25)}
	job.TaskGroups[0].Spreads = []*structs.Spread{
		targetSpread("${node.datacenter}", 75, map[string]uint8{"dc0": 80, "dc1": 20})}
	c.running(job, c.nodes[0])
	stack, _ := c.scoreStack(job)
	dc0, _ := scores(t, stack, job.TaskGroups[0], c.nodes[0])
	dc1, _ := scores(t, stack, job.TaskGroups[0], c.nodes[1])
	must.InDelta(t, 0.75*0.75, dc0["allocation-spread"], 1e-9)
	must.InDelta(t, 0.25+0.75*0.5, dc1["allocation-spread"], 1e-9) // 1 for the unused value, (2-1)/2
}

// TestSpread_EachNodeByItself: with random spreads, some twice over one attribute, with targets
// of 0 percent, and nodes without the attribute, the score of a node depends neither on the
// order of the nodes nor on which others are asked about. It is always a number.
func TestSpread_EachNodeByItself(t *testing.T) {
	ci.Parallel(t)

	const seed = 5
	random := rand.New(rand.NewSource(seed))
	attributes := map[string]string{"${node.datacenter}": "dc", "${meta.rack}": "r", "${node.unique.id}": "none"}
	names := slices.Sorted(maps.Keys(attributes))
	for round := range 300 {
		msg := must.Sprintf("seed %d, round %d", seed, round)
		c := newScoreCluster(t, 1+round, []int{1, 2, 9, 20}[random.Intn(4)], func(_ int, n *structs.Node) {
			n.Datacenter = fmt.Sprintf("dc%d", random.Intn(4))
			if random.Intn(4) > 0 {
				n.Meta["rack"] = fmt.Sprintf("r%d", random.Intn(4))
			}
		})
		spreads := func() []*structs.Spread {
			var out []*structs.Spread
			for range random.Intn(3) {
				spread := evenSpread(names[random.Intn(len(names))], []int8{1, 7, 50, 100}[random.Intn(4)])
				if random.Intn(2) == 0 {
					left := 100
					for i := range 1 + random.Intn(3) {
						percent := random.Intn(left+1) * min(1, random.Intn(3))
						left -= percent
						spread.SpreadTarget = append(spread.SpreadTarget, &structs.SpreadTarget{
							Value: fmt.Sprintf("%s%d", attributes[spread.Attribute], i), Percent: uint8(percent)})
					}
				}
				out = append(out, spread)
			}
			return out
		}
		job := scoreJob("web", 1+random.Intn(30), 50, 50)
		tg := job.TaskGroups[0]
		job.Spreads, tg.Spreads = spreads(), spreads()
		must.NoError(t, job.Validate(), msg)
		_, ctx := c.scoreStack(job)
		for i := range random.Intn(20) {
			a := affinityAlloc(job, c.nodes[random.Intn(len(c.nodes))], i, 50)
			a.ID = c.id()
			ctx.Plan().AppendAlloc(a, nil)
		}

		rank := func(nodes []*structs.Node) map[string]float64 {
			var options []*RankedNode
			for _, n := range nodes {
				options = append(options, &RankedNode{Node: n, Scores: []float64{0.5}})
			}
			spread := NewSpreadIterator(ctx, NewStaticRankIterator(ctx, options))
			spread.SetJob(job)
			spread.SetTaskGroup(tg)
			out := make(map[string]float64)
			for _, option := range collectRanked(NewScoreNormalizationIterator(ctx, spread)) {
				must.False(t, math.IsNaN(option.FinalScore) || math.IsInf(option.FinalScore, 0), msg)
				out[option.Node.ID] = option.FinalScore
			}
			return out
		}
		all := rank(c.nodes)
		must.MapLen(t, len(c.nodes), all, msg)
		shuffled := slices.Clone(c.nodes)
		random.Shuffle(len(shuffled), func(i, j int) { shuffled[i], shuffled[j] = shuffled[j], shuffled[i] })
		must.Eq(t, all, rank(shuffled), msg)
		for _, n := range c.nodes {
			must.Eq(t, all[n.ID], rank([]*structs.Node{n})[n.ID], msg)
		}
	}
}

// TestSpread_VersionWithout: a plan can place an earlier version of the job and then the
// current one. The current one has no spread, so its nodes get no score of one.
func TestSpread_VersionWithout(t *testing.T) {
	ci.Parallel(t)

	c := newScoreCluster(t, 1, 2, datacenters(2))
	before := scoreJob("web", 10, 100, 100)
	before.Spreads = []*structs.Spread{targetSpread("${node.datacenter}", 50, map[string]uint8{"dc0": 100})}
	current := before.Copy()
	current.Version, current.Spreads = before.Version+1, nil
	stack, _ := c.scoreStack(current)
	_, want := scores(t, stack, current.TaskGroups[0], c.nodes[1])
	stack.SetJob(before)
	stack.SetJob(current)
	parts, got := scores(t, stack, current.TaskGroups[0], c.nodes[1])
	must.Eq(t, want, got, must.Sprintf("%v", parts))
}

// TestGenericStack_AllNodesInTurn: 40 instances move together. Each looks at the next few
// nodes, so they come to 40 of the 100 free nodes, also with a migrate hint
// that all of these meet, and with a sticky disk whose node is refused.
func TestGenericStack_AllNodesInTurn(t *testing.T) {
	ci.Parallel(t)

	for _, tc := range []struct {
		name   string
		hint   bool
		sticky bool
	}{
		{"plain", false, false},
		{"migrate hint", true, false},
		{"sticky disk", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newScoreCluster(t, 1, 110, func(i int, n *structs.Node) {
				if i >= 10 {
					n.Meta["kind"] = "new"
				}
			})
			job := scoreJob("web", 40, 50, 50)
			job.TaskGroups[0].EphemeralDisk.Sticky = tc.sticky
			var nodes []*structs.Node
			for i := range 40 {
				nodes = append(nodes, c.nodes[i%10])
			}
			allocs := c.running(job, nodes...)
			if tc.hint {
				for _, a := range allocs {
					a = a.Copy()
					a.DesiredTransition = structs.DesiredTransition{
						Migrate: pointer.Of(true), MigrateDatacenter: pointer.Of("dc1")}
					c.store(a)
				}
				for _, n := range c.nodes[:10] {
					n = n.Copy()
					n.DrainStrategy, n.SchedulingEligibility = &structs.DrainStrategy{}, structs.NodeSchedulingIneligible
					c.upsertNode(n)
				}
			} else {
				job = job.Copy()
				job.Version++
				job.Constraints = []*structs.Constraint{{LTarget: "${meta.kind}", RTarget: "new", Operand: "="}}
				job.TaskGroups[0].Tasks[0].Env = map[string]string{"version": "2"}
			}
			got := c.count(c.place(job), nodeName)
			must.MapLen(t, 40, got, must.Sprintf("40 instances on %d nodes: %v", len(got), got))
		})
	}
}

// TestPreemptionScore_Table: 1 / (1 + e^(0.048 * (net - 50))), with net the highest
// priority plus the sum of the priorities divided by the highest.
func TestPreemptionScore_Table(t *testing.T) {
	ci.Parallel(t)

	for _, tc := range []struct {
		priorities []int
		net, want  float64
	}{
		{[]int{49}, 50, 0.5},                // 49 + 49/49
		{[]int{10}, 11, 0.866690},           // e^(-1.872) = 0.153816
		{[]int{10, 20, 20}, 22.5, 0.789181}, // 20 + 50/20; e^(-1.32) = 0.267135
		{[]int{80}, 81, 0.184222},           // e^(1.488) = 4.428233
		{[]int{90}, 91, 0.122604},           // e^(1.968) = 7.156350
	} {
		var victims []*structs.Allocation
		for _, p := range tc.priorities {
			victims = append(victims, &structs.Allocation{Job: &structs.Job{Priority: p}})
		}
		must.InDelta(t, tc.net, netPriority(victims), 1e-9)
		must.InDelta(t, tc.want, preemptionScore(tc.net), 1e-6)
	}
}

// TestPreemption_LowerPriorityNode: one node would lose a job of priority 10, the other
// one of 80. The nodes are full alike, but for 300 MHz of a third job. The lower priority goes.
func TestPreemption_LowerPriorityNode(t *testing.T) {
	ci.Parallel(t)

	c := newScoreCluster(t, 1, 2, nil)
	must.NoError(t, c.h.State.SchedulerSetConfig(c.h.NextIndex(), &structs.SchedulerConfiguration{
		PreemptionConfig: structs.PreemptionConfig{ServiceSchedulerEnabled: true}}))
	for _, other := range []struct {
		id                  string
		priority, cpu, node int
	}{{"batch", 10, 3500, 0}, {"shop", 80, 3500, 1}, {"agent", 95, 300, 1}} {
		job := scoreJob(other.id, 1, other.cpu, 1000)
		job.Priority = other.priority
		c.running(job, c.nodes[other.node])
	}
	job := scoreJob("web", 1, 2000, 1000)
	job.Priority = 90
	must.Len(t, 1, c.place(job))
	var victims []string
	for _, allocs := range c.h.Plans[0].NodePreemptions {
		for _, a := range allocs {
			victims = append(victims, a.JobID)
		}
	}
	must.Eq(t, []string{"batch"}, victims)
}

// TestDeviceAffinity_Table: the sum of the weights that match, divided by the sum of the absolute
// weights, over all requests. With several models each weighs by its instances.
func TestDeviceAffinity_Table(t *testing.T) {
	ci.Parallel(t)

	big := &structs.Affinity{LTarget: "${device.model}", RTarget: "big", Operand: "=", Weight: 60}
	small := &structs.Affinity{LTarget: "${device.model}", RTarget: "small", Operand: "=", Weight: -20}
	for _, tc := range []struct {
		name  string
		count uint64
		mixed bool
		with  []*structs.Affinity
		want  float64
	}{
		{"the model it likes", 1, false, []*structs.Affinity{big, small}, 0.75},             // 60/80
		{"only the other one has enough", 3, false, []*structs.Affinity{big, small}, -0.25}, // -20/80
		{"both models", 5, true, []*structs.Affinity{big, small}, 0.15},                     // (2*60 - 3*20)/5 = 12; 12/80
		{"matches nothing", 3, false, []*structs.Affinity{big}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			node := scoreDeviceNode()
			_, ctx := testContext(t)
			iter := NewBinPackIterator(ctx, NewStaticRankIterator(ctx, []*RankedNode{{Node: node}}), false, 0)
			job := scoreJob("web", 1, 100, 100)
			job.TaskGroups[0].Tasks[0].Resources.Devices = []*structs.RequestedDevice{
				{Name: "gpu", Count: tc.count, MixedModels: tc.mixed, Affinities: tc.with}}
			iter.SetJob(job)
			iter.SetTaskGroup(job.TaskGroups[0])
			option := iter.Next()
			must.NotNil(t, option)
			must.Len(t, 2, option.Scores)
			must.InDelta(t, tc.want, option.Scores[1], 1e-9)
		})
	}
}

// scoreDeviceNode has 2 instances of the model "big" and 3 of "small".
func scoreDeviceNode() *structs.Node {
	node := mock.Node()
	for name, ids := range map[string][]string{"big": {"b0", "b1"}, "small": {"s0", "s1", "s2"}} {
		device := &structs.NodeDeviceResource{Vendor: "acme", Type: "gpu", Name: name}
		for _, id := range ids {
			device.Instances = append(device.Instances, &structs.NodeDevice{ID: id, Healthy: true})
		}
		node.NodeResources.Devices = append(node.NodeResources.Devices, device)
	}
	return node
}

// TestDeviceAllocator_ChoiceIsFixed: a constraint on the IDs that leaves fewer instances than asked refuses the
// request, and of two models that are as good always the same one is taken.
func TestDeviceAllocator_ChoiceIsFixed(t *testing.T) {
	ci.Parallel(t)

	_, ctx := testContext(t)
	ids := &structs.Constraint{LTarget: "${device.ids}", Operand: structs.ConstraintSetContainsAny, RTarget: "s0,b0"}
	for range 100 {
		devices := newDeviceAllocator(ctx, scoreDeviceNode())
		_, _, err := devices.AssignDevice(&structs.RequestedDevice{Name: "gpu", Count: 2, Constraints: []*structs.Constraint{ids}})
		must.Error(t, err)
		offer, _, err := devices.AssignDevice(&structs.RequestedDevice{Name: "gpu", Count: 2})
		must.NoError(t, err)
		must.Eq(t, "big", offer.Name)
		must.Eq(t, []string{"b0", "b1"}, offer.DeviceIDs)
	}
}

// TestLimitIterator_Properties: with any scores, the limit cuts the choice and never the last
// feasible node: it gives as many options as the limit allows, and each once.
func TestLimitIterator_Properties(t *testing.T) {
	ci.Parallel(t)

	const seed = 3
	random := rand.New(rand.NewSource(seed))
	_, ctx := testContext(t)
	for range 2000 {
		count, limit := random.Intn(12), 1+random.Intn(12)
		var options []*RankedNode
		for i := range count {
			options = append(options, &RankedNode{Node: &structs.Node{ID: fmt.Sprint(i)}, FinalScore: float64(random.Intn(5) - 2)})
		}
		iter := NewLimitIterator(ctx, NewStaticRankIterator(ctx, options), limit, skipScoreThreshold, maxSkip)
		seen := make(map[string]int)
		for option := iter.Next(); option != nil; option = iter.Next() {
			seen[option.Node.ID]++
			must.Eq(t, 1, seen[option.Node.ID], must.Sprintf("seed %d: %v, limit %d", seed, options, limit))
		}
		must.MapLen(t, min(count, limit), seen, must.Sprintf("seed %d: %v, limit %d", seed, options, limit))
	}
}

// TestServiceSched_SameChoice: the same state and evaluation give the same nodes and scores each time.
func TestServiceSched_SameChoice(t *testing.T) {
	ci.Parallel(t)

	place := func() map[string]string {
		c := newScoreCluster(t, 4, 30, func(i int, n *structs.Node) {
			datacenters(3)(i, n)
			n.Meta["rack"] = fmt.Sprintf("r%d", i%5)
		})
		job := scoreJob("web", 9, 300, 300)
		job.Spreads = []*structs.Spread{evenSpread("${meta.rack}", 50),
			targetSpread("${node.datacenter}", 50, map[string]uint8{"dc0": 50, "dc1": 0})}
		job.Affinities = []*structs.Affinity{{LTarget: "${node.datacenter}", RTarget: "dc1", Operand: "=", Weight: 20}}
		job.TaskGroups[0].Separate = []*structs.AllocAffinity{{
			Selector: map[string]string{"app": "web"}, Scope: "${node.datacenter}", Weight: 50}}
		out := make(map[string]string)
		for _, a := range c.place(job) {
			meta := a.Metrics.MaxNormScore()
			out[a.Name] = fmt.Sprintf("%s %.12f %v", a.NodeName, meta.NormScore, meta.Scores)
		}
		return out
	}
	want := place()
	must.MapLen(t, 9, want)
	for range 100 {
		must.Eq(t, want, place())
	}
}

// TestCounts_Recount compares the counts of a spread and the score of the preferred rules
// between allocations with a recount of what runs after the plan: stops, failed
// ones, replacements, updates in place, preemptions, placements.
func TestCounts_Recount(t *testing.T) {
	ci.Parallel(t)

	for seed := range int64(150) {
		random := rand.New(rand.NewSource(seed))
		c := newScoreCluster(t, int(seed)+10, 6, datacenters(3))
		job, other := scoreJob("web", 10, 10, 10), scoreJob("other", 10, 10, 10)
		job.TaskGroups[0].Colocate = []*structs.AllocAffinity{
			{Selector: map[string]string{"app": "other"}, Scope: "${node.datacenter}", Weight: 30}}
		job.TaskGroups[0].Separate = []*structs.AllocAffinity{
			{Selector: map[string]string{"app": "web"}, Scope: "${node.unique.id}", Weight: 70}}
		job.Spreads = []*structs.Spread{evenSpread("${node.datacenter}", 50)}

		anyNode := func() *structs.Node { return c.nodes[random.Intn(len(c.nodes))] }
		stored := make(map[*structs.Job][]*structs.Allocation)
		live := make(map[string]*structs.Allocation)
		for _, j := range []*structs.Job{job, other} {
			var nodes []*structs.Node
			for range random.Intn(8) {
				nodes = append(nodes, anyNode())
			}
			stored[j] = c.running(j, nodes...)
			for i, a := range stored[j] {
				if random.Intn(4) == 0 {
					stored[j][i] = c.fail(a, time.Minute)
					continue
				}
				live[a.ID] = a
			}
		}

		stack, ctx := c.scoreStack(job)
		tg := job.TaskGroups[0]
		must.NotNil(t, stack.Select(tg, &SelectOptions{}))
		for range 6 {
			switch own := stored[job]; random.Intn(4) {
			case 0: // a stop, also of a failed one, with or without a replacement
				if len(own) > 0 {
					a := own[random.Intn(len(own))]
					ctx.Plan().AppendStoppedAlloc(a, "", "", "")
					delete(live, a.ID)
					stored[job] = slices.DeleteFunc(own, func(b *structs.Allocation) bool { return a == b })
				}
			case 1: // an update in place
				if len(own) > 0 {
					a := own[random.Intn(len(own))]
					if live[a.ID] != nil {
						ctx.Plan().AppendAlloc(a.Copy(), nil)
						stored[job] = slices.DeleteFunc(own, func(b *structs.Allocation) bool { return a == b })
					}
				}
			case 2: // a preemption
				if others := stored[other]; len(others) > 0 {
					a := others[random.Intn(len(others))]
					if live[a.ID] != nil {
						ctx.Plan().AppendPreemptedAlloc(a, c.id())
						delete(live, a.ID)
					}
				}
			case 3: // a placement
				a := affinityAlloc(job, anyNode(), 20, 10)
				a.ID, a.ClientStatus = c.id(), structs.AllocClientStatusPending
				ctx.Plan().AppendAlloc(a, nil)
				live[a.ID] = a
			}

			datacenter := func(a *structs.Allocation) string {
				i := slices.IndexFunc(c.nodes, func(n *structs.Node) bool { return n.ID == a.NodeID })
				return c.nodes[i].Datacenter
			}
			node := anyNode()
			stack.Select(tg, &SelectOptions{Nodes: []*structs.Node{node}})
			want := map[string]uint64{}
			colocate, separate := 0.0, 0.0
			for _, a := range live {
				if a.JobID == "web" {
					want[datacenter(a)]++
					if a.NodeID == node.ID {
						separate = 70
					}
				} else if datacenter(a) == node.Datacenter {
					colocate = 30
				}
			}
			got := maps.Clone(stack.spread.groupPropertySets["web"][0].combinedUse().byValue)
			maps.DeleteFunc(got, func(_ string, n uint64) bool { return n == 0 })
			must.Eq(t, want, got, must.Sprintf("seed %d", seed))
			must.InDelta(t, (colocate-separate)/100, stack.allocAffinityTracker.score(node), 1e-9, must.Sprintf("seed %d", seed))
		}
	}
}

// TestNormalizedScore_Random: over preferences and penalties of very different sizes, a penalty
// lowers the final score, a larger one lowers it more, and a better preference raises it.
func TestNormalizedScore_Random(t *testing.T) {
	ci.Parallel(t)

	const seed = 77
	random := rand.New(rand.NewSource(seed))
	for range 200_000 {
		scale := math.Pow(10, float64(random.Intn(8)-5))
		preferences := make([]float64, random.Intn(7))
		for i := range preferences {
			switch random.Intn(5) {
			case 0:
			case 1:
				preferences[i] = float64(random.Intn(3) - 1)
			default:
				preferences[i] = scale * (2*random.Float64() - 1)
			}
		}
		penalty := -math.Pow(10, 4*random.Float64()-3)
		msg := must.Sprintf("seed %d: %v, penalty %v", seed, preferences, penalty)
		score := normalizedScore(preferences, penalty)
		must.Less(t, normalizedScore(preferences, 0), score, msg)
		must.Less(t, score, normalizedScore(preferences, 1.5*penalty), msg)
		if n := len(preferences); n > 0 {
			preferences[random.Intn(n)] += 0.01 * scale
			must.Greater(t, score, normalizedScore(preferences, penalty), msg)
		}
	}
}

// TestScores_ShownAreThoseThatDecide: the final score can be calculated from the scores that are
// shown: the anti-affinity and the reschedule penalty are the penalties, all others the
// preferences.
func TestScores_ShownAreThoseThatDecide(t *testing.T) {
	ci.Parallel(t)

	c := newScoreCluster(t, 1, 30, datacenters(3))
	job := scoreJob("web", 9, 300, 300)
	job.Spreads = []*structs.Spread{targetSpread("${node.datacenter}", 50, map[string]uint8{"dc0": 50, "dc1": 50})}
	job.Affinities = []*structs.Affinity{{LTarget: "${node.datacenter}", RTarget: "dc2", Operand: "=", Weight: 20}}
	c.running(job, c.nodes[:3]...)
	for _, a := range c.place(job) {
		must.Positive(t, len(a.Metrics.ScoreMetaData))
		for _, meta := range a.Metrics.ScoreMetaData {
			var preferences []float64
			penalty := 0.0
			for scorer, score := range meta.Scores {
				must.False(t, math.IsNaN(score) || math.IsInf(score, 0))
				if scorer == "job-anti-affinity" || scorer == "node-reschedule-penalty" {
					penalty += score
				} else {
					preferences = append(preferences, score)
				}
			}
			must.Len(t, 3, preferences) // binpack, node-affinity and allocation-spread
			must.InDelta(t, normalizedScore(preferences, penalty), meta.NormScore, 1e-9, must.Sprintf("%v", meta))
		}
	}
}

// BenchmarkServiceSched_Spread places a group. With a spread as many nodes are looked at as
// the group has instances, and each is compared with the counts of all values in use.
func BenchmarkServiceSched_Spread(b *testing.B) {
	for _, attribute := range []string{"", "${node.datacenter}", "${node.unique.id}"} {
		for _, size := range []struct{ nodes, count int }{{1000, 100}, {1000, 200}, {1000, 400}, {1000, 800}, {5000, 100}} {
			b.Run(fmt.Sprintf("attribute=%s/nodes=%d/count=%d", attribute, size.nodes, size.count), func(b *testing.B) {
				h := NewHarness(b)
				for i := range size.nodes {
					node := mock.Node()
					datacenters(3)(i, node)
					must.NoError(b, h.State.UpsertNode(structs.MsgTypeTestSetup, h.NextIndex(), node))
				}
				job := scoreJob("web", size.count, 100, 100)
				if attribute != "" {
					job.Spreads = []*structs.Spread{evenSpread(attribute, 50)}
				}
				must.NoError(b, h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, job))
				eval := &structs.Evaluation{ID: "00000000-0000-4000-8000-000000000001", Namespace: job.Namespace,
					JobID: job.ID, TriggeredBy: structs.EvalTriggerJobRegister, Status: structs.EvalStatusPending}
				for b.Loop() {
					stack := NewGenericStack(false, NewEvalContext(nil, h.State, eval.MakePlan(job), testlog.HCLogger(b)))
					nodes, _, _, err := readyNodesInDCsAndPool(h.State, job.Datacenters, job.NodePool)
					must.NoError(b, err)
					stack.SetNodes(nodes)
					stack.SetJob(job)
					for i := range size.count {
						option := stack.Select(job.TaskGroups[0], &SelectOptions{})
						a := affinityAlloc(job, option.Node, i, 100)
						stack.ctx.Plan().AppendAlloc(a, nil)
					}
				}
			})
		}
	}
}
