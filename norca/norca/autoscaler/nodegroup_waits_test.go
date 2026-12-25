// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import (
	"fmt"
	"math/rand"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

// waitsSim is one node group whose waits are given for each look.
type waitsSim struct {
	r      *runner
	g      *demandGroup
	obj    *structs.CustomObject
	now    time.Time
	writes int
}

func newWaitsSim() *waitsSim {
	return &waitsSim{r: &runner{waits: map[string]*waits{}}, g: &demandGroup{name: "a"}, now: time.Unix(1_700_000_000, 0),
		obj: &structs.CustomObject{ID: "1", Name: "a", Status: map[string]any{}}}
}

func (s *waitsSim) newLeader() { s.r = &runner{waits: map[string]*waits{}} }

// look is one look in which the waits go on. It returns for how long the leader may take each of
// them to have lasted, 0 while it has not looked long enough itself.
func (s *waitsSim) look(keys ...string) map[string]time.Duration {
	w := s.r.waitsOf(s.g, s.obj, s.now)
	lasted := map[string]time.Duration{}
	for _, key := range keys {
		if n := w.goOn(key); w.hasLooked(key, time.Hour) {
			lasted[key] = n
		}
	}
	w.endLook()
	if doc, isChanged := w.doc(s.obj.Status, 100); isChanged {
		s.writes++
		s.obj = s.obj.Copy()
		s.obj.Status = map[string]any{}
		if doc != nil {
			s.obj.Status[waitsKey] = doc
		}
	}
	s.now = s.now.Add(30 * time.Second)
	return lasted
}

// Waits begin and end at random, and leaders change at random. A leader never takes a wait to be
// longer than it was on, but for the second that a time in the status is rounded by. One that is
// on for good is known in its full length two minutes after a leader began, less what the
// leaders before saw and did not write.
func TestWaits_Random(t *testing.T) {
	ci.Parallel(t)
	for seed := range int64(300) {
		rng := rand.New(rand.NewSource(seed))
		s := newWaitsSim()
		since := map[string]time.Time{}
		ends, each := []float64{0, 0.05, 0.3, 0.9}[rng.Intn(4)], []int{0, 10, 30, 120}[rng.Intn(4)]
		began := s.now
		for look := range 1000 {
			if each > 0 && rng.Intn(each) == 0 {
				s.newLeader()
				began = s.now
			}
			var keys []string
			for _, key := range []string{waitUnready, waitUnneeded, waitEmpty + "1", waitUnmade} {
				if key != waitUnready && rng.Float64() < ends {
					delete(since, key)
					continue
				}
				if _, ok := since[key]; !ok {
					since[key] = s.now
				}
				keys = append(keys, key)
			}
			now := s.now
			lasted := s.look(keys...)
			for key := range lasted {
				must.LessEq(t, now.Sub(since[key])+time.Second, lasted[key], must.Sprintf("seed %d, look %d, %s", seed, look, key))
				must.GreaterEq(t, ownLook, now.Sub(began), must.Sprintf("seed %d, look %d, %s", seed, look, key))
			}
		}
		for range 5 {
			s.look(waitUnready)
		}
		must.GreaterEq(t, s.now.Sub(since[waitUnready])*8/10, s.look(waitUnready)[waitUnready], must.Sprintf("seed %d", seed))
	}
}

// How often the status is written, by what the waits do and how often leaders change.
func TestWaits_WritesInTenHours(t *testing.T) {
	ci.Parallel(t)
	for name, tc := range map[string]struct {
		most  int
		waits func(look int) []string
	}{
		"nothing waits":         {0, func(int) []string { return nil }},
		"one goes on":           {1, func(int) []string { return []string{waitUnneeded} }},
		"many go on":            {1, func(int) []string { return []string{waitUnneeded, waitUnready, "empty/1", "standby/2"} }},
		"on at each 2nd look":   {0, func(i int) []string { return []string{waitUnneeded}[:i%2] }},
		"off at each 4th look":  {0, func(i int) []string { return []string{waitUnneeded}[:min(i%4, 1)] }},
		"off at each 6th look":  {400, func(i int) []string { return []string{waitUnneeded}[:min(i%6, 1)] }},
		"off at each 40th look": {60, func(i int) []string { return []string{waitUnneeded}[:min(i%40, 1)] }},
		"another at each look":  {0, func(i int) []string { return []string{fmt.Sprint(waitEmpty, i)} }},
	} {
		for _, each := range []int{0, 120, 10} {
			t.Run(fmt.Sprintf("%s, a new leader each %d looks", name, each), func(t *testing.T) {
				s := newWaitsSim()
				for i := range 10 * 120 {
					if each > 0 && i%each == 0 {
						s.newLeader()
					}
					s.look(tc.waits(i)...)
				}
				t.Logf("%d writes in 10 hours", s.writes)
				must.LessEq(t, tc.most, s.writes)
			})
		}
	}
}

// What a new leader makes of a wait that began 20 minutes before the last leader was lost, by its
// own clock or by one that is behind or ahead: nothing for two minutes.
func TestWaits_TimeWithoutALeader(t *testing.T) {
	ci.Parallel(t)
	for gap, want := range map[time.Duration]time.Duration{
		0: 22 * time.Minute, 4 * time.Minute: 26 * time.Minute, time.Hour: 82 * time.Minute,
		-time.Minute: 21 * time.Minute, -24 * time.Hour: 2 * time.Minute,
	} {
		s := newWaitsSim()
		s.obj.Status[waitsKey] = map[string]any{waitUnready: s.now.Add(-gap - 20*time.Minute).UTC().Format(time.RFC3339)}
		for range 4 {
			must.Zero(t, s.look(waitUnready)[waitUnready])
		}
		must.Eq(t, want, s.look(waitUnready)[waitUnready], must.Sprint(gap))
		must.LessEq(t, 1, s.writes) // a time that has not come yet
	}

	// What is no wait is left out.
	for _, doc := range []any{"x", map[string]any{waitUnready: "x"}, map[string]any{waitUnready: float64(5)}} {
		s := newWaitsSim()
		s.obj.Status[waitsKey] = doc
		s.look()
		must.Nil(t, s.obj.Status[waitsKey])
	}
}

// Servers with clocks some minutes apart lead in turn, 5 minutes each. A wait of 20 minutes
// comes to its end, and earlier or later by no more than the clocks differ and a leader looks.
func TestWaits_OtherClocks(t *testing.T) {
	ci.Parallel(t)
	for _, shift := range []time.Duration{time.Second, time.Minute, 4 * time.Minute, time.Hour} {
		s := newWaitsSim()
		took := time.Duration(0)
		for i := range 400 {
			ahead := time.Duration(i/10%2) * shift
			if i%10 == 0 {
				s.newLeader()
			}
			s.now = s.now.Add(ahead)
			lasted := s.look(waitUnneeded)[waitUnneeded]
			s.now = s.now.Add(-ahead)
			if lasted >= 20*time.Minute {
				took = time.Duration(i) * 30 * time.Second
				break
			}
		}
		t.Logf("clocks %s apart: after %s", shift, took)
		must.Between(t, max(20*time.Minute-shift, ownLook), took, 20*time.Minute+min(shift, 5*time.Minute)+3*time.Minute)
	}
}

// A group that was removed and made again under its name has none of the waits of the old one.
func TestWaits_OtherObject(t *testing.T) {
	ci.Parallel(t)
	s := newWaitsSim()
	for range 20 {
		s.look(waitUnready)
	}
	s.obj = &structs.CustomObject{ID: "2", Name: "a", Status: map[string]any{}}
	must.Zero(t, s.look(waitUnready)[waitUnready])
}

func unneededCluster(t *testing.T) *raisedCluster {
	block := map[string]any{"unneeded_for": "10m", "delay_after_add": "0s", "utilization_below": float64(40)}
	h, objects, _ := demandHarness(t, []testGroup{downGroup("workers-a", "dc-a", block)}, nil)
	gauges(h, 3, 20)
	c := &raisedCluster{t: t, h: h, objects: objects}
	c.join(3)
	return c
}

// The group does not wait while a node of it is missing. A new leader that finds one that is newer
// than the wait knows that it was broken, and begins again.
func TestWaits_NodeReplaced(t *testing.T) {
	ci.Parallel(t)
	c := unneededCluster(t)
	c.lookEach(16, 0) // 8 minutes
	must.Eq(t, int64(3), c.scale("workers-a"))
	nodes, err := c.h.store.Nodes(nil)
	must.NoError(t, err)
	c.join(1)
	c.objects.index++
	must.NoError(t, c.h.store.DeleteNode(structs.MsgTypeTestSetup, c.objects.index, []string{nodes.Next().(*structs.Node).ID}))
	c.objects.setStatus("workers-a", map[string]any{"replicas": float64(3)})
	c.h.newRunner()
	took := c.looksUntil(60, 0, func() bool { return c.scale("workers-a") == 2 })
	must.Between(t, 10*time.Minute, took, 11*time.Minute)
}

// A person turns the policy of the group off for some hours. What was before does not count.
func TestWaits_PolicyIsOff(t *testing.T) {
	ci.Parallel(t)
	c := unneededCluster(t)
	c.lookEach(16, 0)
	_, obj := c.objects.object(structs.NodeScalingGroup, structs.NodeGroupKind, "", "workers-a")
	policy := obj.Spec["policy"]
	c.setSpec("workers-a", "policy", map[string]any{"enabled": false})
	c.lookEach(240, 0)
	c.setSpec("workers-a", "policy", policy)
	took := c.looksUntil(60, 0, func() bool { return c.scale("workers-a") == 2 })
	must.Between(t, 10*time.Minute, took, 11*time.Minute)
}

// Another writer is faster for a while: the waits are written when it is not any more.
func TestWaits_WriteIsLost(t *testing.T) {
	ci.Parallel(t)
	c := unneededCluster(t)
	c.objects.isBusy = true
	c.lookEach(16, 0)
	c.objects.isBusy = false
	c.lookEach(1, 0)
	c.h.newRunner()
	c.lookEach(5, 0)
	must.Eq(t, int64(2), c.scale("workers-a"))
}

// A new leader does nothing on the time before it for two minutes, however long there was none.
func TestWaits_ANewLeaderLooksItself(t *testing.T) {
	ci.Parallel(t)
	for _, gap := range []time.Duration{0, 2 * time.Minute, time.Hour} {
		c := unneededCluster(t)
		c.lookEach(19, 0)
		c.h.clock.Advance(gap)
		c.h.newRunner()
		took := c.looksUntil(60, 0, func() bool { return c.scale("workers-a") == 2 })
		must.Eq(t, ownLook+30*time.Second, took, must.Sprint(gap)) // the look at two minutes is the fifth
	}
}

// A group that has a node too many for good, but whose nodes may not go, is checked each
// unneeded_for, and nothing is written.
func TestWaits_NothingIsWrittenAtRest(t *testing.T) {
	ci.Parallel(t)
	m, scaler, _ := heldCluster(t, 12, knowsList)
	c := &raisedCluster{t: t, h: m.h, objects: scaler.fakeObjectScaler}
	c.standBy(100)
	c.lookEach(120, 0)
	must.Eq(t, int64(12), c.scale("workers-a"))
	before := c.objects.fieldWrites[waitsKey]
	must.Positive(t, before)
	c.lookEach(5*120, 0)
	must.Eq(t, int64(12), c.scale("workers-a"))
	must.Eq(t, before, c.objects.fieldWrites[waitsKey])
}

// 50 groups whose load goes up and down, so that each has a node too many at every other look, or
// but for each third one.
func TestWaits_WritesOf50Groups(t *testing.T) {
	ci.Parallel(t)
	for _, each := range []int{2, 3, 1000} {
		var list []testGroup
		block := map[string]any{"unneeded_for": "10m", "delay_after_add": "0s", "utilization_below": float64(40)}
		for i := range 50 {
			g := downGroup(fmt.Sprintf("workers-%02d", i), fmt.Sprintf("dc-%02d", i), block)
			g.spec["enforce"] = false
			list = append(list, g)
		}
		h, objects, _ := demandHarness(t, list, nil)
		gauges(h, 3, 20)
		quiet := h.deps.GaugeHistory
		isBusy := false
		h.deps.GaugeHistory = func(metric string, labels map[string]string, from, to time.Time) (float64, float64, int, error) {
			last, avg, n, err := quiet(metric, labels, from, to)
			if isBusy && last == 20 {
				return 90, 90, n, err
			}
			return last, avg, n, err
		}
		h.newRunner()
		for i := range 3 * 120 {
			isBusy = i%each == 0
			must.NoError(t, h.runner.scaleForDemand(t.Context()))
			h.clock.Advance(30 * time.Second)
		}
		writes := objects.fieldWrites[waitsKey]
		t.Logf("busy at each look %d: %d writes in 3 hours", each, writes)
		must.LessEq(t, 50, writes) // one for each group
	}
}

// The state says since when a target is not settled.
func TestTarget_UnsettledSince(t *testing.T) {
	ci.Parallel(t)
	const minute = time.Minute
	h := newHarness(t, structs.ScalingPolicyEngineBuiltin, targetValuePolicy(nil), nil)
	start := h.clock.Now()
	at := func(d time.Duration) time.Time { return start.Add(d) }
	version := func(count int, d time.Duration) {
		job, err := h.store.JobByID(nil, h.job.Namespace, h.job.ID)
		must.NoError(t, err)
		job = job.Copy()
		job.TaskGroups[0].Count, job.SubmitTime = count, at(d).UnixNano()
		h.index++
		must.NoError(t, h.store.UpsertJob(structs.MsgTypeTestSetup, h.index, nil, job))
		h.job = job
	}
	alloc := func(status string, started, modified time.Duration) *structs.Allocation {
		a := mock.Alloc()
		a.Job, a.JobID, a.Namespace, a.TaskGroup, a.ClientStatus = h.job, h.job.ID, h.job.Namespace, h.job.TaskGroups[0].Name, status
		a.ModifyTime = at(modified).UnixNano()
		if started >= 0 {
			a.TaskStates = map[string]*structs.TaskState{"web": {State: structs.TaskStateRunning, StartedAt: at(started)}}
			if status != structs.AllocClientStatusRunning {
				a.TaskStates["web"].State = structs.TaskStateDead
				a.TaskStates["web"].FinishedAt = at(modified - 30*minute) // the clock of the client is behind
			}
		}
		h.index++
		must.NoError(t, h.store.UpsertAllocs(structs.MsgTypeTestSetup, h.index, []*structs.Allocation{a}))
		return a
	}
	check := func(want time.Duration) {
		t.Helper()
		target, err := readTarget(h.store, targetKey{namespace: h.job.Namespace, job: h.job.ID, group: h.job.TaskGroups[0].Name})
		must.NoError(t, err)
		must.False(t, target.isSettled())
		since, err := target.unsettledSince(h.store, at(100*minute))
		must.NoError(t, err)
		must.Eq(t, want, since.Sub(start))
	}

	allocs, err := h.store.AllocsByJob(nil, h.job.Namespace, h.job.ID, true)
	must.NoError(t, err)
	for _, a := range allocs { // those of the harness
		h.setClientStatus(a.ID, structs.AllocClientStatusFailed)
	}
	version(2, 10*minute)
	check(10 * minute) // nothing ever ran
	alloc(structs.AllocClientStatusRunning, 11*minute, 12*minute)
	second := alloc(structs.AllocClientStatusRunning, 11*minute, 12*minute)
	version(3, 20*minute)
	check(20 * minute) // one more was asked for
	version(4, 30*minute)
	version(3, 40*minute)
	check(20 * minute) // 3 were too many since then

	alloc(structs.AllocClientStatusFailed, 45*minute, 50*minute)
	check(50 * minute) // the third one ran until it failed

	// The servers stopped the next one, and its client still runs it.
	third := alloc(structs.AllocClientStatusRunning, 51*minute, 55*minute)
	third.DesiredStatus = structs.AllocDesiredStatusStop
	h.index++
	must.NoError(t, h.store.UpsertAllocs(structs.MsgTypeTestSetup, h.index, []*structs.Allocation{third}))
	check(55 * minute)
	version(2, 60*minute)

	// The node of an allocation is drained, and no other place is there.
	node := mock.Node()
	node.DrainStrategy = &structs.DrainStrategy{StartedAt: at(70 * minute)}
	h.index++
	must.NoError(t, h.store.UpsertNode(structs.MsgTypeTestSetup, h.index, node))
	second = second.Copy()
	second.NodeID = node.ID
	h.index++
	must.NoError(t, h.store.UpsertAllocs(structs.MsgTypeTestSetup, h.index, []*structs.Allocation{second}))
	h.index++
	must.NoError(t, h.store.UpdateAllocsDesiredTransitions(structs.MsgTypeTestSetup, h.index, map[string]*structs.DesiredTransition{
		second.ID: {Migrate: new(true)}}, nil))
	check(70 * minute)
}
