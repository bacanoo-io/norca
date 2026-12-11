// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"context"
	"testing"
	"time"

	msgpackrpc "github.com/hashicorp/net-rpc-msgpackrpc"
	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/stream"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
)

// TestJobEndpoint_Stable_PublishesJobEvent checks that Job.Stable publishes
// one event on the Job topic whose payload is the version that was marked:
// of type JobVersionUpdated for an older version, which changes only in the
// version history, and JobStabilityUpdated for the current version, which
// is the job.
func TestJobEndpoint_Stable_PublishesJobEvent(t *testing.T) {
	ci.Parallel(t)

	s1, cleanup := TestServer(t, nil)
	defer cleanup()
	codec := rpcClient(t, s1)
	testutil.WaitForLeader(t, s1.RPC)

	broker, err := s1.State().EventBroker()
	must.NoError(t, err)
	sub, err := broker.Subscribe(&stream.SubscribeRequest{
		Topics:    map[structs.Topic][]string{structs.TopicJob: {"*"}},
		Namespace: "*",
	})
	must.NoError(t, err)
	defer sub.Unsubscribe()

	write := structs.WriteRequest{Region: "global", Namespace: structs.DefaultNamespace}
	job := mock.Job()
	register := func() {
		t.Helper()
		must.NoError(t, msgpackrpc.CallWithCodec(codec, "Job.Register",
			&structs.JobRegisterRequest{Job: job.Copy(), WriteRequest: write}, &structs.JobRegisterResponse{}))
	}
	register()
	job.TaskGroups[0].Tasks[0].Config["command"] = "/bin/other"
	register()

	// stable marks the version and returns the Job events of its index.
	stable := func(version uint64) []structs.Event {
		t.Helper()
		var resp structs.JobStabilityResponse
		must.NoError(t, msgpackrpc.CallWithCodec(codec, "Job.Stable", &structs.JobStabilityRequest{
			JobID: job.ID, JobVersion: version, Stable: true, WriteRequest: write,
		}, &resp))
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		var out []structs.Event
		for {
			batch, err := sub.Next(ctx)
			must.NoError(t, err)
			for _, e := range batch.Events {
				if e.Index == resp.Index {
					out = append(out, e)
				}
			}
			if batch.Index >= resp.Index {
				return out
			}
		}
	}
	mustMarked := func(events []structs.Event, version uint64, eventType string) {
		t.Helper()
		must.Len(t, 1, events)
		e := events[0]
		must.Eq(t, structs.TopicJob, e.Topic)
		must.Eq(t, eventType, e.Type)
		must.Eq(t, job.ID, e.Key)
		must.Eq(t, job.Namespace, e.Namespace)
		payload, ok := e.Payload.(*structs.JobEvent)
		must.True(t, ok)
		must.Eq(t, version, payload.Job.Version)
		must.True(t, payload.Job.Stable)
	}

	// The older version: only its history entry changes.
	mustMarked(stable(0), 0, structs.TypeJobVersionUpdated)
	stored, err := s1.State().JobByID(nil, job.Namespace, job.ID)
	must.NoError(t, err)
	must.Eq(t, uint64(1), stored.Version)
	must.False(t, stored.Stable)

	// The current version: the job itself.
	mustMarked(stable(1), 1, structs.TypeJobStabilityUpdated)
}
