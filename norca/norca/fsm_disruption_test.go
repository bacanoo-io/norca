// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/stream"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	hclog "github.com/hashicorp/go-hclog"
	"github.com/shoenig/test/must"
)

func TestFSM_AllocEvict_Move(t *testing.T) {
	ci.Parallel(t)

	fsm := testFSM(t)
	fsm.evalBroker.SetEnabled(true)
	var logs bytes.Buffer
	fsm.logger = hclog.New(&hclog.LoggerOptions{Output: &logs, Level: hclog.Error})

	store := fsm.State()
	job, allocs := upsertDisruptionTestJob(t, store, 1000, 2, &structs.DisruptionBudget{MaxUnavailable: "1"})
	node := mock.Node()
	must.NoError(t, store.UpsertNode(structs.MsgTypeTestSetup, 1002, node))

	broker, err := store.EventBroker()
	must.NoError(t, err)
	sub, err := broker.Subscribe(&stream.SubscribeRequest{
		Topics: map[structs.Topic][]string{
			structs.TopicAllocation: {"*"},
			structs.TopicEvaluation: {"*"},
		},
		Namespace: job.Namespace,
	})
	must.NoError(t, err)
	defer sub.Unsubscribe()

	apply := func(index uint64, alloc *structs.Allocation, version uint64) (string, any) {
		eval := mock.Eval()
		eval.JobID = job.ID
		buf, err := structs.Encode(structs.AllocEvictRequestType, &structs.AllocEvictRequest{
			AllocID: alloc.ID,
			Eval:    eval,
			Move: &structs.AllocMoveTarget{
				NodeID:         node.ID,
				JobCreateIndex: job.CreateIndex,
				JobModifyIndex: job.JobModifyIndex,
				JobVersion:     version,
			},
		})
		must.NoError(t, err)
		log := makeLog(buf)
		log.Index = index
		return eval.ID, fsm.Apply(log)
	}

	// A move whose plan does not hold any more is an answer, not an error of
	// the server: it is not logged.
	_, resp := apply(1010, allocs[0], job.Version+1)
	err, ok := resp.(error)
	must.True(t, ok, must.Sprintf("got: %v", resp))
	must.ErrorIs(t, err, structs.ErrAllocMoveChanged)
	must.Eq(t, "", logs.String())
	must.Eq(t, 0, fsm.evalBroker.Stats().TotalReady)

	evalID, resp := apply(1011, allocs[0], job.Version)
	must.Eq(t, any(true), resp)
	must.Eq(t, 1, fsm.evalBroker.Stats().TotalReady)

	out, err := store.AllocByID(nil, allocs[0].ID)
	must.NoError(t, err)
	must.Eq(t, structs.DesiredTransition{
		Migrate:           pointer.Of(true),
		NoShutdownDelay:   pointer.Of(false),
		MigrateNode:       pointer.Of(node.ID),
		MigrateDatacenter: pointer.Of(""),
		MigrateHintSoft:   pointer.Of(true),
	}, out.DesiredTransition)

	// The mark and the evaluation reach a subscriber as events of one index
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	keys := map[structs.Topic]string{}
	for len(keys) < 2 {
		batch, err := sub.Next(ctx)
		must.NoError(t, err)
		must.NotEq(t, 1010, batch.Index)
		for _, e := range batch.Events {
			if e.Type != structs.TypeAllocationEvicted {
				continue
			}
			must.Eq(t, 1011, e.Index)
			keys[e.Topic] = e.Key
		}
	}
	must.Eq(t, map[structs.Topic]string{
		structs.TopicAllocation: allocs[0].ID,
		structs.TopicEvaluation: evalID,
	}, keys)
}
