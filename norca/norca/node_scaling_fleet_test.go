// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	log "github.com/hashicorp/go-hclog"
	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/autoscaler"
	"github.com/bacanoo-io/norca/norca/norca/drainplan"
	"github.com/bacanoo-io/norca/norca/norca/metricsstore"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/scheduler/simtest"
	"github.com/bacanoo-io/norca/norca/scheduler/simtest/check"
)

// A fleet is node scaling as a whole on the simulation of the schedulers: the
// real blocked evaluations, the real demand, the real autoscaler with its loop,
// and the real schedulers on the nodes that it asks for. Only the operator of the
// node groups is written here, after its documentation: it makes the machines
// that are missing, which join some time later, and drains and deletes the ones
// that are too many, the one with the fewest allocations first, among those that the
// autoscaler lets go. It does not look itself whether the work of a node that goes finds
// another place.
//
// The time runs in ticks of 30 seconds. The autoscaler looks at the start of a tick,
// the operator, the clients and the schedulers work in the middle of it.

const (
	fleetStart simtest.Kind = "fleet-start"
	fleetTick  simtest.Kind = "fleet-tick"
	fleetSet   simtest.Kind = "fleet-set"
	fleetEnd   simtest.Kind = "fleet-end"
	fleetHook  simtest.Kind = "fleet-hook"

	fleetInterval = 30 * time.Second
)

// unverifiableMark ends the text of waiting work that no node is added for as
// documented: that a new node passes its checks cannot be shown.
const unverifiableMark = " (unverifiable)"

// tookTurnsMark ends the text of waiting work whose groups were all given up as documented
// after 5 rounds of nodes that other work took.
const tookTurnsMark = " (other work took the nodes of 5 rounds)"

// givenUp returns the work that waits though a new node would take it and nothing
// documented is in the way.
func (f *fleet) givenUp() []string {
	return slices.DeleteFunc(slices.Clone(f.waiting), func(what string) bool {
		return strings.HasSuffix(what, unverifiableMark) || strings.HasSuffix(what, tookTurnsMark)
	})
}

// hadItsRounds reports whether the group was given up for the work after 5 rounds in
// which other work took the nodes that joined: the status says so, and none is empty.
func (f *fleet) hadItsRounds(group string, job *structs.Job, taskGroup string) bool {
	if slices.ContainsFunc(f.empty, func(node string) bool { return slices.Contains(f.nodes[group], node) }) {
		return false
	}
	obj, err := f.object(group)
	if err != nil {
		return false
	}
	records, _ := obj.Status["raisedFor"].([]any)
	return slices.ContainsFunc(records, func(raw any) bool {
		rec, _ := raw.(map[string]any)
		vain, _ := rec["vain"].(float64) // the rounds before the last one
		return rec["namespace"] == job.Namespace && rec["job"] == job.ID && rec["group"] == taskGroup && rec["stuck"] == true && vain >= 4
	})
}

// fleetGroup is a node group.
type fleetGroup struct {
	name string
	// node is what a node of the group is; it gets a name and the group.
	node simtest.NodeSpec
	// start is how many nodes it has at first.
	start, min, max int
	// spec has further fields of the spec of the object.
	spec map[string]any
	// join is how many ticks a machine takes to join, 3 when it is 0.
	join int
	// noCapacity says that the provider makes no machine for it.
	noCapacity bool
	// silent says that the operator does not get to the group.
	silent bool
	// noDisk says that the provider does not report the disk of a machine.
	noDisk bool
	// broken says that the driver of the jobs is unhealthy on every node.
	broken bool
	// oldOperator says that the operator does not know status.scaleDownNodes, and
	// does not ask the servers whether the work of a node has another place.
	oldOperator bool
	// operator takes the place of the one written here, nil for this one. norca-lab runs
	// the operator of norca-platform with it (cases/nodescaler/real-operator).
	operator fleetOperator
	// failWrite says whether the next write of the scale or the status fails, nil for
	// never.
	failWrite func() bool
	// keepsIndex says that the events and the status that the autoscaler writes for the
	// group take no new index of the state.
	keepsIndex bool
}

// fleetOperator makes the nodes of a group: begin the first ones, operate those that the
// scale asks for at each tick.
type fleetOperator interface {
	begin(f *fleet, g *fleetGroup) error
	operate(f *fleet, g *fleetGroup) error
}

// fleet is the state of the operator, and what the run found.
type fleet struct {
	groups  []*fleetGroup
	scaling *autoscaler.NodeScalingConfig

	// mu is held by what the autoscaler calls, and by the events of the run.
	mu      sync.Mutex
	sim     *simtest.Sim
	scaler  *autoscaler.Autoscaler
	began   time.Time
	ticks   int
	made    int
	nodes   map[string][]string  // the names of the nodes by group
	joining map[string][]int     // the ticks at which machines join
	leaving map[string]string    // the node that goes, by group
	vetoed  map[string]time.Time // until when no node of a group may go
	gauges  []gaugePoint

	// history is spec.replicas of a group after each tick.
	history map[string][]int64
	// limits are the ticks at which a scale was out of its limits.
	limits []string
	// reasons are the reasons of the events that say why work is not helped.
	reasons []string
	// unverifiable is the work, by job and group, of which an event said that a
	// check cannot be shown to pass on a node that does not exist yet.
	unverifiable map[string]bool
	// decisions are the reasons of the changes of a scale.
	decisions []string
	// waiting is the work that has no place at the end though a new node of a
	// group below its maximum would take it, and unhelped the rest without one.
	waiting, unhelped []string
	// empty are the nodes with no allocation of a service or batch job.
	empty []string
	// sizes are the allocations whose size in the demand is not the one that the
	// scheduler counts, and sized is how many were compared.
	sizes []string
	sized int

	// unheard are the IDs of the nodes that the leader has not heard of. They change only while
	// there is none.
	unheard map[string]bool
}

func (f *fleet) unheardNodes() func(nodeID string) bool {
	return f.isUnheard
}

func (f *fleet) isUnheard(nodeID string) bool { return f.unheard[nodeID] }

// fleetApplier stops the autoscaler when the run ends, however it ends.
type fleetApplier struct {
	simtest.Applier
	f *fleet
}

func (a fleetApplier) Close() {
	a.f.stop()
	a.Applier.Close()
}

func (f *fleet) stop() {
	if f.scaler != nil {
		f.scaler.Stop()
		f.scaler = nil
	}
}

// runFleet registers the jobs on the nodes of the groups, and lets the ticks pass.
// The events after come after them.
func runFleet(t *testing.T, seed uint64, scaling *autoscaler.NodeScalingConfig, groups []*fleetGroup,
	jobs []simtest.JobSpec, ticks int, after ...simtest.Event) *fleet {

	t.Helper()
	f := &fleet{groups: groups, scaling: scaling, nodes: map[string][]string{}, joining: map[string][]int{},
		leaving: map[string]string{}, vetoed: map[string]time.Time{}, history: map[string][]int64{}, unverifiable: map[string]bool{}}
	cfg := simtest.Config{Known: simtest.OpenFindings(), Handlers: map[simtest.Kind]simtest.Handler{
		fleetStart: f.start,
		fleetTick:  f.tick,
		fleetSet:   f.set,
		fleetEnd:   f.end,
		fleetHook:  func(s *simtest.Sim, e simtest.Event) error { return fleetHooks[e.Name](f, s) },
	}}
	s := simtest.Scenario{Seed: seed}
	s.Events = append(s.Events, simtest.Event{Kind: fleetStart})
	for i := range jobs {
		s.Events = append(s.Events, simtest.Event{Kind: simtest.JobRegister, Job: &jobs[i]})
	}
	s.Events = append(s.Events, fleetTicks(ticks)...)
	s.Events = append(s.Events, after...)
	s.Events = append(s.Events, simtest.Event{Kind: fleetEnd})

	r := simtest.NewRunner(t, cfg, func() simtest.Applier { return fleetApplier{newSimApplier(), f} })
	for _, v := range r.Run(s).Violations {
		t.Errorf("seed %d: %s", seed, v)
	}
	must.SliceEmpty(t, f.limits, must.Sprintf("seed %d", seed))
	must.SliceEmpty(t, f.sizes, must.Sprintf("seed %d", seed))
	return f
}

// fleetHooks are what a fleetHook event does, by its name. A test sets them.
var fleetHooks map[string]func(*fleet, *simtest.Sim) error

// newLeader stops the autoscaler and starts another one, that knows only the state, for
// the next look.
func newLeader(f *fleet, _ *simtest.Sim) error {
	f.stop()
	time.Sleep(time.Until(f.began.Add(time.Duration(f.ticks) * fleetInterval)))
	f.startScaler()
	return nil
}

func fleetTicks(n int) []simtest.Event {
	var out []simtest.Event
	for range n {
		out = append(out, simtest.Event{Kind: fleetTick}, simtest.Event{Kind: simtest.Clients, Share: 100})
	}
	return out
}

// setMax changes the maximum of a group.
func setMax(group string, n int) simtest.Event {
	return simtest.Event{Kind: fleetSet, Name: group, Count: n}
}

func (f *fleet) start(s *simtest.Sim, _ simtest.Event) error {
	f.sim, f.began = s, time.Now()
	for _, kind := range builtinNodeScalingKinds() {
		if err := s.State.UpsertObjectKind(structs.MsgTypeTestSetup, s.Next(), kind); err != nil {
			return err
		}
	}
	for _, g := range f.groups {
		spec := map[string]any{
			"pool": g.node.Pool, "datacenter": g.node.DC, "node_class": g.node.Class, "provider": "lab",
			"enforce": true, "engine": "builtin", "enabled": true,
			"replicas": float64(g.start), "min": float64(g.min), "max": float64(g.max),
		}
		maps.Copy(spec, g.spec)
		obj := &structs.CustomObject{
			ID: simtest.ID("group", g.name), Group: structs.NodeScalingGroup, Kind: structs.NodeGroupKind, Name: g.name,
			Generation: 1, Spec: spec, Status: map[string]any{},
		}
		if err := s.State.UpsertCustomObject(structs.MsgTypeTestSetup, s.Next(), obj, 0); err != nil {
			return err
		}
		if g.operator != nil {
			if err := g.operator.begin(f, g); err != nil {
				return err
			}
			continue
		}
		for range g.start {
			if err := f.add(g); err != nil {
				return err
			}
		}
		if err := f.report(g); err != nil {
			return err
		}
	}
	return nil
}

func (f *fleet) startScaler() {
	cfg := autoscaler.DefaultConfig()
	cfg.Enabled, cfg.NodeScaling = true, f.scaling
	f.scaler = autoscaler.New(log.NewNullLogger(), cfg, &autoscaler.Deps{
		State:        func() *state.StateStore { return f.sim.State },
		ObjectScaler: fleetScaler{f},
		PublishEvent: func(typ string, ev *structs.ScalingDecisionEvent) {
			f.mu.Lock()
			defer f.mu.Unlock()
			if typ == structs.TypeScalingDecision {
				f.decisions = append(f.decisions, fmt.Sprintf("tick %d: %s", f.ticks, ev.Reason))
			} else {
				f.reasons = append(f.reasons, typ+": "+ev.Reason)
				if typ == structs.TypeScalingNodeUnverifiable {
					f.unverifiable[ev.JobID+"/"+ev.Group] = true
				}
			}
		},
		BlockedDemand: func() map[[2]string][]autoscaler.Unplaced {
			snap, err := f.sim.State.Snapshot()
			if err != nil {
				return nil
			}
			out := map[[2]string][]autoscaler.Unplaced{}
			for k, d := range collectBlocked(snap, blockedEvals(snap)) {
				out[k] = d.unplaced
			}
			return out
		},
		GaugeHistory: f.gauge,
		GaugePoints:  f.gaugePoints,
		UnheardNodes: f.unheardNodes,
	})
	f.scaler.SetLeader(true)
}

// blockedEvals returns the evaluations that BlockedEvals.Evals returns.
func blockedEvals(snap *state.StateSnapshot) []*structs.Evaluation {
	iter, err := snap.Evals(nil, state.SortDefault)
	if err != nil {
		return nil
	}
	var out []*structs.Evaluation
	for raw := iter.Next(); raw != nil; raw = iter.Next() {
		e := raw.(*structs.Evaluation)
		if e.Status == structs.EvalStatusBlocked && e.Type != structs.JobTypeSystem && e.Type != structs.JobTypeSysBatch {
			out = append(out, e)
		}
	}
	return out
}

// gaugePoint are the gauges of one sample.
type gaugePoint struct {
	at     time.Time
	values map[string]float64
}

func gaugeKey(metric string, labels map[string]string) string {
	return metric + "|" + labels["group"] + "|" + labels["dc"] + "|" + labels["pool"] + "|" + labels["class"]
}

// sample keeps the gauges of now. The metrics store has a point each 30 seconds, and
// the autoscaler reads the mean of the last two minutes.
func (f *fleet) sample() error {
	snap, err := f.sim.State.Snapshot()
	if err != nil {
		return err
	}
	cluster, groups, err := (&Server{}).sampleCapacity(snap, &metricsstore.LiveUsage{})
	if err != nil {
		return err
	}
	point := map[string]float64{}
	share := func(part, whole float64) float64 {
		if whole <= 0 {
			return 0
		}
		return part / whole * 100
	}
	for key, c := range cluster {
		labels := map[string]string{"dc": key[0], "pool": key[1], "class": key[2]}
		point[gaugeKey(metricsstore.MetricClusterNodesReady, labels)] = float64(c.ready)
		point[gaugeKey(metricsstore.MetricClusterCPUAllocated, labels)] = share(c.allocCPU, c.cpu)
		point[gaugeKey(metricsstore.MetricClusterMemoryAllocated, labels)] = share(c.allocMemory, c.memory)
	}
	for name, c := range groups {
		labels := map[string]string{"group": name}
		point[gaugeKey(metricsstore.MetricNodeGroupNodesReady, labels)] = float64(c.ready)
		point[gaugeKey(metricsstore.MetricNodeGroupCPUAllocated, labels)] = share(c.allocCPU, c.cpu)
		point[gaugeKey(metricsstore.MetricNodeGroupMemoryAllocated, labels)] = share(c.allocMemory, c.memory)
	}
	for _, g := range emptyGroupGauges(snap, cluster) {
		point[gaugeKey(g.Metric, g.Labels)] = g.Value
	}
	f.gauges = append(f.gauges, gaugePoint{time.Now(), point})
	if len(f.gauges) > 4 {
		f.gauges = f.gauges[1:]
	}
	return nil
}

func (f *fleet) gauge(metric string, labels map[string]string, from, to time.Time) (float64, float64, int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var sum, most float64
	n := 0
	for _, point := range f.gauges {
		if !point.at.After(from) || point.at.After(to) {
			continue
		}
		if v, ok := point.values[gaugeKey(metric, labels)]; ok {
			sum, most, n = sum+v, max(most, v), n+1
		}
	}
	if n == 0 {
		return 0, 0, 0, nil
	}
	return sum / float64(n), most, n, nil
}

func (f *fleet) gaugePoints(metric string, labels map[string]string, from, to time.Time) (map[int64]float64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[int64]float64{}
	for _, point := range f.gauges {
		if v, ok := point.values[gaugeKey(metric, labels)]; ok && point.at.After(from) && !point.at.After(to) {
			out[point.at.Unix()] = v
		}
	}
	return out, nil
}

// add lets a machine of the group join.
func (f *fleet) add(g *fleetGroup) error {
	f.made++
	spec := g.node
	spec.Name = fmt.Sprintf("%s-%d", g.name, f.made)
	now := time.Now().UTC()
	spec.Meta = map[string]string{structs.NodeMetaNodeGroup: g.name,
		structs.NodeMetaInstance: spec.Name, structs.NodeMetaRequest: fmt.Sprint("request-", f.made),
		structs.NodeMetaCreatedAt: now.Format(time.RFC3339), structs.NodeMetaCertExpires: now.Add(30 * 24 * time.Hour).Format(time.RFC3339)}
	maps.Copy(spec.Meta, g.node.Meta)
	// Equal machines measure about the same
	mhz := 2000 + f.made%5
	spec.Attr = map[string]string{"cpu.frequency": fmt.Sprint(mhz), "cpu.totalcompute": fmt.Sprint(mhz * max(spec.Cores, 1)),
		"memory.totalbytes": fmt.Sprint(spec.MemoryMB<<20 + f.made%7)}
	maps.Copy(spec.Attr, g.node.Attr)
	n := spec.Build()
	n.StatusUpdatedAt = time.Now().Unix()
	if g.broken {
		for _, driver := range n.Drivers {
			driver.Healthy = false
		}
	}
	if err := f.sim.State.UpsertNode(structs.NodeRegisterRequestType, f.sim.Next(), n); err != nil {
		return err
	}
	f.nodes[g.name] = append(f.nodes[g.name], spec.Name)
	f.sim.NodeEvals(n)
	return nil
}

func (f *fleet) object(name string) (*structs.CustomObject, error) {
	obj, err := f.sim.State.CustomObjectByName(nil, structs.NodeScalingGroup, structs.NodeGroupKind, "", name)
	if err == nil && obj == nil {
		err = fmt.Errorf("no node group %s", name)
	}
	return obj, err
}

// chooseNode returns the name of the node that the operator takes, "" when none may go.
func (f *fleet) chooseNode(g *fleetGroup, want int, busy map[string]int) (string, error) {
	obj, err := f.object(g.name)
	if err != nil {
		return "", err
	}
	status := obj.Status
	if g.oldOperator {
		status = nil
	}
	snap, err := f.sim.State.Snapshot()
	if err != nil {
		return "", err
	}
	servers := drainplan.New(log.NewNullLogger(), snap)
	var nodes []leavingNode
	names := map[string]string{}
	for _, name := range f.nodes[g.name] {
		n := f.sim.Node(name)
		if n == nil {
			continue
		}
		names[n.ID] = name
		mayGo := n.Status == structs.NodeStatusReady && n.Meta["norca.scale.protect"] != "true"
		if mayGo && !g.oldOperator {
			// The operator asks the servers (Node.DrainPlan).
			allocs, err := servers.Allocs(n.ID)
			if err != nil {
				return "", err
			}
			stuck, _, err := servers.Check(n.ID, allocs, drainplan.Limits{Stuck: 1, Unheard: f.isUnheard})
			if err != nil {
				return "", err
			}
			mayGo = len(stuck) == 0
		}
		nodes = append(nodes, leavingNode{id: n.ID, allocs: busy[n.ID], created: n.CreateIndex, mayGo: mayGo})
	}
	return names[chosenNode(nodes, status, want, time.Now())], nil
}

// leavingNode is a node as the operator sees it when it takes one out. mayGo is false for
// a node that is down or protected, or whose work has no other place.
type leavingNode struct {
	id      string
	allocs  int
	created uint64
	mayGo   bool
}

// chosenNode is the rule by which the operator chooses the node that goes. The table
// testdata/scale_down_choice.json holds for it and for the operator (norca-platform,
// nodescaler/operator/testdata).
func chosenNode(nodes []leavingNode, status map[string]any, want int, now time.Time) string {
	nodes = slices.DeleteFunc(slices.Clone(nodes), func(n leavingNode) bool { return !n.mayGo })
	if list, ok := status["scaleDownNodes"].(map[string]any); ok {
		at, err := time.Parse(time.RFC3339, list["time"].(string))
		if err == nil && list["replicas"] == float64(want) && now.Sub(at) <= 10*time.Minute {
			listed := map[string]bool{}
			for _, raw := range list["nodes"].([]any) {
				listed[raw.(map[string]any)["id"].(string)] = true
			}
			nodes = slices.DeleteFunc(nodes, func(n leavingNode) bool { return !listed[n.id] })
		}
	}
	if len(nodes) == 0 {
		return ""
	}
	return slices.MinFunc(nodes, func(a, b leavingNode) int {
		return cmp.Or(cmp.Compare(a.allocs, b.allocs), cmp.Compare(a.created, b.created))
	}).id
}

func (f *fleet) scale(name string) int {
	obj, err := f.object(name)
	if err != nil {
		return 0
	}
	n, _ := obj.Spec["replicas"].(float64)
	return int(n)
}

// report writes the status of the group, as the operator does.
func (f *fleet) report(g *fleetGroup) error {
	old, err := f.object(g.name)
	if err != nil {
		return err
	}
	obj := old.Copy()
	if obj.Status == nil {
		obj.Status = map[string]any{}
	}
	ready := 0
	for _, name := range f.nodes[g.name] {
		if n := f.sim.Node(name); n != nil && n.Status == structs.NodeStatusReady {
			ready++
		}
	}
	obj.Status["replicas"] = float64(ready)
	// A machine that takes more than 5 minutes is slow, and no longer counts as joining.
	joining, nodes := 0, []any{}
	for _, at := range f.joining[g.name] {
		if isSlow := g.join > 10 && f.ticks-(at-g.join) > 10; isSlow {
			nodes = append(nodes, map[string]any{"slow": true})
		} else {
			joining++
		}
	}
	obj.Status["joining"], obj.Status["nodes"] = float64(joining), nodes
	obj.Status["observedGeneration"] = float64(obj.Generation)
	n := g.node
	allocatable := map[string]any{"cpu": float64(n.CPU - n.ReservedCPU), "memory": float64(n.MemoryMB - n.ReservedMemoryMB)}
	if !g.noDisk {
		allocatable["disk"] = float64(n.DiskMB - n.ReservedDiskMB)
	}
	obj.Status["allocatable"] = allocatable
	provisioned := map[string]any{"type": "Provisioned", "status": "True", "reason": "Requested"}
	if g.noCapacity {
		provisioned = map[string]any{"type": "Provisioned", "status": "False", "reason": "NoCapacity", "message": "no machine is left"}
	}
	blocked := map[string]any{"type": "ScaleDownBlocked", "status": "False", "reason": "None"}
	if until := f.vetoed[g.name]; time.Now().Before(until) {
		blocked = map[string]any{"type": "ScaleDownBlocked", "status": "True", "reason": "NoCandidate",
			"message": "no node of the group may go", "retryAfter": until.UTC().Format(time.RFC3339)}
	}
	// The conditions of the autoscaler stay.
	conditions, _ := obj.Status["conditions"].([]any)
	obj.Status["conditions"] = append(slices.DeleteFunc(conditions, func(raw any) bool {
		c, _ := raw.(map[string]any)
		return c["type"] == provisioned["type"] || c["type"] == blocked["type"]
	}), any(provisioned), any(blocked))
	if g.oldOperator {
		delete(obj.Status, "supports")
	} else {
		obj.Status["supports"] = []any{"scaleDownNodes"}
	}
	return f.sim.State.UpsertCustomObject(structs.MsgTypeTestSetup, f.sim.Next(), obj, old.ModifyIndex)
}

func (f *fleet) tick(s *simtest.Sim, _ simtest.Event) error {
	if f.scaler == nil {
		if err := f.sample(); err != nil {
			return err
		}
		f.began = time.Now()
		f.startScaler()
	}
	// The events since the last tick are done: the autoscaler may see what they wrote.
	f.mu.Lock()
	f.mu.Unlock() //nolint:staticcheck // the pair orders the memory, it guards nothing
	time.Sleep(time.Until(f.began.Add(time.Duration(f.ticks)*fleetInterval + fleetInterval/2)))
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ticks++
	for _, g := range f.groups {
		if err := f.operate(g); err != nil {
			return err
		}
	}
	return f.sample()
}

func (f *fleet) writeFails(name string) bool {
	return slices.ContainsFunc(f.groups, func(g *fleetGroup) bool { return g.name == name && g.failWrite != nil && g.failWrite() })
}

func (f *fleet) operate(g *fleetGroup) error {
	want := f.scale(g.name)
	f.history[g.name] = append(f.history[g.name], int64(want))
	if want < g.min || want > g.max {
		f.limits = append(f.limits, fmt.Sprintf("tick %d: %s has a scale of %d, allowed are %d to %d", f.ticks, g.name, want, g.min, g.max))
	}
	if g.silent {
		return nil
	}
	if g.operator != nil {
		return g.operator.operate(f, g)
	}
	left := f.joining[g.name][:0]
	for _, at := range f.joining[g.name] {
		if at > f.ticks {
			left = append(left, at)
			continue
		}
		if err := f.add(g); err != nil {
			return err
		}
	}
	f.joining[g.name] = left
	if !g.noCapacity {
		for len(f.nodes[g.name])+len(f.joining[g.name]) < want {
			join := g.join
			if join == 0 {
				join = 3
			}
			f.joining[g.name] = append(f.joining[g.name], f.ticks+join)
		}
	}
	if err := f.remove(g, want); err != nil {
		return err
	}
	return f.report(g)
}

// remove takes a node that is too many out of service, and deletes it when it is
// empty.
func (f *fleet) remove(g *fleetGroup, want int) error {
	s := f.sim
	c := s.Cluster()
	busy := map[string]int{}
	for _, a := range c.Allocs {
		if check.Live(a) || !a.ClientTerminalStatus() {
			busy[a.NodeID]++
		}
	}
	if name := f.leaving[g.name]; name != "" {
		n := s.Node(name)
		// The scale was raised again: the node stays, and its drain ends.
		if len(f.nodes[g.name])+len(f.joining[g.name]) <= want {
			delete(f.leaving, g.name)
			if err := s.State.UpdateNodeDrain(structs.NodeUpdateDrainRequestType, s.Next(), n.ID, nil, true, time.Now().Unix(), nil, nil, ""); err != nil {
				return err
			}
			s.NodeEvals(s.Node(name))
			return nil
		}
		if busy[n.ID] > 0 {
			return nil
		}
		if err := s.State.DeleteNode(structs.NodeDeregisterRequestType, s.Next(), []string{n.ID}); err != nil {
			return err
		}
		f.nodes[g.name] = slices.DeleteFunc(f.nodes[g.name], func(other string) bool { return other == name })
		delete(f.leaving, g.name)
		return nil
	}
	if len(f.nodes[g.name])+len(f.joining[g.name]) <= want {
		return nil
	}
	if n := len(f.joining[g.name]); n > 0 {
		f.joining[g.name] = f.joining[g.name][:n-1]
		return nil
	}
	if time.Now().Before(f.vetoed[g.name]) {
		return nil
	}
	name, err := f.chooseNode(g, want, busy)
	if err != nil {
		return err
	}
	if name == "" {
		f.vetoed[g.name] = time.Now().Add(10 * time.Minute)
		return nil
	}
	f.leaving[g.name] = name
	n := s.Node(name)
	drain := &structs.DrainStrategy{DrainSpec: structs.DrainSpec{Deadline: -1}, StartedAt: time.Now()}
	if err := s.State.UpdateNodeDrain(structs.NodeUpdateDrainRequestType, s.Next(), n.ID, drain, false, time.Now().Unix(), nil, nil, ""); err != nil {
		return err
	}
	marks := map[string]*structs.DesiredTransition{}
	jobs := map[string]*structs.Job{}
	for _, a := range c.Allocs {
		if a.NodeID == n.ID && check.Live(a) {
			marks[a.ID] = &structs.DesiredTransition{Migrate: pointer.Of(true)}
			jobs[a.JobID] = a.Job
		}
	}
	if len(marks) == 0 {
		return nil
	}
	if err := s.State.UpdateAllocsDesiredTransitions(structs.AllocUpdateDesiredTransitionRequestType, s.Next(), marks, nil); err != nil {
		return err
	}
	for _, id := range slices.Sorted(maps.Keys(jobs)) {
		s.Enqueue(s.NewEval(jobs[id], structs.EvalTriggerNodeDrain))
	}
	return nil
}

// set changes the maximum of a group, as a person does.
func (f *fleet) set(s *simtest.Sim, e simtest.Event) error {
	old, err := f.object(e.Name)
	if err != nil {
		return err
	}
	obj := old.Copy()
	obj.Spec["max"] = float64(e.Count)
	obj.Generation++
	for _, g := range f.groups {
		if g.name == e.Name {
			g.max = e.Count
		}
	}
	return s.State.UpsertCustomObject(structs.MsgTypeTestSetup, s.Next(), obj, old.ModifyIndex)
}

// end stops the autoscaler, and says what has no place and which nodes have no work.
// Whether a node would take the work is asked of the checker, which shares no code
// with the scheduler.
func (f *fleet) end(s *simtest.Sim, _ simtest.Event) error {
	f.stop()
	f.mu.Lock()
	defer f.mu.Unlock()
	c := s.Cluster()
	busy := map[string]bool{}
	for _, a := range c.Allocs {
		if check.Live(a) && (a.Job.Type == structs.JobTypeService || a.Job.Type == structs.JobTypeBatch) {
			busy[a.NodeID] = true
		}
	}
	for _, g := range f.groups {
		for _, name := range f.nodes[g.name] {
			if n := s.Node(name); n != nil && !busy[n.ID] {
				f.empty = append(f.empty, name)
			}
		}
	}
	if err := f.compareSizes(c); err != nil {
		return err
	}
	for _, job := range c.Jobs {
		if job.Stop || job.Type != structs.JobTypeService && job.Type != structs.JobTypeBatch {
			continue
		}
		for _, tg := range job.TaskGroups {
			missing := tg.Count - len(c.LiveOf(job.Namespace, job.ID, tg.Name))
			if missing <= 0 {
				continue
			}
			what := fmt.Sprintf("%d of %s/%s", missing, job.ID, tg.Name)
			var takers []string
			for _, g := range f.groups {
				if g.spec["enforce"] != false && f.scale(g.name) < g.max && f.wouldTake(g, job, tg.Name) {
					takers = append(takers, g.name)
				}
			}
			if len(takers) > 0 {
				what += " though a node of " + strings.Join(takers, ", ") + " would take it"
				switch {
				case f.unverifiable[job.ID+"/"+tg.Name]:
					what += unverifiableMark
				case !slices.ContainsFunc(takers, func(g string) bool { return !f.hadItsRounds(g, job, tg.Name) }):
					what += tookTurnsMark
				}
				f.waiting = append(f.waiting, what)
			} else {
				f.unhelped = append(f.unhelped, what)
			}
		}
	}
	return nil
}

// compareSizes compares what the demand counts for an allocation of a group with what
// the allocations of the group take of a node: the sum over the phases of the tasks.
func (f *fleet) compareSizes(c *check.Cluster) error {
	snap, err := f.sim.State.Snapshot()
	if err != nil {
		return err
	}
	for _, a := range c.Allocs {
		n := c.Nodes[a.NodeID]
		if !check.Live(a) || n == nil {
			continue
		}
		demand := collectBlocked(snap, []*structs.Evaluation{{
			Namespace: a.Namespace, JobID: a.JobID,
			FailedTGAllocs: map[string]*structs.AllocMetric{a.TaskGroup: {NodesAvailable: map[string]int{n.Datacenter: 1}}},
		}})
		pool := a.Job.NodePool
		if pool == "" {
			pool = structs.NodePoolDefault
		}
		d := demand[[2]string{n.Datacenter, pool}]
		if d == nil || len(d.unplaced) != 1 {
			return fmt.Errorf("no demand for %s", a.Name)
		}
		u, r := d.unplaced[0], a.ComparableResources()
		core := float64(n.NodeResources.Cpu.CpuShares) / float64(n.NodeResources.Cpu.TotalCpuCores)
		want := []float64{float64(r.Flattened.Cpu.CpuShares), float64(len(r.Flattened.Cpu.ReservedCores)), float64(r.Flattened.Memory.MemoryMB), float64(r.Shared.DiskMB)}
		got := []float64{u.CPU + float64(u.Cores)*core, float64(u.Cores), u.Memory, u.Disk}
		f.sized++
		if !slices.Equal(want, got) {
			f.sizes = append(f.sizes, fmt.Sprintf("%s: MHz, cores, MB, disk are %v in the scheduler and %v in the demand", a.Name, want, got))
		}
	}
	return nil
}

// wouldTake reports whether a new node of the group would take an allocation.
func (f *fleet) wouldTake(g *fleetGroup, job *structs.Job, group string) bool {
	if job.NodePool == structs.NodePoolAll && g.spec["spill"] != true {
		return false
	}
	spec := g.node
	spec.Name = "new"
	n := spec.Build()
	c := f.sim.Cluster()
	c.Nodes[n.ID] = n
	return slices.Contains(c.Fits(job, group), "new")
}

// moves returns how often the scale of the group went up, and how often down.
func (f *fleet) moves(group string) (raises, lowers int) {
	h := f.history[group]
	for i := 1; i < len(h); i++ {
		switch {
		case h[i] > h[i-1]:
			raises++
		case h[i] < h[i-1]:
			lowers++
		}
	}
	return raises, lowers
}

// scales returns the scale of each group at the ticks at which it changed.
func (f *fleet) scales() string {
	var out []string
	for _, g := range f.groups {
		line, last := g.name+":", int64(-1)
		for i, n := range f.history[g.name] {
			if n != last {
				line, last = fmt.Sprintf("%s %d@%d", line, n, i+1), n
			}
		}
		out = append(out, line)
	}
	return strings.Join(out, ", ")
}

// fleetScaler writes the objects as the endpoints do.
type fleetScaler struct{ f *fleet }

func (w fleetScaler) ScaleObject(args *structs.CustomObjectScaleRequest) (*structs.CustomObjectScaleResponse, error) {
	s := w.f.sim
	w.f.mu.Lock()
	defer w.f.mu.Unlock()
	old, err := w.f.object(args.Name)
	if err != nil {
		return nil, err
	}
	if args.CAS != nil && *args.CAS != old.ModifyIndex {
		return nil, errors.New("cas: object was changed")
	}
	if w.f.writeFails(args.Name) {
		return nil, errors.New("scripted failure")
	}
	obj := old.Copy()
	previous := w.f.scale(args.Name)
	obj.Spec["replicas"] = float64(args.Replicas)
	obj.Generation++
	if err := s.State.UpsertCustomObject(structs.MsgTypeTestSetup, s.Next(), obj, old.ModifyIndex); err != nil {
		return nil, err
	}
	meta := map[string]string{
		structs.ObjectEventMetaCount:         strconv.FormatInt(args.Replicas, 10),
		structs.ObjectEventMetaPreviousCount: strconv.Itoa(previous),
	}
	maps.Copy(meta, args.Meta)
	return &structs.CustomObjectScaleResponse{}, w.events(args.Name, &structs.ObjectEvent{Reason: structs.ObjectScaleReason, Message: args.Message, Meta: meta})
}

// next returns the index for a write of an event or a status of the group.
func (w fleetScaler) next(name string) (uint64, error) {
	if slices.ContainsFunc(w.f.groups, func(g *fleetGroup) bool { return g.name == name && g.keepsIndex }) {
		return w.f.sim.State.LatestIndex()
	}
	return w.f.sim.Next(), nil
}

func (w fleetScaler) events(name string, events ...*structs.ObjectEvent) error {
	obj, err := w.f.object(name)
	if err != nil {
		return err
	}
	index, err := w.next(name)
	if err != nil {
		return err
	}
	return w.f.sim.State.AppendObjectEvents(structs.MsgTypeTestSetup, index, &structs.CustomObjectEventsStateRequest{
		Group: obj.Group, Kind: obj.Kind, Name: obj.Name, ObjectID: obj.ID, Events: events, Time: time.Now().UnixNano(),
	})
}

func (w fleetScaler) RecordObjectEvents(args *structs.CustomObjectEventsRequest) error {
	w.f.mu.Lock()
	defer w.f.mu.Unlock()
	return w.events(args.Name, args.Events...)
}

func (w fleetScaler) UpdateObjectStatus(args *structs.CustomObjectStatusRequest) error {
	w.f.mu.Lock()
	defer w.f.mu.Unlock()
	old, err := w.f.object(args.Name)
	if err != nil {
		return err
	}
	if args.CAS != nil && *args.CAS != old.ModifyIndex {
		return errors.New("cas: object was changed")
	}
	if w.f.writeFails(args.Name) {
		return errors.New("scripted failure")
	}
	obj := old.Copy()
	obj.Status = structs.CopyObjectMap(args.Status)
	index, err := w.next(args.Name)
	if err != nil {
		return err
	}
	return w.f.sim.State.UpsertCustomObject(structs.MsgTypeTestSetup, index, obj, old.ModifyIndex)
}
