// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package agent

import (
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// TestHTTP_NodeDrainPlan asks real servers with the client of the api package, and drains
// the node after each answer to see whether it was right.
func TestHTTP_NodeDrainPlan(t *testing.T) {
	ci.Parallel(t)
	httpTest(t, func(c *Config) { c.Client.Enabled = false }, func(s *TestAgent) {
		client := s.Client()
		n1, n2 := mock.Node(), mock.Node()
		n1.Meta["disk"], n2.Meta["disk"] = "here", "none"
		register := func(n *structs.Node) {
			t.Helper()
			n.ComputedClass = ""
			must.NoError(t, n.ComputeClass())
			var resp structs.NodeUpdateResponse
			must.NoError(t, s.Agent.RPC("Node.Register", &structs.NodeRegisterRequest{
				Node: n, WriteRequest: structs.WriteRequest{Region: "global"}}, &resp))
		}
		register(n1)
		register(n2)

		job := api.NewServiceJob("web", "web", "global", 50)
		job.Constrain(api.NewConstraint("${meta.disk}", "=", "here"))
		task := api.NewTask("web", "exec").SetConfig("command", "/bin/sleep")
		job.AddTaskGroup(api.NewTaskGroup("g", 1).AddTask(task))
		_, _, err := client.Jobs().Register(job, nil)
		must.NoError(t, err)
		allocs := func(id string) []*api.Allocation {
			t.Helper()
			list, _, err := client.Nodes().Allocations(id, nil)
			must.NoError(t, err)
			return list
		}
		until := func(why string, ok func() bool) {
			t.Helper()
			must.Wait(t, wait.InitialSuccess(wait.BoolFunc(ok), wait.Timeout(20*time.Second), wait.Gap(50*time.Millisecond)),
				must.Sprint(why))
		}
		until("the job is placed", func() bool { return len(allocs(n1.ID)) == 1 })
		alloc := allocs(n1.ID)[0]

		// No other node takes it.
		plan, meta, err := client.Nodes().DrainPlan(n1.ID, nil)
		must.NoError(t, err)
		must.Positive(t, meta.LastIndex)
		must.Eq(t, n1.ID, plan.NodeID)
		must.Len(t, 1, plan.Unplaced)
		must.Eq(t, &api.NodeDrainPlanAlloc{ID: alloc.ID, Name: "web.g[0]", Namespace: "default", JobID: "web", TaskGroup: "g",
			Kind: api.NodeDrainPlanNoPlace, Reason: "${meta.disk} = here", Nodes: 1}, plan.Unplaced[0])
		must.MapEmpty(t, plan.Hidden)
		must.Zero(t, plan.Unchecked)
		plan, _, err = client.Nodes().DrainPlan(n2.ID, nil)
		must.NoError(t, err)
		must.SliceEmpty(t, plan.Unplaced)

		// Nothing was changed by the question.
		must.Eq(t, alloc.ModifyIndex, allocs(n1.ID)[0].ModifyIndex)

		// The other node takes it now, and the drain moves it there.
		n2 = n2.Copy()
		n2.Meta["disk"] = "here"
		register(n2)
		plan, _, err = client.Nodes().DrainPlan(n1.ID, nil)
		must.NoError(t, err)
		must.SliceEmpty(t, plan.Unplaced)
		_, err = client.Nodes().UpdateDrainOpts(n1.ID, &api.DrainOptions{DrainSpec: &api.DrainSpec{Deadline: time.Second}}, nil)
		must.NoError(t, err)
		until("the allocation is replaced", func() bool {
			return len(allocs(n2.ID)) == 1 && allocs(n1.ID)[0].DesiredStatus == api.AllocDesiredStatusStop
		})

		// The drained node is no other place: it takes no work.
		plan, _, err = client.Nodes().DrainPlan(n2.ID, nil)
		must.NoError(t, err)
		must.Len(t, 1, plan.Unplaced)
		must.Eq(t, "", plan.Unplaced[0].Reason)

		status := func(err error) int {
			t.Helper()
			var ue api.UnexpectedResponseError
			must.True(t, errors.As(err, &ue), must.Sprintf("%v", err))
			return ue.StatusCode()
		}
		_, _, err = client.Nodes().DrainPlan(uuid.Generate(), nil)
		must.Eq(t, http.StatusNotFound, status(err))

		// A server that does not know the path takes it for the ID of a node. The node
		// scaling operator knows such a server by this answer.
		var out any
		_, err = client.Raw().Query("/v1/node/"+n1.ID+"/drain/unknown", &out, nil)
		must.Eq(t, http.StatusInternalServerError, status(err))
		must.ErrorContains(t, err, "UUID must be 36 characters")
	})
}
