// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"math"
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
)

// attemptDelays returns, attempt by attempt, how long after the first failure
// each attempt of the policy is made, as the validation counts it.
func attemptDelays(r *ReschedulePolicy) []time.Duration {
	var at []time.Duration
	switch r.DelayFunction {
	case "constant":
		for i := 1; i <= r.Attempts; i++ {
			at = append(at, time.Duration(i)*r.Delay)
		}
	case "exponential":
		var last time.Duration
		for i := 0; i < r.Attempts; i++ {
			if i > 20 || r.Delay<<i > r.MaxDelay { // 5 s << 20 is two months
				last += r.MaxDelay
			} else {
				last = r.Delay << i
			}
			at = append(at, last)
		}
	case "fibonacci":
		at = append(at, r.Delay, r.Delay)
		ceiling := false
		for i := 2; i < r.Attempts; i++ {
			next := at[i-1] + at[i-2]
			if ceiling {
				next = at[i-1] + r.MaxDelay
			} else if next > r.MaxDelay {
				next, ceiling = r.MaxDelay, true
			}
			at = append(at, next)
		}
	}
	return at
}

// The number of the attempts that fit and the recommended interval are those
// that counting the attempts one by one gives.
func TestReschedulePolicy_viableAttempts_AsCounted(t *testing.T) {
	ci.Parallel(t)

	for _, function := range RescheduleDelayFunctions {
		for attempts := 1; attempts <= 40; attempts++ {
			for _, delay := range []time.Duration{5 * time.Second, 7 * time.Second, 30 * time.Second} {
				for _, maxDelay := range []time.Duration{delay, 31 * time.Second, time.Minute, time.Hour, 24 * time.Hour} {
					for _, interval := range []time.Duration{15 * time.Second, time.Minute, 10 * time.Minute, time.Hour, 24 * time.Hour} {
						policy := &ReschedulePolicy{Attempts: attempts, Interval: interval,
							DelayFunction: function, Delay: delay, MaxDelay: maxDelay}
						at := attemptDelays(policy)
						last := at[len(at)-1]
						fit := 0
						for _, a := range at {
							if a <= interval {
								fit++
							}
						}
						ok, possible, recommended := policy.viableAttempts()
						what := must.Sprintf("%+v", policy)
						must.Eq(t, last <= interval, ok, what)
						must.Eq(t, last, recommended, what)
						if !ok {
							must.Eq(t, fit, possible, what)
						}
					}
				}
			}
		}
	}
}

// The validation takes no longer for many attempts than for a few.
func TestReschedulePolicy_Validate_ManyAttempts(t *testing.T) {
	ci.Parallel(t)

	for _, function := range RescheduleDelayFunctions {
		for _, attempts := range []int{1e9, 1e15, math.MaxInt} {
			policy := &ReschedulePolicy{Attempts: attempts, Interval: time.Hour, DelayFunction: function,
				Delay: 30 * time.Second, MaxDelay: 10 * time.Minute}
			done := make(chan error, 1)
			go func() { done <- policy.Validate() }()
			select {
			case err := <-done:
				must.ErrorContains(t, err, "Norca can only make", must.Sprintf("%s, %d attempts", function, attempts))
			case <-time.After(10 * time.Second):
				t.Fatalf("the validation of %d attempts with %q takes longer than 10 s", attempts, function)
			}
		}
	}
}

func TestReschedulePolicy_Validate_LongDelays(t *testing.T) {
	ci.Parallel(t)

	for _, function := range RescheduleDelayFunctions {
		policy := &ReschedulePolicy{Attempts: 5, Interval: time.Hour, DelayFunction: function,
			Delay: math.MaxInt64 / 2, MaxDelay: math.MaxInt64}
		must.ErrorContains(t, policy.Validate(), "Norca can only make 0 attempts", must.Sprint(function))
	}
}

func TestRestartPolicy_Validate_Negative(t *testing.T) {
	ci.Parallel(t)

	policy := func(change func(*RestartPolicy)) *RestartPolicy {
		p := &RestartPolicy{Attempts: 2, Interval: time.Minute, Delay: time.Second, Mode: RestartPolicyModeFail}
		change(p)
		return p
	}
	delay := policy(func(p *RestartPolicy) { p.Delay = -time.Second })
	attempts := policy(func(p *RestartPolicy) { p.Attempts = -1 })
	must.ErrorContains(t, delay.Validate(), "Delay of the restart policy can't be negative (got -1s)")
	must.ErrorContains(t, attempts.Validate(), "Attempts of the restart policy can't be negative (got -1)")
	must.ErrorContains(t, policy(func(p *RestartPolicy) { p.Attempts = math.MaxInt }).Validate(), "can't restart a task")
	must.NoError(t, policy(func(p *RestartPolicy) { p.Attempts, p.Delay = 0, 0 }).Validate())

	// The policy of a task is refused too.
	tg := &TaskGroup{Name: "web", EphemeralDisk: DefaultEphemeralDisk()}
	task := &Task{Name: "web", Driver: "exec", Resources: DefaultResources(), LogConfig: DefaultLogConfig()}
	must.NoError(t, task.Validate(JobTypeService, tg))
	task.RestartPolicy = delay
	must.ErrorContains(t, task.Validate(JobTypeService, tg), "Delay of the restart policy can't be negative")
	task.RestartPolicy = attempts
	must.ErrorContains(t, task.Validate(JobTypeService, tg), "Attempts of the restart policy can't be negative")
}

// A task may have a restart policy of its own. It has the rules of that of the
// group: with an interval of zero each failure starts a new interval, and the
// task is started again without an end.
func TestTask_Validate_RestartPolicy(t *testing.T) {
	ci.Parallel(t)

	tg := &TaskGroup{Name: "web", EphemeralDisk: DefaultEphemeralDisk()}
	for name, tc := range map[string]struct {
		policy RestartPolicy
		err    string
	}{
		"delay":              {RestartPolicy{Attempts: 2, Interval: time.Minute, Delay: time.Second, Mode: RestartPolicyModeDelay}, ""},
		"no restart":         {RestartPolicy{Attempts: 0, Interval: time.Minute, Mode: RestartPolicyModeFail}, ""},
		"unknown mode":       {RestartPolicy{Attempts: 2, Interval: time.Minute, Mode: "later"}, `Unsupported restart mode: "later"`},
		"no interval":        {RestartPolicy{Attempts: 1, Mode: RestartPolicyModeDelay}, "Interval can not be less than 5s"},
		"delay, no attempts": {RestartPolicy{Attempts: 0, Interval: time.Minute, Mode: RestartPolicyModeDelay}, "is ambiguous"},
		"long delay":         {RestartPolicy{Attempts: 10, Interval: time.Minute, Delay: time.Minute, Mode: RestartPolicyModeFail}, "can't restart a task 10 times"},
	} {
		t.Run(name, func(t *testing.T) {
			task := &Task{Name: "web", Driver: "exec", Resources: DefaultResources(), LogConfig: DefaultLogConfig(), RestartPolicy: &tc.policy}
			err := task.Validate(JobTypeService, tg)
			if tc.err == "" {
				must.NoError(t, err)
				return
			}
			must.ErrorContains(t, err, tc.err)
		})
	}
}
