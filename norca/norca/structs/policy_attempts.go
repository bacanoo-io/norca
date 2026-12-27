// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"errors"
	"fmt"
	"math"
	"time"
)

// attemptsTime returns the time that the attempts take with the delay before
// each of them. It stops at the largest duration.
func attemptsTime(attempts int, delay time.Duration) time.Duration {
	if attempts <= 0 || delay <= 0 {
		return 0
	}
	if int64(attempts) > math.MaxInt64/int64(delay) {
		return math.MaxInt64
	}
	return time.Duration(attempts) * delay
}

// addDuration returns the sum of two durations that are not negative. It stops
// at the largest duration.
func addDuration(a, b time.Duration) time.Duration {
	if a > math.MaxInt64-b {
		return math.MaxInt64
	}
	return a + b
}

// viableAttempts returns whether all attempts of the policy fit into its
// interval, how many do when not all of them fit, and the interval that they
// need. The delay and the ceiling must be valid.
//
// The attempts are the submitter's number and have no limit, so they are not
// gone through one by one: the delay grows to its ceiling in a few steps, and
// from there on each attempt takes max_delay.
func (r *ReschedulePolicy) viableAttempts() (bool, int, time.Duration) {
	var counted, possible int // attempts, and those of them within the interval
	var needed time.Duration  // when the last counted attempt is made
	count := func(at time.Duration) {
		needed = at
		counted++
		if at <= r.Interval {
			possible++
		}
	}

	step := r.MaxDelay
	switch r.DelayFunction {
	case "constant":
		step = r.Delay
	case "exponential":
		for next := r.Delay; counted < r.Attempts; next *= 2 {
			count(next)
			if next > r.MaxDelay-next {
				break // twice the delay is above the ceiling
			}
		}
	case "fibonacci":
		last, next := time.Duration(0), r.Delay
		for counted < r.Attempts {
			count(next)
			if last > r.MaxDelay-next {
				if counted < r.Attempts {
					count(r.MaxDelay) // the sum of the two is above the ceiling
				}
				break
			}
			last, next = next, last+next
		}
	default:
		return false, 0, 0
	}

	if rest := r.Attempts - counted; rest > 0 {
		if needed <= r.Interval {
			possible += int(min(int64(rest), int64((r.Interval-needed)/step)))
		}
		needed = addDuration(needed, attemptsTime(rest, step))
	}
	return needed <= r.Interval, possible, needed
}

// validateSigns refuses negative numbers. The policy of a task is checked for
// them too, which has no other validation: a client can't wait for a
// negative time.
func (r *RestartPolicy) validateSigns() error {
	var errs []error
	if r.Attempts < 0 {
		errs = append(errs, fmt.Errorf("Attempts of the restart policy can't be negative (got %d)", r.Attempts))
	}
	if r.Delay < 0 {
		errs = append(errs, fmt.Errorf("Delay of the restart policy can't be negative (got %v)", r.Delay))
	}
	return errors.Join(errs...)
}
