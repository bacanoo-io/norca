// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"fmt"
	"math/rand"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/shoenig/test/must"
)

// The expected values of this file are calculated by hand from
// job-specification/reschedule and job-specification/group.

// reviewAlloc returns an allocation of the group web with the given policy
// that failed at failed, after the given reschedulings.
func reviewAlloc(policy *ReschedulePolicy, failed time.Time, events ...*RescheduleEvent) *Allocation {
	a := &Allocation{
		TaskGroup:     "web",
		DesiredStatus: AllocDesiredStatusRun,
		ClientStatus:  AllocClientStatusFailed,
		Job:           &Job{TaskGroups: []*TaskGroup{{Name: "web", ReschedulePolicy: policy}}},
		TaskStates:    map[string]*TaskState{"web": {State: TaskStateDead, Failed: true, StartedAt: failed.Add(-time.Millisecond), FinishedAt: failed}},
	}
	if len(events) > 0 {
		a.RescheduleTracker = &RescheduleTracker{Events: events}
	}
	return a
}

// reviewDelays returns the first n delays of an allocation chain. Each
// allocation of it is placed when its delay is over and fails after run.
func reviewDelays(policy *ReschedulePolicy, n int, run time.Duration) []time.Duration {
	now := time.Unix(1_700_000_000, 0).UTC()
	var delays []time.Duration
	var events []*RescheduleEvent
	for range n {
		d := reviewAlloc(policy, now, events...).NextDelay()
		delays = append(delays, d)
		now = now.Add(d)
		events = append(events, NewRescheduleEvent(now.UnixNano(), "prev", "node", d))
		now = now.Add(run)
	}
	return delays
}

// The delays of the documentation: constant stays at delay; exponential
// doubles; fibonacci adds the two most recent ones (the page gives 5, 5, 10,
// 15, 25 for delay = 5s); max_delay is the upper bound of the last two and is
// ignored for constant. Every allocation fails after 1 second.
func TestAllocation_Review_DelayTable(t *testing.T) {
	ci.Parallel(t)
	cases := []struct {
		name            string
		function        string
		delay, maxDelay int
		want            []int
	}{
		{name: "constant", function: "constant", delay: 5, want: []int{5, 5, 5, 5}},
		{name: "constant ignores max_delay", function: "constant", delay: 30, maxDelay: 10, want: []int{30, 30, 30}},
		// 30, 60, 120, 240, 480, 960, 1920, then 3840 > 3600.
		{name: "service default", function: "exponential", delay: 30, maxDelay: 3600,
			want: []int{30, 60, 120, 240, 480, 960, 1920, 3600, 3600, 3600}},
		// 40 is the limit itself: 5, 10, 20, 40, then 80 > 40.
		{name: "exponential reaches max_delay", function: "exponential", delay: 5, maxDelay: 40, want: []int{5, 10, 20, 40, 40}},
		{name: "max_delay = delay", function: "exponential", delay: 5, maxDelay: 5, want: []int{5, 5, 5}},
		{name: "max_delay = delay + 1", function: "exponential", delay: 5, maxDelay: 6, want: []int{5, 6, 6}},
		{name: "fibonacci of the page", function: "fibonacci", delay: 5, maxDelay: 3600, want: []int{5, 5, 10, 15, 25, 40, 65}},
		// 40 + 25 = 65 > 50, and it stays there.
		{name: "fibonacci above max_delay", function: "fibonacci", delay: 5, maxDelay: 50, want: []int{5, 5, 10, 15, 25, 40, 50, 50, 50}},
		{name: "fibonacci, max_delay = delay", function: "fibonacci", delay: 5, maxDelay: 5, want: []int{5, 5, 5, 5}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			policy := &ReschedulePolicy{
				Unlimited: true, DelayFunction: c.function,
				Delay: time.Duration(c.delay) * time.Second, MaxDelay: time.Duration(c.maxDelay) * time.Second,
			}
			var want []time.Duration
			for _, s := range c.want {
				want = append(want, time.Duration(s)*time.Second)
			}
			must.Eq(t, want, reviewDelays(policy, len(want), time.Second))
		})
	}
	must.Eq(t, 0, reviewAlloc(nil, time.Now()).NextDelay(), must.Sprint("no policy"))
}

// The delay goes back to its first value when it is at max_delay and the last
// allocation ran for longer than max_delay (50 s here). The last delay was 40
// s, so the next one is 50 s, or 5 s after a long run.
func TestAllocation_Review_DelayReset(t *testing.T) {
	ci.Parallel(t)
	now := time.Now()
	policy := &ReschedulePolicy{Unlimited: true, DelayFunction: "exponential", Delay: 5 * time.Second, MaxDelay: 50 * time.Second}
	for ran, want := range map[time.Duration]time.Duration{
		0:                                50 * time.Second,
		50 * time.Second:                 50 * time.Second, // not longer than max_delay
		50*time.Second + time.Nanosecond: 5 * time.Second,
		time.Hour:                        5 * time.Second,
	} {
		event := NewRescheduleEvent(now.Add(-ran).UnixNano(), "prev", "node", 40*time.Second)
		must.Eq(t, want, reviewAlloc(policy, now, event).NextDelay(), must.Sprintf("ran for %v", ran))
	}
}

// The run of the last allocation decides at each failure, not only at max_delay
// (50 s). The delays before were 5 s, 5 s and 10 s: the next one is 20 s, or 15 s
// with fibonacci, and the first one again, 5 s, after a run longer than max_delay.
func TestAllocation_Review_DelayResetBelowCeiling(t *testing.T) {
	ci.Parallel(t)
	const s = time.Second
	now := time.Now()
	cases := []struct {
		name, function string
		maxDelay, ran  time.Duration
		notStarted     bool
		want           time.Duration
	}{
		{name: "short run", function: "exponential", maxDelay: 50 * s, ran: s, want: 20 * s},
		{name: "as long as max_delay", function: "exponential", maxDelay: 50 * s, ran: 50 * s, want: 20 * s},
		{name: "longer", function: "exponential", maxDelay: 50 * s, ran: 50*s + 1, want: 5 * s},
		{name: "a day", function: "exponential", maxDelay: 50 * s, ran: 24 * time.Hour, want: 5 * s},
		{name: "short run", function: "fibonacci", maxDelay: 50 * s, ran: s, want: 15 * s},
		{name: "longer", function: "fibonacci", maxDelay: 50 * s, ran: 50*s + 1, want: 5 * s},
		{name: "a day", function: "constant", maxDelay: 50 * s, ran: 24 * time.Hour, want: 5 * s},
		{name: "no max_delay", function: "exponential", ran: 24 * time.Hour, want: 20 * s},
		{name: "no max_delay", function: "fibonacci", ran: 24 * time.Hour, want: 15 * s},
		{name: "no task started", function: "exponential", maxDelay: 50 * s, ran: time.Hour, notStarted: true, want: 20 * s},
		{name: "no task started", function: "fibonacci", maxDelay: 50 * s, ran: time.Hour, notStarted: true, want: 15 * s},
		{name: "no task started, at max_delay", function: "exponential", maxDelay: 12 * s, ran: time.Hour, notStarted: true, want: 12 * s},
	}
	for _, c := range cases {
		t.Run(c.function+" "+c.name, func(t *testing.T) {
			policy := &ReschedulePolicy{Unlimited: true, DelayFunction: c.function, Delay: 5 * s, MaxDelay: c.maxDelay}
			var events []*RescheduleEvent
			for _, delay := range []time.Duration{5 * s, 5 * s, 10 * s} {
				events = append(events, NewRescheduleEvent(now.Add(-c.ran).UnixNano(), "prev", "node", delay))
			}
			a := reviewAlloc(policy, now, events...)
			if c.notStarted {
				a.TaskStates["web"].StartedAt = time.Time{}
			}
			must.Eq(t, c.want, a.NextDelay())
		})
	}
}

// A chain that fails soon, then runs for a long time once, and fails soon again.
func TestAllocation_Review_DelaySeriesStartsAgain(t *testing.T) {
	ci.Parallel(t)
	for function, want := range map[string][]int{
		"exponential": {5, 10, 20, 5, 10, 20, 40, 50},
		"fibonacci":   {5, 5, 10, 5, 5, 10, 15, 25},
	} {
		policy := &ReschedulePolicy{Unlimited: true, DelayFunction: function, Delay: 5 * time.Second, MaxDelay: 50 * time.Second}
		now := time.Unix(1_700_000_000, 0).UTC()
		var got []int
		var events []*RescheduleEvent
		for i := range want {
			d := reviewAlloc(policy, now, events...).NextDelay()
			got = append(got, int(d/time.Second))
			now = now.Add(d)
			events = append(events, NewRescheduleEvent(now.UnixNano(), "prev", "node", d))
			if i == 2 {
				now = now.Add(time.Hour)
			} else {
				now = now.Add(time.Second)
			}
		}
		must.Eq(t, want, got, must.Sprint(function))
	}
}

// The delays before were those of another reschedule block. The next one is not
// shorter than the delay of the present block, nor longer than its max_delay.
func TestAllocation_Review_DelayOfNewBlock(t *testing.T) {
	ci.Parallel(t)
	now := time.Now()
	for _, c := range []struct {
		function string
		before   []int
		want     int
	}{
		{function: "constant", before: []int{5}, want: 30},
		{function: "exponential", before: []int{5}, want: 30},
		{function: "exponential", before: []int{5, 5, 5}, want: 30},
		{function: "exponential", before: []int{20}, want: 40},
		{function: "exponential", before: []int{900}, want: 600},
		{function: "fibonacci", before: []int{5}, want: 30},
		{function: "fibonacci", before: []int{5, 5}, want: 30},
		{function: "fibonacci", before: []int{20, 20}, want: 40},
		{function: "fibonacci", before: []int{900, 900}, want: 600},
	} {
		policy := &ReschedulePolicy{Unlimited: true, DelayFunction: c.function, Delay: 30 * time.Second, MaxDelay: 10 * time.Minute}
		var events []*RescheduleEvent
		for i, delay := range c.before {
			at := now.Add(-time.Duration(len(c.before)-i) * time.Second)
			events = append(events, NewRescheduleEvent(at.UnixNano(), "prev", "node", time.Duration(delay)*time.Second))
		}
		must.Eq(t, time.Duration(c.want)*time.Second, reviewAlloc(policy, now, events...).NextDelay(), must.Sprint(c.function, c.before))
	}
}

// The number of attempts in the interval stays the limit after a long run.
func TestAllocation_Review_DelayResetKeepsAttempts(t *testing.T) {
	ci.Parallel(t)
	now := time.Now().UTC()
	policy := &ReschedulePolicy{Attempts: 2, Interval: time.Hour, DelayFunction: "exponential", Delay: 5 * time.Second, MaxDelay: 50 * time.Second}
	first := NewRescheduleEvent(now.Add(-20*time.Minute).UnixNano(), "prev", "node", 5*time.Second)
	second := NewRescheduleEvent(now.Add(-10*time.Minute).UnixNano(), "prev", "node", 5*time.Second)

	at, ok := reviewAlloc(policy, now, first).NextRescheduleTime()
	must.True(t, ok)
	must.Eq(t, now.Add(5*time.Second), at)
	_, ok = reviewAlloc(policy, now, first, second).NextRescheduleTime()
	must.False(t, ok)
}

// fibonacci, delay 5 s, max_delay 50 s. The delays were 5, 5, 10, 15, 25, 40;
// 40 + 25 = 65 is above 50. The allocation ran for an hour, so the delay went
// back to 5 s and the series starts again: 5, 5, 10. The second delay of the
// new series is 5 s, not 40 + 5 = 45 s.
func TestAllocation_Review_FibonacciAfterReset(t *testing.T) {
	ci.Parallel(t)
	now := time.Now()
	policy := &ReschedulePolicy{Unlimited: true, DelayFunction: "fibonacci", Delay: 5 * time.Second, MaxDelay: 50 * time.Second}
	var events []*RescheduleEvent
	for _, s := range []int{5, 5, 10, 15, 25, 40, 5} {
		events = append(events, NewRescheduleEvent(now.Add(-time.Second).UnixNano(), "prev", "node", time.Duration(s)*time.Second))
	}
	must.Eq(t, 5*time.Second, reviewAlloc(policy, now, events...).NextDelay())
}

// attempts limits the reschedulings within interval (1 hour); an attempt that
// is an hour old is outside it. delay is 30 s, so a permitted rescheduling is
// 30 s after the failure.
func TestAllocation_Review_AttemptsTable(t *testing.T) {
	ci.Parallel(t)
	now := time.Now().UTC()
	cases := []struct {
		name      string
		attempts  int
		unlimited bool
		ago       []time.Duration
		eligible  bool
	}{
		{name: "disabled", attempts: 0},
		{name: "unlimited", unlimited: true, ago: []time.Duration{time.Minute, time.Second}, eligible: true},
		{name: "0 of 1", attempts: 1, eligible: true},
		{name: "1 of 1", attempts: 1, ago: []time.Duration{time.Minute}},
		{name: "1 of 2", attempts: 2, ago: []time.Duration{time.Minute}, eligible: true},
		{name: "2 of 2", attempts: 2, ago: []time.Duration{2 * time.Minute, time.Minute}},
		{name: "3 of 2", attempts: 2, ago: []time.Duration{3 * time.Minute, 2 * time.Minute, time.Minute}},
		{name: "one just inside", attempts: 1, ago: []time.Duration{time.Hour - time.Nanosecond}},
		{name: "one at the interval", attempts: 1, ago: []time.Duration{time.Hour}, eligible: true},
		{name: "2 of 2, one outside", attempts: 2, ago: []time.Duration{2 * time.Hour, time.Minute}, eligible: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			policy := &ReschedulePolicy{
				Attempts: c.attempts, Interval: time.Hour, Unlimited: c.unlimited,
				Delay: 30 * time.Second, DelayFunction: "constant",
			}
			var events []*RescheduleEvent
			for _, ago := range c.ago {
				events = append(events, NewRescheduleEvent(now.Add(-ago).UnixNano(), "prev", "node", 30*time.Second))
			}
			a := reviewAlloc(policy, now, events...)
			at, eligible := a.NextRescheduleTime()
			must.Eq(t, c.eligible, eligible)
			must.Eq(t, c.eligible, a.RescheduleEligible(policy, now))
			if eligible {
				must.Eq(t, now.Add(30*time.Second), at)
			}
		})
	}
}

// Without a reschedule policy an allocation is not rescheduled, as in
// NextRescheduleTimeByTime and RescheduleEligible.
func TestAllocation_Review_NextRescheduleTimeNoPolicy(t *testing.T) {
	ci.Parallel(t)
	_, ok := reviewAlloc(nil, time.Now()).NextRescheduleTimeByTime(time.Now())
	must.False(t, ok)
	must.False(t, reviewAlloc(nil, time.Now()).RescheduleEligible(nil, time.Now()))

	defer func() {
		must.Nil(t, recover(), must.Sprint("NextRescheduleTime panics"))
	}()
	_, ok = reviewAlloc(nil, time.Now()).NextRescheduleTime()
	must.False(t, ok)
}

// The validation refuses a policy whose attempts do not fit into the
// interval, and says: "Set the interval to at least X". The policy with the
// interval X is accepted, and all its attempts are made when each allocation
// fails at once.
func TestReschedulePolicy_Review_RecommendedInterval(t *testing.T) {
	ci.Parallel(t)
	for _, function := range RescheduleDelayFunctions {
		for attempts := 1; attempts <= 12; attempts++ {
			policy := &ReschedulePolicy{
				Attempts: attempts, Interval: ReschedulePolicyMinInterval, DelayFunction: function,
				Delay: 30 * time.Second, MaxDelay: 10 * time.Minute,
			}
			ok, _, recommended := policy.viableAttempts()
			if ok {
				continue
			}
			policy.Interval = max(recommended, ReschedulePolicyMinInterval)
			what := must.Sprintf("%s with %d attempts, interval %v", function, attempts, policy.Interval)
			must.NoError(t, policy.Validate(), what)

			made, now := 0, time.Unix(1_700_000_000, 0).UTC()
			var events []*RescheduleEvent
			for ; made < attempts; made++ {
				a := reviewAlloc(policy, now, events...)
				at, ok := a.NextRescheduleTime()
				if !ok {
					break
				}
				events = append(events, NewRescheduleEvent(at.UnixNano(), "prev", "node", a.NextDelay()))
				now = at
			}
			must.Eq(t, attempts, made, what)
		}
	}
}

// expiry = the last change to unknown + max_client_disconnect (1 minute); an
// allocation is expired from that moment on.
func TestAllocation_Review_ExpiredTable(t *testing.T) {
	ci.Parallel(t)
	now := time.Now().UTC()
	state := func(value string, ago time.Duration) *AllocState {
		return &AllocState{Field: AllocStateFieldClientStatus, Value: value, Time: now.Add(-ago)}
	}
	unknown := func(ago time.Duration) *AllocState { return state(AllocClientStatusUnknown, ago) }
	cases := []struct {
		name    string
		max     *time.Duration
		status  string
		states  []*AllocState
		expired bool
	}{
		{name: "just now", max: pointer.Of(time.Minute), states: []*AllocState{unknown(0)}},
		{name: "1 ns before", max: pointer.Of(time.Minute), states: []*AllocState{unknown(time.Minute - 1)}},
		{name: "at the limit", max: pointer.Of(time.Minute), states: []*AllocState{unknown(time.Minute)}, expired: true},
		{name: "after it", max: pointer.Of(time.Minute), states: []*AllocState{unknown(time.Minute + 1)}, expired: true},
		{name: "0", max: pointer.Of(time.Duration(0)), states: []*AllocState{unknown(0)}, expired: true},
		{name: "not set", states: []*AllocState{unknown(time.Hour)}},
		{name: "no time of the change", max: pointer.Of(time.Minute)},
		{name: "not unknown", max: pointer.Of(time.Minute), status: AllocClientStatusRunning, states: []*AllocState{unknown(time.Hour)}},
		{name: "the last change counts", max: pointer.Of(time.Minute),
			states: []*AllocState{unknown(time.Hour), state(AllocClientStatusRunning, 30*time.Minute), unknown(time.Second)}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			a := reviewAlloc(nil, now)
			a.Job.TaskGroups[0].MaxClientDisconnect = c.max
			a.AllocStates = c.states
			a.ClientStatus = AllocClientStatusUnknown
			if c.status != "" {
				a.ClientStatus = c.status
			}
			must.Eq(t, c.expired, a.Expired(now))
		})
	}
}

// job-specification/group: with stop_after_client_disconnect = 90s the client
// waits 90 seconds and then gives the task its kill_timeout. The server
// replaces the allocation when both are over, and the 15 s that a killed process
// has for its end: 90 + 15 + 15 = 120 s after it was lost. The kill timeout is
// 5 s at least (the default), so 90 + 5 + 15 = 110 s.
func TestAllocation_Review_ClientStopTable(t *testing.T) {
	ci.Parallel(t)
	lost := time.Now().Add(-time.Second).UTC()
	for _, c := range []struct {
		kill []time.Duration
		want time.Duration
	}{
		{kill: []time.Duration{0}, want: 110 * time.Second},
		{kill: []time.Duration{5 * time.Second}, want: 110 * time.Second},
		{kill: []time.Duration{6 * time.Second}, want: 111 * time.Second},
		{kill: []time.Duration{15 * time.Second, 10 * time.Second}, want: 120 * time.Second},
	} {
		a := reviewAlloc(nil, lost)
		tg := a.Job.TaskGroups[0]
		tg.StopAfterClientDisconnect = pointer.Of(90 * time.Second)
		for i, k := range c.kill {
			tg.Tasks = append(tg.Tasks, &Task{Name: fmt.Sprintf("t%d", i), KillTimeout: k})
		}
		a.AllocStates = []*AllocState{{Field: AllocStateFieldClientStatus, Value: AllocClientStatusLost, Time: lost}}
		must.True(t, a.ShouldClientStop())
		must.Eq(t, lost.Add(c.want), a.WaitClientStop(), must.Sprintf("kill timeouts %v", c.kill))
	}

	// The client waits the shutdown_delay of the group and those of the tasks too, and stops
	// the leader first and the sidecars last. Each step has its own 15 s, and one without a
	// task to stop has none.
	const s = time.Second
	sidecar := &TaskLifecycleConfig{Hook: TaskLifecycleHookPrestart, Sidecar: true}
	poststop := &TaskLifecycleConfig{Hook: TaskLifecycleHookPoststop}
	for name, c := range map[string]struct {
		group time.Duration
		tasks []*Task
		want  time.Duration
	}{
		"group":                {20 * s, []*Task{{KillTimeout: 15 * s}}, 50 * s},
		"short":                {2 * s, []*Task{{KillTimeout: 1 * s}}, 20 * s},
		"same step":            {0, []*Task{{KillTimeout: 15 * s}, {ShutdownDelay: 12 * s, KillTimeout: 5 * s}}, 32 * s},
		"with a leader":        {0, []*Task{{KillTimeout: 15 * s, Leader: true}, {KillTimeout: 10 * s}}, 55 * s},
		"only a leader":        {0, []*Task{{KillTimeout: 15 * s, Leader: true}}, 30 * s},
		"with a poststop task": {0, []*Task{{KillTimeout: 15 * s, Leader: true}, {KillTimeout: 5 * s, Lifecycle: poststop}}, 35 * s},
		"all steps":            {0, []*Task{{KillTimeout: 5 * s, Leader: true}, {KillTimeout: 5 * s}, {KillTimeout: 5 * s, Lifecycle: sidecar}}, 60 * s},
		"with a sidecar": {3 * s, []*Task{{ShutdownDelay: 4 * s, KillTimeout: 15 * s},
			{ShutdownDelay: 5 * s, KillTimeout: 10 * s, Lifecycle: sidecar}}, 67 * s},
	} {
		a := reviewAlloc(nil, lost)
		tg := a.Job.TaskGroups[0]
		tg.StopAfterClientDisconnect, tg.ShutdownDelay, tg.Tasks = pointer.Of(90*s), &c.group, c.tasks
		a.AllocStates = []*AllocState{{Field: AllocStateFieldClientStatus, Value: AllocClientStatusLost, Time: lost}}
		must.Eq(t, lost.Add(90*s+c.want), a.WaitClientStop(), must.Sprint(name))
	}

	a := reviewAlloc(nil, lost)
	must.False(t, a.ShouldClientStop(), must.Sprint("not set"))
	a.Job.TaskGroups[0].StopAfterClientDisconnect = pointer.Of(time.Duration(0))
	must.False(t, a.ShouldClientStop(), must.Sprint("0"))
}

// For every policy that the validation accepts and every history that the
// policy itself made, a delay is at least delay, and at most max_delay for
// the functions that have one. The seed is printed on a failure.
func TestAllocation_Review_DelayBounds(t *testing.T) {
	ci.Parallel(t)
	const firstSeed = 20261222
	for run := range int64(3000) {
		seed := firstSeed + run
		rng := rand.New(rand.NewSource(seed))
		delay := ReschedulePolicyMinDelay + time.Duration(rng.Int63n(int64(time.Hour)))
		policy := &ReschedulePolicy{
			Unlimited: true, Delay: delay, MaxDelay: delay + time.Duration(rng.Int63n(int64(1000*time.Hour))),
			DelayFunction: RescheduleDelayFunctions[rng.Intn(len(RescheduleDelayFunctions))],
		}
		must.NoError(t, policy.Validate())
		for i, d := range reviewDelays(policy, 100, time.Duration(rng.Int63n(int64(4*delay)))) {
			must.GreaterEq(t, policy.Delay, d, must.Sprintf("seed %d, delay %d of %+v", seed, i, policy))
			if policy.DelayFunction != "constant" {
				must.LessEq(t, policy.MaxDelay, d, must.Sprintf("seed %d, delay %d of %+v", seed, i, policy))
			}
		}
	}
}

// The name of an allocation gives its index back, up to the largest count.
func TestAllocation_Review_IndexOfName(t *testing.T) {
	ci.Parallel(t)
	for _, index := range []uint{0, 1, 9, 10, 99_999, 1<<31 - 1} {
		for _, job := range []string{"j", "job[1]", "a.b"} {
			must.Eq(t, index, AllocIndexFromName(AllocName(job, "web", index), job, "web"))
		}
	}
	must.Eq(t, 0, AllocIndexFromName("", "job", "web"))
}

// max_delay is 1 hour, and the last delay was 1 hour. The allocation ran for 30 days until
// its client was disconnected. After a run longer than max_delay the delays start at delay
// again, so it is rescheduled 30 seconds after that. The servers wrote it last when it
// became healthy, soon after its start. A task that runs before the others ended then too.
func TestAllocation_Review_DelayResetOfDisconnected(t *testing.T) {
	ci.Parallel(t)
	policy := &ReschedulePolicy{Delay: 30 * time.Second, DelayFunction: "exponential", MaxDelay: time.Hour, Unlimited: true}
	start := time.Unix(1_700_000_000, 0).UTC()
	gone := start.Add(30 * 24 * time.Hour)
	for name, prestart := range map[string]bool{"one task": false, "prestart task": true} {
		for _, unknown := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, unknown %v", name, unknown), func(t *testing.T) {
				a := reviewAlloc(policy, start, NewRescheduleEvent(start.UnixNano(), "prev", "node", time.Hour))
				a.ClientStatus, a.ModifyTime = AllocClientStatusRunning, start.Add(time.Minute).UnixNano()
				a.TaskStates = map[string]*TaskState{"web": {State: TaskStateRunning, StartedAt: start}}
				if prestart {
					a.TaskStates["init"] = &TaskState{State: TaskStateDead, StartedAt: start, FinishedAt: start.Add(time.Second)}
				}
				if unknown {
					a.ClientStatus, a.ModifyTime = AllocClientStatusUnknown, gone.UnixNano()
					a.AllocStates = []*AllocState{{Field: AllocStateFieldClientStatus, Value: AllocClientStatusUnknown, Time: gone}}
				}
				at, eligible := a.NextRescheduleTimeByTime(gone)
				must.True(t, eligible)
				must.Eq(t, 30*time.Second, at.Sub(gone))
			})
		}
	}
}
