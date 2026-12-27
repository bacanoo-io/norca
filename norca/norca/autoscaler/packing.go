// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import (
	"strings"

	"github.com/bacanoo-io/norca/norca/helper/regexplimit"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// Unplaced is the demand of one task group of a blocked evaluation: Count
// allocations of the same size that the scheduler could not place.
type Unplaced struct {
	Namespace string
	Job       string
	Group     string
	Count     int

	// JobIndex is the JobModifyIndex of the job the work is of: a change of
	// the job is new work for node scaling (stuck work, review finding
	// ASC-1).
	JobIndex uint64

	// IneligibleGroups are the node groups every node of which the
	// scheduler found ineligible for the work (its computed class failed a
	// check): a new node of such a group would fail it too, so the work does
	// not grow them (review finding ASC-1).
	IneligibleGroups []string

	// EvalID is the blocked evaluation the demand comes from.
	EvalID string

	// Datacenters are the datacenters of the job as it names them: names
	// and patterns ("*", "dc-*"). A node group of a datacenter that matches
	// can take the work also when the datacenter has no node yet, which the
	// datacenters the work is reported in (those with nodes) do not tell.
	Datacenters []string

	// The size of one allocation: CPU in MHz, memory and disk in MB.
	CPU, Memory, Disk float64

	// Asks is a short sum of what else the work asks of a node (AsksOf).
	Asks string

	// Cores are the cores one allocation reserves (resources.cores). They
	// are not in CPU: a group counts them with the MHz of a core of its
	// nodes (review finding ASC-5).
	Cores int

	// Spread is the spread of the task group over the datacenters, nil if
	// it has none. PreferredDatacenters are the datacenters the job or the
	// group has an affinity for (a positive weight on ${node.datacenter}).
	// Node groups of the datacenters the job wants are grown first.
	Spread               *DatacenterSpread
	PreferredDatacenters []string

	// Distinct are the distinct_property constraints the allocations are
	// under. Unverifiable is the text of a constraint on a property of the
	// new node that cannot be known ahead of time; the work then waits.
	Distinct     []DistinctProperty
	Unverifiable string

	// NoNewNode says of unverifiable work that no new node takes it, whatever the
	// node is made of. The first node of a group is not added for it either.
	NoNewNode bool

	// Classes are the constraints on ${node.class}: a node group helps only if
	// the class of its nodes passes all of them.
	Classes []ClassConstraint

	// Devices is the task group of the work when it asks for devices, nil
	// otherwise: how many allocations the devices of a node are enough for is
	// counted as the scheduler counts it.
	Devices *structs.TaskGroup

	// Exclusive names what a node can have once only and each allocation of
	// the work takes (ExclusiveKeys). Two allocations share a node when they
	// have none of it in common.
	Exclusive []string
}

// DistinctProperty is a distinct_property constraint: at most Limit
// allocations of the job (or group) may have the same value of Target. Used
// counts the live allocations by value. OfJob says that the constraint is that
// of the job, so the allocations of all its groups count.
type DistinctProperty struct {
	Target string
	Limit  int
	Used   map[string]int
	OfJob  bool
}

// value returns what a new node of the group has for the property, and false when that
// is not known.
func (d DistinctProperty) value(g NodeGroupKey) (string, bool) {
	switch d.Target {
	case "${node.datacenter}":
		return g.Datacenter, true
	case "${node.pool}":
		return g.Pool, true
	}
	return "", false
}

// ClassConstraint is a constraint on the class of a node.
type ClassConstraint struct {
	Operand string
	Value   string
}

// ClassConstraintSupported reports whether a constraint on the node class can
// be checked against the class of a node group: the scheduler's operand is one
// that check knows and the value is a literal, not the property of a node.
func ClassConstraintSupported(operand, value string) bool {
	if strings.Contains(value, "${") {
		return false
	}
	_, known := ClassConstraint{Operand: operand, Value: value}.check("")
	return known
}

// classAllowed reports whether a node class passes all the constraints.
func classAllowed(cs []ClassConstraint, class string) bool {
	for _, c := range cs {
		if ok, _ := c.check(class); !ok {
			return false
		}
	}
	return true
}

// check reports whether a node class passes the constraint, as the scheduler
// checks it: the class of a node is always set (it may be empty), and a set
// operand reads the class as a list separated by commas. known is false for an
// operand it does not handle.
func (c ClassConstraint) check(class string) (ok, known bool) {
	switch c.Operand {
	case "=", "==", "is":
		return class == c.Value, true
	case "!=", "not":
		return class != c.Value, true
	case structs.ConstraintRegex:
		re, err := regexplimit.Compile(c.Value)
		return err == nil && re.MatchString(class), true
	case structs.ConstraintSetContains, structs.ConstraintSetContainsAll:
		have := splitSet(class)
		for v := range splitSet(c.Value) {
			if !have[v] {
				return false, true
			}
		}
		return true, true
	case structs.ConstraintSetContainsAny:
		have := splitSet(class)
		for v := range splitSet(c.Value) {
			if have[v] {
				return true, true
			}
		}
		return false, true
	case structs.ConstraintAttributeIsSet:
		return true, true
	case structs.ConstraintAttributeIsNotSet:
		return false, true
	}
	return false, false
}

// splitSet reads a list separated by commas, as the set operands of the
// scheduler do.
func splitSet(s string) map[string]bool {
	out := map[string]bool{}
	for v := range strings.SplitSeq(s, ",") {
		out[strings.TrimSpace(v)] = true
	}
	return out
}

// NodeGroupKey is what a new node of a node group would be: its node pool,
// datacenter and node class.
type NodeGroupKey struct {
	Pool, Datacenter, Class string
}

// NodeSize is the allocatable size of one node of a node group.
type NodeSize struct {
	CPU, Memory, Disk float64
}

// fits reports whether an allocation of the demand fits a node of size n.
func (u Unplaced) fits(n NodeSize) bool {
	return u.CPU <= n.CPU && u.Memory <= n.Memory && u.Disk <= n.Disk
}

// Restrict returns the part of the demand that a new node of the group could
// take, and false when there is none. A distinct_property constraint on the
// datacenter or the node pool is checked against the value the new node would
// have: when the allocations that are already there use up the limit of that
// value, a node of this group does not help (the node must go to a group with
// another value), and otherwise the count is capped at what is left. A
// constraint on anything else is not known about a node that does not exist
// yet, so the demand is left out (see Unverifiable). A constraint on the node
// class is checked against the class of the group.
func (u Unplaced) Restrict(g NodeGroupKey) (Unplaced, bool) {
	if u.Unverifiable != "" {
		return u, false
	}
	if !classAllowed(u.Classes, g.Class) {
		return u, false
	}
	for _, d := range u.Distinct {
		value, ok := d.value(g)
		if !ok {
			return u, false
		}
		left := d.Limit - d.Used[value]
		if left <= 0 {
			return u, false
		}
		u.Count = min(u.Count, left)
	}
	return u, true
}
