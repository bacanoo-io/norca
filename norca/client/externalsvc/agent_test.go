// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package externalsvc

import (
	"errors"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

// fakeServers answers the listing of the external services with blocking
// queries.
type fakeServers struct {
	lock  sync.Mutex
	index uint64
	id    string
}

func (f *fakeServers) set(index uint64, id string) {
	f.lock.Lock()
	defer f.lock.Unlock()
	f.index, f.id = index, id
}

func (f *fakeServers) rpc(method string, args, reply any) error {
	if method != structs.ServiceRegistrationListExternalRPCMethod {
		return errors.New("unexpected method " + method)
	}
	req, resp := args.(*structs.ExternalServiceListRequest), reply.(*structs.ExternalServiceListResponse)
	for deadline := time.Now().Add(req.MaxQueryTime); ; time.Sleep(time.Second) {
		f.lock.Lock()
		if f.index > req.MinQueryIndex || !time.Now().Before(deadline) {
			resp.Index = f.index
			resp.Services = []*structs.ServiceRegistration{{ID: f.id}}
			f.lock.Unlock()
			return nil
		}
		f.lock.Unlock()
	}
}

// After a restore of the servers their index is lower than the one that the
// agent has, and their registrations are the ones that count.
func TestAgent_IndexGoesBack(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		servers := &fakeServers{index: 5000, id: "old"}
		none := func() string { return "" }
		a := New(testlog.HCLogger(t), Config{RPC: servers.rpc, NodeID: none, NodeSecret: none, Region: none})
		a.Start()
		synctest.Wait()
		must.Eq(t, "old", a.Services()[0].ID)

		servers.set(1200, "restored")
		time.Sleep(waitTime + time.Second)
		must.Eq(t, "restored", a.Services()[0].ID)

		servers.set(1201, "next")
		time.Sleep(2 * time.Second)
		must.Eq(t, "next", a.Services()[0].ID)

		a.Stop()
		time.Sleep(2 * waitTime) // the last query ends
	})
}
