// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package client

import (
	"testing"
	"time"

	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// The job gives its allocation less time to be stopped, in place. A client that is cut off before
// it gets that has the old times, and so do the servers. One that has it counts the new ones, and
// the servers do too.
func TestClient_StopAfterDisconnect_ShorterInPlace(t *testing.T) {
	ci.Parallel(t)
	shorter := func(tg *structs.TaskGroup) { tg.StopAfterClientDisconnect = pointer.Of(time.Second) }
	removed := func(tg *structs.TaskGroup) { tg.StopAfterClientDisconnect = nil }
	const stopAfter = 25 * time.Second
	cases := []struct {
		name      string
		change    func(*structs.TaskGroup)
		connected bool
	}{
		{name: "stop_after_client_disconnect", change: shorter},
		{name: "stop_after_client_disconnect removed", change: removed},
		{name: "shutdown_delay", change: func(tg *structs.TaskGroup) { shorter(tg); tg.Tasks[0].ShutdownDelay = 0 }},
		{name: "the client has it", change: shorter, connected: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ci.Parallel(t)
			s := stopAfterServer(t, 5*time.Second)
			net := &lossyRPC{}
			c, alloc, ar := reviewClients(t, s, net, stopAfter, func(tg *structs.TaskGroup) { tg.Tasks[0].ShutdownDelay = 10 * time.Second })
			state := func() *structs.Allocation {
				now, err := s.State().AllocByID(nil, alloc.ID)
				must.NoError(t, err)
				return now
			}
			must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool { return state().ClientStatus == structs.AllocClientStatusRunning }),
				wait.Timeout(20*time.Second), wait.Gap(50*time.Millisecond)))

			net.cut.Store(!tc.connected)
			job := alloc.Job.Copy()
			tc.change(job.TaskGroups[0])
			must.NoError(t, s.RPC("Job.Register", &structs.JobRegisterRequest{Job: job,
				WriteRequest: structs.WriteRequest{Region: "global", Namespace: job.Namespace}}, &structs.JobRegisterResponse{}))
			must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool { return state().Job.Version > alloc.Job.Version }),
				wait.Timeout(20*time.Second), wait.Gap(20*time.Millisecond)))
			if !tc.connected {
				noTwoRunning(t, s, alloc, ar)
				return
			}

			// Once the client has said so, the servers wait for the new time only
			must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool {
				return time.Until(state().WaitClientStop()) < stopAfter+15*time.Second
			}), wait.Timeout(20*time.Second), wait.Gap(20*time.Millisecond)))
			must.Eq(t, time.Second, c.heartbeatStop.stopAfter(alloc.ID))
			net.cut.Store(true)
			noTwoRunning(t, s, alloc, ar)
		})
	}
}
