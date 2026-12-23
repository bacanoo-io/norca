// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import (
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

func TestExclusiveKeys(t *testing.T) {
	ci.Parallel(t)
	job := mock.MinJob()
	job.ID = "web"
	tg := job.TaskGroups[0]
	tg.Name = "g"
	must.SliceEmpty(t, ExclusiveKeys(job, tg))

	// As for the scheduler, "false" switches the constraint off.
	distinct := func(value string) []*structs.Constraint {
		return []*structs.Constraint{{Operand: structs.ConstraintDistinctHosts, RTarget: value}}
	}
	job.Constraints = distinct("false")
	must.SliceEmpty(t, ExclusiveKeys(job, tg))
	job.Constraints, tg.Constraints = distinct(""), distinct("true")
	must.Eq(t, []string{"job/default/web", "group/default/web/g"}, ExclusiveKeys(job, tg))

	job.Constraints, tg.Constraints = nil, nil
	tg.Networks = structs.Networks{{
		ReservedPorts: []structs.Port{{Label: "http", Value: 80}, {Label: "admin", Value: 80, HostNetwork: "private"}},
		DynamicPorts:  []structs.Port{{Label: "rpc"}},
	}}
	tg.Tasks[0].Resources.Networks = structs.Networks{{ReservedPorts: []structs.Port{{Label: "https", Value: 443, HostNetwork: "default"}}}}
	must.Eq(t, []string{"port/default/80", "port/private/80", "port/default/443"}, ExclusiveKeys(job, tg))
}

// Two jobs with a node of its own for each allocation share the nodes, as do two with
// different ports; two with the same port do not.
func TestPack_ExclusiveWorkShares(t *testing.T) {
	ci.Parallel(t)
	work := func(keys ...string) map[[2]string][]Unplaced {
		var list []Unplaced
		for i, key := range keys {
			list = append(list, Unplaced{Namespace: "default", Job: string(rune('a' + i)), Group: "g", Count: 3, CPU: 100, Memory: 100, Exclusive: []string{key}})
		}
		return map[[2]string][]Unplaced{{"dc-a", "workers"}: list}
	}
	for _, tc := range []struct {
		name string
		work map[[2]string][]Unplaced
		want int64
	}{
		{"two jobs", work("job/default/a", "job/default/b"), 4},
		{"two ports", work("port/default/80", "port/default/81"), 4},
		{"the same port", work("port/default/80", "port/default/80"), 7},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, objects, _ := demandHarness(t, []testGroup{{name: "workers-a", dc: "dc-a"}}, tc.work)
			must.Eq(t, tc.want, (&raisedCluster{t: t, h: h, objects: objects}).looks(1))
		})
	}
}

// A system job has the port on each node, so no node helps the work.
func TestPack_PortOfASystemJob(t *testing.T) {
	ci.Parallel(t)
	for _, tc := range []struct {
		key  string
		want int64
	}{{"port/default/80", 1}, {"port/default/81", 2}} {
		work := map[[2]string][]Unplaced{{"dc-a", "workers"}: {
			{Namespace: "default", Job: "web", Group: "g", Count: 1, CPU: 100, Memory: 100, Exclusive: []string{tc.key}},
		}}
		h, objects, _ := demandHarness(t, []testGroup{{name: "workers-a", dc: "dc-a"}}, work)
		newMoveCluster(t, h, 1).run("proxy", 100, func(job *structs.Job) {
			job.Type, job.TaskGroups[0].Count = structs.JobTypeSystem, 1
			job.TaskGroups[0].Networks = structs.Networks{{ReservedPorts: []structs.Port{{Label: "http", Value: 80}}}}
		})
		must.Eq(t, tc.want, (&raisedCluster{t: t, h: h, objects: objects}).looks(1))
	}
}
