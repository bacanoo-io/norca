// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package simtest

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"time"
)

// Config says what Generate makes and how a run treats it.
type Config struct {
	// Nodes and Jobs are the smallest and the largest number.
	Nodes, Jobs [2]int

	// Events is the largest number of events after the first nodes joined.
	Events int

	// Sources are further events, beside the built-in ones. The weights of
	// the built-in ones add up to about 100.
	Sources []Source

	// Handlers run the events of further kinds.
	Handlers map[Kind]Handler

	// Checks run after every step, beside the built-in ones.
	Checks []Check

	// Known are the open findings: a violation that one of them explains
	// is counted, and does not fail the run.
	Known []Finding

	// Replays is how often each evaluation is run beside the real one to
	// compare the plans (P1). 0 turns the comparison off.
	Replays int

	// Preemption turns preemption on in every run, and not only in some.
	Preemption bool

	// Finish runs after the last event, before the cluster comes to rest, nil for nothing.
	Finish func(*Sim) error

	// Shape changes every job the generator made, nil for no change.
	Shape func(*Gen, *JobSpec)
}

// Source makes an event of a further kind. It may return false when it finds
// nothing to do.
type Source struct {
	Weight int
	Make   func(*Gen) (Event, bool)
}

// DefaultConfig is what the normal tests use: many small runs find more than a
// few large ones.
func DefaultConfig() Config {
	return Config{Nodes: [2]int{3, 16}, Jobs: [2]int{1, 6}, Events: 30, Replays: 2}
}

// SingleGroup is a Shape for service and batch jobs of one group without devices,
// most of them with an even spread. No open finding makes the scheduler choose at random
// between their nodes, so P1 holds for them without an exception, except while
// it stops allocations.
func SingleGroup(g *Gen, j *JobSpec) {
	j.Groups = j.Groups[:1]
	if j.Type != "batch" {
		j.Type = "service"
	}
	tg := &j.Groups[0]
	for i := range tg.Tasks {
		tg.Tasks[i].Devices = nil
	}
	if len(tg.Spreads) == 0 && len(j.Spreads) == 0 && g.Chance(70) {
		tg.Spreads = []SpreadSpec{{Attribute: Pick(g, "${node.datacenter}", "${meta.rack}"), Weight: 50}}
	}
}

// Gen makes random specs. The same seed makes the same ones.
type Gen struct {
	*rand.Rand
	Config Config

	// Nodes and Jobs are the specs as the events so far left them.
	Nodes []NodeSpec
	Jobs  []JobSpec

	dcs, racks, apps, pools int
	ports                   int
	quota                   bool
}

// NewGen returns a generator.
func NewGen(seed uint64, cfg Config) *Gen {
	g := &Gen{Rand: rand.New(rand.NewPCG(seed, 0x5eed)), Config: cfg}
	g.dcs, g.racks, g.apps = 1+g.IntN(4), 2+g.IntN(4), 2+g.IntN(3)
	g.pools = 1
	if g.Chance(25) {
		g.pools = 2
	}
	g.ports = 1 + g.IntN(3)
	return g
}

// Chance is true in percent of the cases.
func (g *Gen) Chance(percent int) bool { return g.IntN(100) < percent }

// Between returns a number of the range, both ends included.
func (g *Gen) Between(lo, hi int) int { return lo + g.IntN(max(hi-lo, 0)+1) }

// Pick returns one of the values.
func Pick[T any](g *Gen, values ...T) T { return values[g.IntN(len(values))] }

func (g *Gen) dc() string   { return fmt.Sprintf("dc%d", 1+g.IntN(g.dcs)) }
func (g *Gen) rack() string { return fmt.Sprintf("r%d", 1+g.IntN(g.racks)) }
func (g *Gen) app() string  { return fmt.Sprintf("app%d", 1+g.IntN(g.apps)) }
func (g *Gen) pool() string {
	if g.pools > 1 && g.Chance(40) {
		return "extra"
	}
	return "default"
}

// Node makes a node.
func (g *Gen) Node(name string) NodeSpec {
	size := g.Between(1, 4)
	n := NodeSpec{
		Name: name, DC: g.dc(), Pool: g.pool(), Class: Pick(g, "small", "large"),
		Attr:     map[string]string{"cpu.arch": Pick(g, "amd64", "amd64", "arm64")},
		CPU:      size * 1000,
		Cores:    size,
		MemoryMB: Pick(g, 1, 2, 4) * size * 512,
		DiskMB:   Pick(g, 1000, 10000),
	}
	if g.Chance(90) {
		n.Meta = map[string]string{"rack": g.rack()}
	}
	if g.Chance(40) {
		n.Attr["zone.level"] = fmt.Sprint(g.IntN(12))
	}
	if g.Chance(30) {
		n.ReservedCPU, n.ReservedMemoryMB, n.ReservedDiskMB = 100, 128, 100
	}
	if g.Chance(20) {
		n.ReservedPorts = Pick(g, "22", "22,8001", "8000-8001")
	}
	if g.Chance(20) {
		n.MinDynamicPort, n.MaxDynamicPort = 21000, 21000+g.Between(1, 6)
	}
	if g.Chance(35) {
		n.Devices = append(n.Devices, DeviceSpec{"nvidia", "gpu", "t4", g.Between(1, 3)})
		if g.Chance(40) {
			n.Devices = append(n.Devices, DeviceSpec{"nvidia", "gpu", "a100", g.Between(1, 2)})
		}
	}
	return n
}

func (g *Gen) constraint() ConstraintSpec {
	switch g.IntN(7) {
	case 0:
		return ConstraintSpec{"${attr.cpu.arch}", "=", "amd64"}
	case 1:
		return ConstraintSpec{"${node.class}", "!=", "small"}
	case 2:
		return ConstraintSpec{"${meta.rack}", "is_set", ""}
	case 3:
		return ConstraintSpec{"${attr.zone.level}", ">=", fmt.Sprint(g.IntN(10))}
	case 4:
		return ConstraintSpec{"${meta.rack}", "set_contains_any", g.rack() + "," + g.rack()}
	case 5:
		// A unique attribute: such a job escapes the node classes
		return ConstraintSpec{"${node.unique.name}", "!=", fmt.Sprintf("node%d", g.IntN(8))}
	}
	return ConstraintSpec{"${node.datacenter}", "=", g.dc()}
}

func (g *Gen) affinity() AffinitySpec {
	a := AffinitySpec{Op: "=", Weight: Pick(g, -100, -50, 25, 50, 100)}
	switch g.IntN(3) {
	case 0:
		a.L, a.R = "${node.datacenter}", g.dc()
	case 1:
		a.L, a.R = "${meta.rack}", g.rack()
	case 2:
		a.L, a.R = "${node.class}", "large"
	}
	return a
}

func (g *Gen) spread() SpreadSpec {
	s := SpreadSpec{Attribute: Pick(g, "${node.datacenter}", "${meta.rack}"), Weight: Pick(g, 30, 50, 100)}
	if g.Chance(40) {
		left := 100
		for i := range g.Between(1, 3) {
			percent := min(Pick(g, 0, 20, 50, 70), left)
			value := fmt.Sprintf("dc%d", i+1)
			if s.Attribute != "${node.datacenter}" {
				value = fmt.Sprintf("r%d", i+1)
			}
			s.Targets = append(s.Targets, SpreadTargetSpec{value, percent})
			left -= percent
		}
	}
	return s
}

func (g *Gen) rule() RuleSpec {
	r := RuleSpec{App: g.app(), Scope: Pick(g, "", "", "${meta.rack}", "${node.datacenter}")}
	if g.Chance(50) {
		r.Weight = Pick(g, -50, 50, 100)
	}
	return r
}

// Group makes a task group of a job of the type.
func (g *Gen) Group(name, jobType string) GroupSpec {
	system := jobType == "system" || jobType == "sysbatch"
	tg := GroupSpec{Name: name, Count: 1}
	if !system {
		tg.Count = g.Between(0, 8)
		if g.Chance(70) {
			tg.Count = g.Between(1, 5)
		}
	}
	main := TaskSpec{Name: "main", CPU: Pick(g, 100, 200, 500, 900), MemoryMB: Pick(g, 64, 128, 256, 512)}
	if g.Chance(12) {
		main.CPU, main.Cores = 0, g.Between(1, 2)
	}
	if g.Chance(15) {
		main.Devices = []RequestSpec{{Pick(g, "gpu", "nvidia/gpu", "nvidia/gpu/t4", "nvidia/gpu/a100"), g.Between(1, 2)}}
		if g.Chance(25) {
			main.Devices = append(main.Devices, RequestSpec{"nvidia/gpu/t4", 1})
		}
	}
	tg.Tasks = []TaskSpec{main}
	if g.Chance(20) {
		tg.Tasks = append(tg.Tasks, TaskSpec{
			Name: "side", Hook: Pick(g, "prestart", "poststart", "poststop"),
			CPU: Pick(g, 100, 400), MemoryMB: Pick(g, 64, 300),
		})
		if tg.Tasks[1].Hook == "prestart" {
			tg.Tasks[1].Sidecar = g.Chance(50)
		}
	}
	if g.Chance(15) {
		tg.DiskMB = Pick(g, 300, 800)
	}
	if g.Chance(15) {
		tg.StaticPorts = []int{8000 + g.IntN(g.ports)}
	}
	if g.Chance(25) {
		tg.DynamicPorts = g.Between(1, 2)
	}
	if g.Chance(25) {
		tg.Constraints = append(tg.Constraints, g.constraint())
	}
	if !system {
		if g.Chance(12) {
			tg.Constraints = append(tg.Constraints, ConstraintSpec{Op: "distinct_hosts", R: "true"})
		}
		if g.Chance(12) {
			c := ConstraintSpec{L: Pick(g, "${meta.rack}", "${node.datacenter}"), Op: "distinct_property"}
			if g.Chance(60) {
				c.R = fmt.Sprint(g.Between(1, 3))
			}
			tg.Constraints = append(tg.Constraints, c)
		}
		if g.Chance(20) {
			tg.Affinities = append(tg.Affinities, g.affinity())
		}
		if g.Chance(30) {
			tg.Spreads = append(tg.Spreads, g.spread())
		}
	}
	if jobType != "system" { // for a sysbatch job they have no effect
		if g.Chance(10) {
			tg.Separate = append(tg.Separate, g.rule())
		}
		if g.Chance(8) {
			tg.Colocate = append(tg.Colocate, g.rule())
		}
	}
	if (jobType == "service" || jobType == "system") && g.Chance(70) {
		tg.Update = &UpdateSpec{MaxParallel: g.Between(1, 3)}
	}
	if !system && g.Chance(30) {
		tg.Reschedule = &RescheduleSpec{
			Attempts: g.IntN(3), Delay: time.Duration(Pick(g, 5, 30)) * time.Second,
			Function: Pick(g, "constant", "exponential", "fibonacci"),
		}
	}
	return tg
}

// Job makes a job that passes the validation.
func (g *Gen) Job(name string) JobSpec {
	for {
		j := JobSpec{
			Name: name, Type: Pick(g, "service", "service", "service", "service", "batch", "batch", "system", "sysbatch"),
			Priority: Pick(g, 20, 50, 50, 50, 80), App: g.app(), Pool: g.pool(),
		}
		if g.pools > 1 && g.Chance(20) {
			j.Pool = "all"
		}
		if g.Chance(30) {
			j.DCs = []string{g.dc()}
			if g.Chance(50) {
				j.DCs = append(j.DCs, g.dc())
			}
		}
		if g.quota && g.Chance(50) {
			j.Namespace = QuotaNamespace
		}
		if g.Chance(20) {
			j.Constraints = append(j.Constraints, g.constraint())
		}
		if j.Type == "service" || j.Type == "batch" {
			if g.Chance(10) {
				j.Affinities = append(j.Affinities, g.affinity())
			}
			if g.Chance(25) {
				j.Spreads = append(j.Spreads, g.spread())
			}
			if g.Chance(6) {
				j.Constraints = append(j.Constraints, ConstraintSpec{Op: "distinct_hosts", R: "true"})
			}
		}
		groups := 1
		if g.Chance(25) {
			groups = g.Between(2, 3)
		}
		for i := range groups {
			j.Groups = append(j.Groups, g.Group(fmt.Sprintf("g%d", i+1), j.Type))
		}
		if g.Config.Shape != nil {
			g.Config.Shape(g, &j)
		}
		if _, err := j.Build(); err == nil {
			return j
		}
	}
}

// clone returns a copy that shares no slice with the spec.
func clone(j JobSpec) JobSpec {
	var out JobSpec
	mustJSON(j, &out)
	return out
}

// change makes a new version of the job.
func (g *Gen) change(old JobSpec) JobSpec {
	for {
		j := clone(old)
		tg := &j.Groups[g.IntN(len(j.Groups))]
		switch g.IntN(8) {
		case 0, 1, 2:
			j.Rev++
		case 3:
			j.Label++
		case 4:
			if j.Type == "service" || j.Type == "batch" {
				tg.Count = g.Between(0, 8)
			}
			if g.Chance(50) {
				j.Rev++
			}
		case 5:
			tg.Tasks[0].MemoryMB = Pick(g, 64, 128, 256, 512)
			if tg.Tasks[0].Cores == 0 {
				tg.Tasks[0].CPU = Pick(g, 100, 200, 500, 900)
			}
		case 6:
			tg.Constraints = append(tg.Constraints, g.constraint())
		case 7:
			if len(j.Groups) > 1 && g.Chance(50) {
				j.Groups = j.Groups[1:]
			} else {
				*tg = g.Group(tg.Name, j.Type)
			}
		}
		if g.Config.Shape != nil {
			g.Config.Shape(g, &j)
		}
		if _, err := j.Build(); err == nil {
			return j
		}
	}
}

// Generate makes the scenario of the seed.
func Generate(seed uint64, cfg Config) Scenario {
	g := NewGen(seed, cfg)
	s := Scenario{Seed: seed}
	if g.Chance(25) {
		s.Cluster.Algorithm = "spread"
	}
	s.Cluster.Preemption = g.Chance(20) || cfg.Preemption
	if g.Chance(30) {
		g.quota = true
		s.Cluster.Quota = &QuotaSpec{}
		switch g.IntN(3) {
		case 0:
			s.Cluster.Quota.CPU = g.Between(5, 40) * 100
		case 1:
			s.Cluster.Quota.MemoryMB = g.Between(4, 30) * 128
		case 2:
			s.Cluster.Quota.Allocations = g.Between(2, 12)
		}
	}

	jobs := g.Between(cfg.Jobs[0], cfg.Jobs[1])
	join := func() Event {
		n := g.Node(fmt.Sprintf("node%d", len(g.Nodes)))
		g.Nodes = append(g.Nodes, n)
		return Event{Kind: NodeJoin, Node: &n}
	}
	// Small numbers are more likely than large ones
	for range min(g.Between(cfg.Nodes[0], cfg.Nodes[1]), g.Between(cfg.Nodes[0], cfg.Nodes[1])) {
		s.Events = append(s.Events, join())
	}

	weights := []Source{
		{12, func(g *Gen) (Event, bool) {
			if len(g.Jobs) >= jobs {
				return Event{}, false
			}
			j := g.Job(fmt.Sprintf("job%d", len(g.Jobs)))
			g.Jobs = append(g.Jobs, j)
			return Event{Kind: JobRegister, Job: &j}, true
		}},
		{17, func(g *Gen) (Event, bool) {
			if len(g.Jobs) == 0 {
				return Event{}, false
			}
			i := g.IntN(len(g.Jobs))
			g.Jobs[i] = g.change(g.Jobs[i])
			j := g.Jobs[i]
			return Event{Kind: JobRegister, Job: &j}, true
		}},
		{15, func(g *Gen) (Event, bool) {
			i := -1
			for try, j := range g.Jobs {
				if (j.Type == "service" || j.Type == "batch") && (i < 0 || g.Chance(50)) {
					i = try
				}
			}
			if i < 0 {
				return Event{}, false
			}
			j := clone(g.Jobs[i])
			tg := &j.Groups[g.IntN(len(j.Groups))]
			tg.Count = g.Between(0, 8)
			g.Jobs[i] = j
			return Event{Kind: JobScale, Name: j.Name, Group: tg.Name, Count: tg.Count}, true
		}},
		{5, func(g *Gen) (Event, bool) {
			if len(g.Jobs) == 0 {
				return Event{}, false
			}
			return Event{Kind: JobStop, Name: Pick(g, g.Jobs...).Name, Purge: g.Chance(30)}, true
		}},
		{5, func(*Gen) (Event, bool) { return join(), true }},
		{18, func(g *Gen) (Event, bool) {
			kind := Pick(g, NodeFail, NodeFail, NodeDrain, NodeDrain, NodeCordon, NodeLeave)
			return Event{Kind: kind, Name: Pick(g, g.Nodes...).Name}, true
		}},
		{8, func(g *Gen) (Event, bool) {
			return Event{Kind: Pick(g, NodeReturn, NodeUndrain, NodeUncordon), Name: Pick(g, g.Nodes...).Name}, true
		}},
		{16, func(g *Gen) (Event, bool) { return Event{Kind: Clients, Share: Pick(g, 30, 60, 100, 100)}, true }},
		{4, func(g *Gen) (Event, bool) {
			return Event{Kind: Pass, Wait: Pick(g, time.Second, 31*time.Second, 10*time.Minute)}, true
		}},
	}
	weights = append(weights, cfg.Sources...)
	total := 0
	for _, w := range weights {
		total += w.Weight
	}
	first := true
	for want := len(s.Events) + g.Between(cfg.Events/3, cfg.Events); len(s.Events) < want; {
		at := g.IntN(total)
		i := slices.IndexFunc(weights, func(w Source) bool { at -= w.Weight; return at < 0 })
		if first {
			i, first = 0, false
		}
		e, ok := weights[i].Make(g)
		if !ok {
			continue
		}
		if g.Chance(20) {
			e.Hold = true
		}
		if g.Chance(30) {
			e.Workers = g.Between(2, 4)
		}
		if e.Kind == Clients && len(s.Events)%3 == 0 {
			e.Ends = 40
		}
		if (e.Kind == Clients || e.Kind == AllocFail) && len(s.Events)%2 == 0 {
			e.Fails = 60
		}
		s.Events = append(s.Events, e)
	}
	return s
}
