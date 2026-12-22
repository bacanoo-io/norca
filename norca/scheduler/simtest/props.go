// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package simtest

import (
	"fmt"
	"math"
	"math/big"
	"math/rand/v2"
	"slices"
	"testing"
)

// The helpers of this file check one function or formula. Each stands for one
// of the properties of the review plan. P7 is check.Overcommit, P8 is part of
// every plan of a simulation, and P9 is check.Settled.

// DefaultTimes is how often a result is calculated for P1 and P2. Go starts the
// walk of a map at a random place, so a result that depends on the order of only
// two elements comes out the same in all runs with a chance of 2^-99.
const DefaultTimes = 100

// Deterministic checks P1: run gives the same result every time.
func Deterministic(t testing.TB, run func() string) {
	t.Helper()
	first := run()
	for i := range DefaultTimes - 1 {
		if got := run(); got != first {
			t.Errorf("P1: run %d gives another result:\n  %s\n  %s", i+2, first, got)
			return
		}
	}
}

// OrderFree checks P2: run gives the same result for the items in any order. It
// gets a copy that it may change.
func OrderFree[T any](t testing.TB, seed uint64, items []T, run func([]T) string) {
	t.Helper()
	rng := rand.New(rand.NewPCG(seed, 0x0de5))
	first := run(slices.Clone(items))
	order := make([]int, len(items))
	for i := range order {
		order[i] = i
	}
	for range DefaultTimes - 1 {
		rng.Shuffle(len(order), func(i, j int) { order[i], order[j] = order[j], order[i] })
		mixed := make([]T, len(items))
		for i, at := range order {
			mixed[i] = items[at]
		}
		if got := run(mixed); got != first {
			t.Errorf("P2: seed %d: the order %v gives another result:\n  %s\n  %s", seed, order, first, got)
			return
		}
	}
}

// Conserved checks P3 for things that are added and taken away in any order: at
// the end the state is what it was at the start. add must return how to take the
// item away again.
func Conserved[T any](t testing.TB, seed uint64, items []T, state func() string, add func(T) (remove func())) {
	t.Helper()
	rng := rand.New(rand.NewPCG(seed, 0xadd))
	before := state()
	var removes []func()
	take := func() {
		i := rng.IntN(len(removes))
		removes[i]()
		removes = slices.Delete(removes, i, i+1)
	}
	for _, item := range items {
		removes = append(removes, add(item))
		if rng.IntN(3) == 0 {
			take()
		}
	}
	for len(removes) > 0 {
		take()
	}
	if after := state(); after != before {
		t.Errorf("P3: seed %d: after everything was taken away again:\n  before %s\n  after  %s", seed, before, after)
	}
}

// SumOfParts checks the other half of P3: the stored totals equal those that
// are counted again from the parts. A missing entry is 0.
func SumOfParts[K comparable](t testing.TB, stored, counted map[K]int64) {
	t.Helper()
	for k, want := range counted {
		if stored[k] != want {
			t.Errorf("P3: %v: %d is stored, the parts add up to %d", k, stored[k], want)
		}
	}
	for k, got := range stored {
		if _, ok := counted[k]; !ok && got != 0 {
			t.Errorf("P3: %v: %d is stored, there are no parts", k, got)
		}
	}
}

// Finite checks P4: the value is a number of the range, both ends included.
func Finite(t testing.TB, what string, value, lo, hi float64) {
	t.Helper()
	if !finite(value) || value < lo || value > hi {
		t.Errorf("P4: %s is %v, the range is [%v, %v]", what, value, lo, hi)
	}
}

// Integer is any integer type.
type Integer interface {
	~int | ~int8 | ~int16 | ~int32 | ~int64 | ~uint | ~uint8 | ~uint16 | ~uint32 | ~uint64
}

func bigInt[T Integer](v T) *big.Int {
	if v < 0 {
		return big.NewInt(int64(v))
	}
	return new(big.Int).SetUint64(uint64(v))
}

// NoWrap checks P5: got equals the sum of the terms, calculated without a limit
// of size. A term that is taken away is given as Neg.
func NoWrap[T Integer](t testing.TB, what string, got T, terms ...*big.Int) {
	t.Helper()
	want := new(big.Int)
	for _, term := range terms {
		want.Add(want, term)
	}
	if bigInt(got).Cmp(want) != 0 {
		t.Errorf("P5: %s is %d, it should be %s", what, got, want)
	}
}

// Pos is a term of NoWrap that is added.
func Pos[T Integer](v T) *big.Int { return bigInt(v) }

// Neg is a term of NoWrap that is taken away.
func Neg[T Integer](v T) *big.Int { return new(big.Int).Neg(bigInt(v)) }

// Monotone checks P6: along the inputs, which the caller gives in their order,
// the value never falls. A caller that wants "never rises" returns the negative
// value. NaN fails.
func Monotone[T any](t testing.TB, inputs []T, value func(T) float64) {
	t.Helper()
	last := math.Inf(-1)
	for i, in := range inputs {
		v := value(in)
		if math.IsNaN(v) || v < last {
			t.Errorf("P6: %+v gives %v, after %v for %+v", in, v, last, inputs[max(i-1, 0)])
		}
		last = v
	}
}

// NoLeftover checks P10: a thing that was used for other inputs before gives the
// same result for an input as a fresh one. It tries every pair of inputs.
func NoLeftover[R, I any](t testing.TB, fresh func() R, inputs []I, use func(R, I) string) {
	t.Helper()
	for i, in := range inputs {
		want := use(fresh(), in)
		for j, before := range inputs {
			r := fresh()
			use(r, before)
			if got := use(r, in); got != want {
				t.Errorf("P10: input %d after input %d gives another result:\n  alone %s\n  after %s", i, j, want, got)
				return
			}
		}
	}
}

// Seeds runs f for the seeds 0 to n-1, each as a test of its own that names the
// seed.
func Seeds(t *testing.T, n int, f func(t *testing.T, seed uint64)) {
	t.Helper()
	for seed := range uint64(n) {
		t.Run(fmt.Sprintf("seed=%d", seed), func(t *testing.T) { f(t, seed) })
	}
}
