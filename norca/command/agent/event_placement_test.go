// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package agent

import (
	"context"
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
)

// TestAgent_EventStream_NoPlace registers a job that asks for more memory than
// the only node has. The event of its evaluation says which group found no
// place and what there was not enough of, and names the evaluation that waits.
func TestAgent_EventStream_NoPlace(t *testing.T) {
	ci.Parallel(t)

	agent := NewTestAgent(t, t.Name(), func(c *Config) { c.Client.Enabled = false })
	defer agent.Shutdown()
	testutil.WaitForLeader(t, agent.Agent.RPC)
	must.NoError(t, agent.Agent.RPC("Node.Register", &structs.NodeRegisterRequest{
		Node: mock.Node(), WriteRequest: structs.WriteRequest{Region: "global"},
	}, &structs.NodeUpdateResponse{}))

	const jobID, groupName = "too-large", "database"
	client := agent.Client()
	ctx, cancel := context.WithTimeout(context.Background(), testutil.Timeout(20*time.Second))
	defer cancel()
	events, err := client.EventStream().Stream(ctx, map[api.Topic][]string{api.TopicEvaluation: {jobID}}, 0, nil)
	must.NoError(t, err)

	job := api.NewServiceJob(jobID, jobID, "global", 50).
		AddDatacenter("dc1").
		AddTaskGroup(api.NewTaskGroup(groupName, 1).AddTask(
			api.NewTask("task", "exec").
				SetConfig("command", "/bin/true").
				Require(&api.Resources{CPU: pointer.Of(100), MemoryMB: pointer.Of(2_000_000)})))
	registered, _, err := client.Jobs().Register(job, nil)
	must.NoError(t, err)

	var last *api.Evaluation
	for last == nil || last.ID != registered.EvalID || last.Status != structs.EvalStatusComplete {
		select {
		case batch := <-events:
			must.NotNil(t, batch, must.Sprintf("the stream ended after %+v", last))
			must.NoError(t, batch.Err)
			for _, event := range batch.Events {
				eval, err := event.Evaluation()
				must.NoError(t, err)
				if eval.ID == registered.EvalID {
					last = eval
				}
			}
		case <-ctx.Done():
			t.Fatalf("no event of the finished evaluation, the last one: %+v", last)
		}
	}

	must.MapLen(t, 1, last.FailedTGAllocs)
	failed := last.FailedTGAllocs[groupName]
	must.NotNil(t, failed)
	must.Eq(t, 1, failed.NodesEvaluated)
	must.Eq(t, 1, failed.NodesExhausted)
	must.Eq(t, map[string]int{"memory": 1}, failed.DimensionExhausted)

	must.NotEq(t, "", last.BlockedEval)
	blocked, _, err := client.Evaluations().Info(last.BlockedEval, nil)
	must.NoError(t, err)
	must.Eq(t, structs.EvalStatusBlocked, blocked.Status)
}
