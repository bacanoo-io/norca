// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

// A node says what a new one of its kind is like: what is measured is about the same there, and
// what node scaling gives to one machine another one never has.
func TestNodeKindMeets(t *testing.T) {
	ci.Parallel(t)
	node := mock.Node()
	node.Attributes["memory.totalbytes"] = "8000"
	node.Attributes["unique.hostname"] = "web-1"
	node.Attributes["same"] = "web-1"
	node.Meta[structs.NodeMetaInstance] = "web-1"
	node.Meta[structs.NodeMetaCreatedAt] = "2026-12-01T00:00:00Z"
	const instance, memory = "${meta.norca.instance}", "${attr.memory.totalbytes}"

	for _, tc := range []struct {
		l, op, r       string
		meets, isKnown bool
	}{
		{"${attr.kernel.name}", "=", "linux", true, true},
		{"${attr.kernel.name}", "=", "windows", false, true},

		{memory, ">=", "7000", true, true},
		{memory, ">=", "9000", false, true},
		{"9000", "<=", memory, false, true},
		{memory, "=", "8000", true, true},

		{instance, structs.ConstraintAttributeIsSet, "", true, true},
		{instance, structs.ConstraintAttributeIsNotSet, "", false, true},
		{instance, "=", "web-1", false, true},
		{"web-1", "is", instance, false, true},
		{instance, "!=", "web-1", true, true},
		{"web-1", "not", instance, true, true},
		{instance, structs.ConstraintRegex, "^web-", true, true},
		{instance, structs.ConstraintRegex, "^db-", false, true},
		{"${meta.norca.created_at}", "<", "2026-12-02T00:00:00Z", true, true},
		{"${attr.same}", "=", instance, true, true}, // the values of the same node
		{"${attr.same}", "!=", instance, false, true},

		{"${node.unique.name}", "=", "web-1", true, false},
		{"${attr.unique.hostname}", "=", instance, true, false},
		{"${attr.nomad.advertise.address}", "=", "10.0.0.1:4646", true, false},
	} {
		for level := range 3 {
			job := mock.Job()
			tg := job.TaskGroups[0]
			job.Constraints, tg.Constraints, tg.Tasks[0].Constraints = nil, nil, nil
			*[]*[]*structs.Constraint{&job.Constraints, &tg.Constraints, &tg.Tasks[0].Constraints}[level] = []*structs.Constraint{
				{LTarget: tc.l, Operand: tc.op, RTarget: tc.r}}
			meets, isKnown := NodeKindMeets(node, job, tg)
			must.Eq(t, tc.meets, meets, must.Sprintf("%s %s %s, level %d", tc.l, tc.op, tc.r, level))
			must.Eq(t, tc.isKnown, isKnown, must.Sprintf("%s %s %s, level %d", tc.l, tc.op, tc.r, level))
		}
	}
}

// The answer for constraints is asked of the nodes once, and is that of these constraints alone.
func TestNodeKind_Meets_Once(t *testing.T) {
	ci.Parallel(t)
	small, large := mock.Node(), mock.Node()
	small.Attributes["memory.totalbytes"], large.Attributes["memory.totalbytes"] = "4000", "8000"
	kind := &NodeKind{Nodes: []*structs.Node{small, large}}
	ask := func(kernel string, constraints ...*structs.Constraint) bool {
		job := mock.Job()
		job.Constraints = append([]*structs.Constraint{{LTarget: "${attr.kernel.name}", Operand: "=", RTarget: kernel}}, constraints...)
		job.TaskGroups[0].Constraints, job.TaskGroups[0].Tasks[0].Constraints = nil, nil
		return kind.Meets(job, job.TaskGroups[0])
	}
	memory := func(operand, size string) *structs.Constraint {
		return &structs.Constraint{LTarget: "${attr.memory.totalbytes}", Operand: operand, RTarget: size}
	}
	must.True(t, ask("linux", memory(">=", "8000")))
	must.False(t, ask("linux", memory(">=", "8001")))
	must.False(t, ask("linux", memory(">=", "8000"), memory("<", "8000")))
	must.True(t, ask("linux", memory("<", "8000")))
	must.True(t, ask("linux", memory(">=", "4000")))
	must.False(t, ask("linux", memory("<", "4000")))

	// Without the nodes that gave them, only an answer that is known stays the same
	large.Attributes["memory.totalbytes"] = "4000"
	must.True(t, ask("linux", memory(">=", "8000")))
	must.False(t, ask("windows", memory(">=", "8000"))) // the class is asked each time
	must.False(t, ask("linux", memory(">=", "7999")))
	must.True(t, ask("linux"))
}
