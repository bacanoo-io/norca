// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package rebalancer

import "cmp"

// maxUnitChecks is how many scheduler checks a pass may start candidates of one
// unit with.
//
// The time of a check depends on the group. With 1000 nodes it is about 25 us
// for a plain group, 150 us with a spread over the node name and 200 us with a
// distinct_property on the node name too, because every check looks at all
// values of the property. So the checks of a unit take from about 3 s to about
// 20 s.
const maxUnitChecks = 100000

// maxPassChecks is how many scheduler checks one pass starts candidates with,
// over all its units: those of two units at their limit, however many units the
// region has. It is more than maxUnitChecks, so a single large unit never keeps
// the others from their turn.
//
// With 5000 nodes in 5 units a pass takes about 2 s when every unit has a plan,
// about 8 s when the scheduler refuses every candidate, and about 30 s when the
// groups have a spread over the 1000 nodes of their unit too. With all nodes in
// one unit, which stops at maxUnitChecks, it takes about 5 s with every candidate
// refused, for 5000 nodes as for 10000 (BenchmarkReconcile_LargeRegion).
//
// The supervision of the running drains waits for the pass that long. A manual
// move and a loss of leadership do not: they stop the planning (planContext has
// the limit for moves).
const maxPassChecks = 200000

// beginChecks is how many checks of the budget the start of the checks of an
// allocation, or of one more allocation of a group, counts as. With colocate or
// separate rules, Simulation.Begin looks through the allocations the rules may
// select: about 4 ms with 5000 allocations, against about 25 us for a check of a
// plain group. So the budget bounds the time of a pass with such rules too, and a
// candidate refused before its first check is not free.
//
// The score where the allocation runs now (Simulation.Current) counts the same.
// For the first allocation of a node it is one check, but after an earlier move
// it starts the checks again, on the state without the moves, and takes as long.
//
// Without rules each takes at most about 50 us and this counts too much. That matters
// in a small unit: with 10 targets an allocation costs 210 checks instead of
// 10, so the budget ends after about 480 allocations, in much less time than a
// full budget takes otherwise. The candidates after that have their turn in the
// next passes (Planner.Last).
const beginChecks = 100

// allocsPerCheck is how many allocations of the job of a blocked work count as one
// more check when the checks of the work start (Simulation.BeginGroup). The
// reconciler looks at all of them, and takes about 9 ms for 1000 allocations of an
// older version, as long as 350 checks of a plain group. For allocations of the
// current version it is less, and this counts too much.
const allocsPerCheck = 4

// groupChecks is what the start of the checks of w counts as.
func groupChecks(w *BlockedWork) int { return beginChecks + w.Allocs/allocsPerCheck }

// comparesPerCheck is how many targets, looked at by CPU and memory only, count as
// one check. Such a look takes about 5 ns, and in a crowded unit there is one for
// each allocation and node: with 10000 nodes of 10 allocations, 100000 for a
// candidate.
const comparesPerCheck = 4000

// The skips of a candidate that waits for a later pass, all with
// KindSimulationLimit.
const (
	reasonUnitLimit = "not simulated: the unit reached its limit of scheduler checks"
	reasonPassLimit = "not simulated: the scheduler checks of the pass are used up"

	// reasonTurnWaits is about Planner.HoldLast: checks may be left.
	reasonTurnWaits = "not simulated again: the other units have their turn first"

	// laterPass follows the first two in the skip of a node.
	laterPass = "; a later pass simulates the node, and norca operator rebalancer move -dry-run does it now"
)

// Budget counts the scheduler checks of one pass against its two limits: that
// of each unit and that of all units together. All checks a pass plans with
// count here, and the looks at CPU and memory only by comparesPerCheck. A candidate
// starts only while neither limit is reached, and then finishes, so a unit and a pass
// can go over by one candidate.
//
// With TriggerBlocked a unit first checks which work waits for room: for each of
// up to maxUnitWork works a groupChecks, and a check on every node of the unit with
// the CPU and memory of the work free, and on every node drained for other work.
// That starts under the same rule, and the first candidate always follows it, so
// that the unit gets on however large it is. The nodes of other units are checked
// too, once for each work, but only while a limit is not reached and at most
// maxElsewhereChecks in a pass (freeRoom).
// So a unit that starts right below the limit of the pass goes over it by all of
// that and one candidate: with 1000 nodes and 10 works of small jobs, by 11000
// checks and the candidate, about 5 % of maxPassChecks.
type Budget struct {
	unitLimit, passLimit int

	// unit are the checks of the unit since startUnit, pass those of all.
	unit, pass int
}

// newBudget returns the unused budget of a pass; a limit of 0 is maxUnitChecks
// or maxPassChecks.
func newBudget(unitLimit, passLimit int) *Budget {
	return &Budget{unitLimit: cmp.Or(unitLimit, maxUnitChecks), passLimit: cmp.Or(passLimit, maxPassChecks)}
}

// startUnit begins the checks of another unit.
func (b *Budget) startUnit() { b.unit = 0 }

// spend counts checks of the unit.
func (b *Budget) spend(checks int) {
	b.unit += checks
	b.pass += checks
}

// spendCompared counts the targets that u was compared with since the last call.
func (b *Budget) spendCompared(u *workingUnit) {
	b.spend(u.compared / comparesPerCheck)
	u.compared %= comparesPerCheck
}

// unitReached returns whether the unit had all the checks a unit may have,
// whatever is left of the pass.
func (b *Budget) unitReached() bool { return b.unit >= b.unitLimit }

// refusal returns the refusal of a further candidate of the unit, the zero
// value while it may start.
func (b *Budget) refusal() Refusal {
	switch {
	case b.unitReached():
		return Refusal{KindSimulationLimit, reasonUnitLimit}
	case b.pass >= b.passLimit:
		return Refusal{KindSimulationLimit, reasonPassLimit}
	}
	return Refusal{}
}
