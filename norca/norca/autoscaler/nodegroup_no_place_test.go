// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import (
	"fmt"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

// noPlaceCluster is a group with 3 nodes of which 2 joined for the job web and stayed empty.
func noPlaceCluster(t *testing.T) *raisedCluster {
	t.Helper()
	c := newRaisedCluster(t)
	c.asks(nil)
	must.Eq(t, int64(3), c.looks(1))
	c.joinAll()
	must.Eq(t, int64(3), c.looks(20))
	must.Len(t, 1, c.h.runner.noPlaceFor["workers-a"])
	return c
}

// asks sets the blocked work: one allocation of the job web that takes 6000 MB.
func (c *raisedCluster) asks(change func(*Unplaced)) {
	c.h.deps.BlockedDemand = func() map[[2]string][]Unplaced {
		work := bigWork(1, "dc-a")
		for _, list := range work {
			list[0].Count, list[0].Asks, list[0].JobIndex = 2, "a", 7
			if change != nil {
				list[0].Count = 1
				change(&list[0])
			}
		}
		return work
	}
}

// system registers the next version of a system job.
func (c *raisedCluster) system(change func(*structs.Job)) {
	c.t.Helper()
	job := mock.SystemJob()
	job.ID, job.Datacenters, job.NodePool = "agent", []string{"dc-a"}, "workers"
	if change != nil {
		change(job)
	}
	c.objects.index++
	must.NoError(c.t, c.h.store.UpsertNodePools(structs.MsgTypeTestSetup, c.objects.index, []*structs.NodePool{{Name: "workers"}}))
	c.objects.index++
	must.NoError(c.t, c.h.store.UpsertJob(structs.MsgTypeTestSetup, c.objects.index, nil, job))
}

// What found no place on an empty node gets no other one, whatever its job is called, until
// something changes that decides about a place there.
func TestNoPlace_Until(t *testing.T) {
	ci.Parallel(t)
	for name, tc := range map[string]struct {
		change func(*Unplaced)
		act    func(*raisedCluster)
		isNew  bool
	}{
		"a new version of the job":    {change: func(u *Unplaced) { u.JobIndex = 9 }},
		"another job":                 {change: func(u *Unplaced) { u.Job = "other" }},
		"another job that takes more": {change: func(u *Unplaced) { u.Job, u.CPU, u.Memory = "other", 200, 7000 }},
		"another job that takes less": {change: func(u *Unplaced) { u.Job, u.Memory = "other", 5000 }, isNew: true},
		"more of one, less of another": {
			change: func(u *Unplaced) { u.Job, u.CPU, u.Memory = "other", 200, 5000 }, isNew: true},
		"another demand":            {change: func(u *Unplaced) { u.JobIndex, u.Asks = 9, "b" }, isNew: true},
		"a new leader":              {act: func(c *raisedCluster) { c.h.newRunner() }},
		"another job, a new leader": {change: func(u *Unplaced) { u.Job = "other" }, act: func(c *raisedCluster) { c.h.newRunner() }},
		"a system job":              {act: func(c *raisedCluster) { c.system(nil) }, isNew: true},
		"a system job elsewhere": {act: func(c *raisedCluster) {
			c.system(func(job *structs.Job) { job.Datacenters = []string{"dc-b"} })
		}},
		"a template":                 {act: func(c *raisedCluster) { c.setSpec("workers-a", "provider", "next") }, isNew: true},
		"a template, and other work": {change: func(u *Unplaced) { u.Job = "other" }, act: func(c *raisedCluster) { c.setSpec("workers-a", "provider", "next") }, isNew: true},
	} {
		t.Run(name, func(t *testing.T) {
			c := noPlaceCluster(t)
			if tc.change != nil {
				c.asks(tc.change)
			}
			if tc.act != nil {
				tc.act(c)
			}
			want := int64(3)
			if tc.isNew {
				want = 4
			}
			must.Eq(t, want, c.looks(1))
			c.joinAll()
			must.Eq(t, want, c.looks(30))
		})
	}
}

// Whatever changes at each look, an entry gets one node at once and then one in an hour.
func TestNoPlace_OnceInAnHour(t *testing.T) {
	ci.Parallel(t)
	const hours = 8
	c := noPlaceCluster(t)
	for range hours * 120 {
		c.system(func(job *structs.Job) { job.Meta = map[string]string{"look": fmt.Sprint(c.objects.index)} })
		c.looks(1)
		c.joinAll()
	}
	added := c.made - 3
	t.Logf("%d nodes in %d hours", added, hours)
	must.Between(t, 2, added, hours)
}

// The new node takes an allocation: the entry goes, and the rest gets its nodes at once.
func TestNoPlace_PlacedAfterAll(t *testing.T) {
	ci.Parallel(t)
	c := noPlaceCluster(t)
	c.system(nil)
	c.asks(func(u *Unplaced) { u.Count = 4 })
	must.Eq(t, int64(4), c.looks(1))
	c.joinAll()
	c.place("web", 4)
	c.asks(func(u *Unplaced) { u.Count = 3 })
	must.Eq(t, int64(7), c.looks(1))
	must.SliceEmpty(t, c.h.runner.noPlaceFor["workers-a"])
}

// The scheduler was late, and places the work on the nodes that joined for it: they help
// after all, and the rest gets its nodes at once. On an older node, which may differ from the
// next, it brings one node to try.
func TestNoPlace_PlacedLate(t *testing.T) {
	ci.Parallel(t)
	c := noPlaceCluster(t)
	c.place("web", 2)
	c.place("web", 3)
	must.Eq(t, int64(5), c.looks(1))

	c = noPlaceCluster(t)
	c.place("web", 1)
	must.Eq(t, int64(4), c.looks(1))
}

// The latest entries are kept, and one for less takes the place of those for more.
func TestNoPlace_Limit(t *testing.T) {
	ci.Parallel(t)
	h, _, _ := demandHarness(t, nil, nil)
	g := &demandGroup{name: "a", mark: "m"}
	d := &demandRun{r: h.runner, now: h.clock.Now()}
	work := func(asks string, memory float64) Unplaced { return Unplaced{Asks: asks, CPU: 100, Memory: memory} }
	for i := range maxNoPlaceFor + 5 {
		d.noteNoPlace(g, work(fmt.Sprint(i), 100))
	}
	must.Len(t, maxNoPlaceFor, h.runner.noPlaceFor["a"])
	must.Eq(t, "", d.hadNoPlace(g, work("4", 100)))
	must.StrContains(t, d.hadNoPlace(g, work("5", 100)), "the node group a")

	d.noteTried(g, work("7", 100))
	d.noteNoPlace(g, work("7", 50))
	must.Len(t, maxNoPlaceFor, h.runner.noPlaceFor["a"])
	g.mark = "n"
	must.StrContains(t, d.hadNoPlace(g, work("7", 60)), h.clock.Now().Add(time.Hour).UTC().Format(time.RFC3339))
	must.Eq(t, "", d.hadNoPlace(g, work("8", 100)))
	h.clock.Advance(time.Hour)
	d.now = h.clock.Now()
	must.Eq(t, "", d.hadNoPlace(g, work("7", 60)))
}

func TestNoPlace_Parse(t *testing.T) {
	ci.Parallel(t)
	list := []noPlace{{asks: "a", size: NodeSize{100, 200, 300}, nodes: "m", tried: 1800000000}, {asks: "b"}}
	must.Eq(t, list, parseNoPlaceFor(noPlaceForDoc(list)))
	must.SliceEmpty(t, parseNoPlaceFor(nil))
	must.SliceEmpty(t, parseNoPlaceFor([]any{"text", map[string]any{"asks": 5.0}, map[string]any{}}))
}

// What decides about a place is in the sum, the rest is not.
func TestAsksOf(t *testing.T) {
	ci.Parallel(t)
	job := mock.Job()
	base := AsksOf(job, job.TaskGroups[0])
	for name, tc := range map[string]struct {
		change func(*structs.Job, *structs.TaskGroup)
		isSame bool
	}{
		"image":    {func(_ *structs.Job, tg *structs.TaskGroup) { tg.Tasks[0].Config = map[string]any{"image": "next"} }, true},
		"env":      {func(_ *structs.Job, tg *structs.TaskGroup) { tg.Tasks[0].Env = map[string]string{"v": "2"} }, true},
		"names":    {func(j *structs.Job, tg *structs.TaskGroup) { j.ID, tg.Name, tg.Tasks[0].Name = "x", "y", "z" }, true},
		"count":    {func(_ *structs.Job, tg *structs.TaskGroup) { tg.Count = 77 }, true},
		"size":     {func(_ *structs.Job, tg *structs.TaskGroup) { tg.Tasks[0].Resources.CPU = 77 }, true},
		"pool":     {func(j *structs.Job, _ *structs.TaskGroup) { j.NodePool = "x" }, false},
		"priority": {func(j *structs.Job, _ *structs.TaskGroup) { j.Priority++ }, false},
		"driver":   {func(_ *structs.Job, tg *structs.TaskGroup) { tg.Tasks[0].Driver = "x" }, false},
		"cores":    {func(_ *structs.Job, tg *structs.TaskGroup) { tg.Tasks[0].Resources.Cores = 1 }, false},
		"device": {func(_ *structs.Job, tg *structs.TaskGroup) {
			tg.Tasks[0].Resources.Devices = structs.ResourceDevices{{Name: "gpu"}}
		}, false},
		"network": {func(_ *structs.Job, tg *structs.TaskGroup) { tg.Networks = structs.Networks{{Mode: "bridge"}} }, false},
		"volume": {func(_ *structs.Job, tg *structs.TaskGroup) {
			tg.Volumes = map[string]*structs.VolumeRequest{"v": {Source: "v"}}
		}, false},
		"constraint": {func(_ *structs.Job, tg *structs.TaskGroup) {
			tg.Tasks[0].Constraints = []*structs.Constraint{{LTarget: "a"}}
		}, false},
		"separate": {func(_ *structs.Job, tg *structs.TaskGroup) { tg.Separate = []*structs.AllocAffinity{{}} }, false},
	} {
		next := job.Copy()
		tc.change(next, next.TaskGroups[0])
		must.Eq(t, tc.isSame, base == AsksOf(next, next.TaskGroups[0]), must.Sprint(name))
	}
}
