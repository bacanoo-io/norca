// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package simtest

import (
	"cmp"
	"encoding/json"
	"maps"
	"slices"
	"time"
)

// Shrink makes a failing scenario smaller as long as it still fails.
type Shrink struct {
	Runner *Runner

	// Fails says whether a run shows what is looked for. Compare the kind of the
	// violation at least: a smaller scenario often breaks another rule.
	Fails func(Report) bool

	// Tries is how often a scenario may run without failing before it
	// counts as good. A defect that depends on the order of a map needs
	// more than one try.
	Tries int

	// Budget is the largest number of runs.
	Budget int

	// Until ends the search too, if it is set.
	Until time.Time
}

// OfKind returns a function for Shrink.Fails that compares the rule and the check.
func OfKind(kind string) func(Report) bool {
	return func(r Report) bool { return r.Has(kind) }
}

// OfFinding returns a function for Shrink.Fails that asks for a violation the open
// finding explains. The finding has to be one of Config.Known: one kind of violation can
// have several causes, and only a running simulation can tell which one is at work.
func OfFinding(id string) func(Report) bool {
	return func(r Report) bool { return r.Known[id] > 0 }
}

func (s *Shrink) fails(sc Scenario) bool {
	for range max(s.Tries, 1) {
		if !s.Until.IsZero() && time.Now().After(s.Until) {
			s.Budget = 0
		}
		if s.Budget <= 0 {
			return false
		}
		s.Budget--
		if s.Fails(s.Runner.Run(sc)) {
			return true
		}
	}
	return false
}

// Run returns the smallest scenario it found: first whole events go, then
// parts of the nodes and jobs, until nothing more can go.
func (s *Shrink) Run(sc Scenario) Scenario {
	for {
		size := weight(sc)
		sc = s.events(sc)
		sc = s.parts(sc)
		if weight(sc) == size || s.Budget <= 0 {
			return sc
		}
	}
}

// weight is a measure of the size: the length of the JSON.
func weight(sc Scenario) int {
	data, _ := json.Marshal(sc)
	return len(data)
}

// events drops runs of events, long ones first.
func (s *Shrink) events(sc Scenario) Scenario {
	for size := len(sc.Events) / 2; size > 0; size /= 2 {
		for at := 0; at+size <= len(sc.Events); {
			try := sc
			try.Events = slices.Concat(sc.Events[:at], sc.Events[at+size:])
			if s.fails(try) {
				sc = try
			} else {
				at += size
			}
		}
	}
	return sc
}

// parts makes the cluster and each event smaller.
func (s *Shrink) parts(sc Scenario) Scenario {
	sc.Cluster = reduce(sc.Cluster, func(c ClusterSpec) bool {
		try := sc
		try.Cluster = c
		return s.fails(try)
	})
	for i := range sc.Events {
		sc.Events = slices.Clone(sc.Events)
		sc.Events[i] = reduce(sc.Events[i], func(e Event) bool {
			if n := e.Node; n != nil && min(n.CPU, n.MemoryMB, n.DiskMB) <= 0 {
				return false // there is no such node
			}
			try := sc
			try.Events = slices.Clone(sc.Events)
			try.Events[i] = e
			return s.fails(try)
		})
	}
	return sc
}

// reduce drops fields and elements of a plain value, and lowers its numbers,
// as long as keep accepts the result. It works on the JSON of the value, so it
// needs to know nothing about the type.
func reduce[T any](value T, keep func(T) bool) T {
	var tree any
	mustJSON(value, &tree)
	for changed := true; changed; {
		changed = false
		for _, next := range smaller(tree) {
			var try T
			data, err := json.Marshal(next)
			if err != nil || json.Unmarshal(data, &try) != nil {
				continue
			}
			if keep(try) {
				tree, value, changed = next, try, true
				break
			}
		}
	}
	return value
}

// smaller returns the trees that are one step smaller than the tree, the
// largest steps first.
func smaller(tree any) []any {
	var out []any
	switch v := tree.(type) {
	case map[string]any:
		for _, k := range sortedKeys(v) {
			if v[k] == nil || v[k] == "" || v[k] == 0.0 || v[k] == false || k == "Kind" || k == "Name" {
				continue
			}
			less := maps.Clone(v)
			delete(less, k)
			out = append(out, less)
		}
		for _, k := range sortedKeys(v) {
			for _, next := range smaller(v[k]) {
				less := maps.Clone(v)
				less[k] = next
				out = append(out, less)
			}
		}
	case []any:
		for i := range v {
			out = append(out, slices.Concat(v[:i], v[i+1:]))
		}
		for i := range v {
			for _, next := range smaller(v[i]) {
				less := slices.Clone(v)
				less[i] = next
				out = append(out, less)
			}
		}
	case float64:
		for _, next := range []float64{1, float64(int(v / 2)), v - 1} {
			if next > 0 && next < v {
				out = append(out, next)
			}
		}
	}
	return slices.CompactFunc(out, func(a, b any) bool {
		x, xok := a.(float64)
		y, yok := b.(float64)
		return xok && yok && cmp.Compare(x, y) == 0
	})
}
