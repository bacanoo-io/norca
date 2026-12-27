// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"context"
	"maps"
	"net"
	"sync"
	"time"

	log "github.com/hashicorp/go-hclog"
	"github.com/hashicorp/raft"
	autopilot "github.com/hashicorp/raft-autopilot"

	"github.com/bacanoo-io/norca/norca/helper/pool"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// StatsFetcher has two functions for autopilot. First, lets us fetch all the
// stats in parallel so we are taking a sample as close to the same time as
// possible, since we are comparing time-sensitive info for the health check.
// Second, it bounds the time so that one slow RPC can't hold up the health
// check loop; as a side effect of how it implements this, it also limits to
// a single in-flight RPC to any given server, so goroutines don't accumulate
// as we run the health check fairly frequently.
type StatsFetcher struct {
	logger       log.Logger
	pool         *pool.ConnPool
	region       string
	inflight     map[raft.ServerID]struct{}
	inflightLock sync.Mutex

	// serverClocks are the clocks of the servers that are asked (Norca).
	serverClocks     map[raft.ServerID]*clockState
	serverClocksLock sync.Mutex
}

// NewStatsFetcher returns a stats fetcher.
func NewStatsFetcher(logger log.Logger, pool *pool.ConnPool, region string) *StatsFetcher {
	return &StatsFetcher{
		logger:   logger.Named("stats_fetcher"),
		pool:     pool,
		region:   region,
		inflight: make(map[raft.ServerID]struct{}),

		serverClocks: make(map[raft.ServerID]*clockState),
	}
}

// observeClock compares the clock of a server, which answered with its time, with that of this
// one, and logs when it begins to differ and when it agrees again (Norca).
func (f *StatsFetcher) observeClock(server *autopilot.Server, sent, received, answered time.Time) {
	f.serverClocksLock.Lock()
	defer f.serverClocksLock.Unlock()
	clock, ok := f.serverClocks[server.ID]
	if !ok {
		clock = &clockState{}
		f.serverClocks[server.ID] = clock
	}
	differed := clock.differs()
	ownAhead, roundTrip := structs.MeasureClock(sent, received, answered)
	clock.observe(-ownAhead, roundTrip)
	switch {
	case clock.differs() && !differed:
		f.logger.Warn("the clock of a server differs from that of this server",
			"server", server.Name, "difference", structs.DescribeClock(clock.difference))
	case !clock.differs() && differed:
		f.logger.Info("the clock of a server agrees with that of this server again", "server", server.Name)
	}
}

// clocks returns what is known about the clocks of the servers (Norca).
func (f *StatsFetcher) clocks() map[raft.ServerID]clockState {
	f.serverClocksLock.Lock()
	defer f.serverClocksLock.Unlock()
	clocks := make(map[raft.ServerID]clockState, len(f.serverClocks))
	for id, clock := range f.serverClocks {
		clocks[id] = *clock
	}
	return clocks
}

// forgetClocks is called at the end of a term of the leader (Norca).
func (f *StatsFetcher) forgetClocks() {
	f.serverClocksLock.Lock()
	defer f.serverClocksLock.Unlock()
	clear(f.serverClocks)
}

// fetch does the RPC to fetch the server stats from a single server. We don't
// cancel this when the context is canceled because we only want one in-flight
// RPC to each server, so we let it finish and then clean up the in-flight
// tracking.
func (f *StatsFetcher) fetch(server *autopilot.Server, replyCh chan *autopilot.ServerStats) {
	var args structs.GenericRequest
	var reply structs.RaftStats

	// defer some cleanup to notify everything else that the fetching is no longer occurring
	// this is easier than trying to make the conditionals line up just right.
	defer func() {
		f.inflightLock.Lock()
		delete(f.inflight, server.ID)
		f.inflightLock.Unlock()
	}()

	addr, err := net.ResolveTCPAddr("tcp", string(server.Address))
	if err != nil {
		f.logger.Warn("error resolving TCP address for server",
			"address", server.Address,
			"error", err)
		return
	}

	sent := time.Now()
	err = f.pool.RPC(f.region, addr, "Status.RaftStats", &args, &reply)
	received := time.Now()
	if err != nil {
		f.logger.Warn("error getting server health", "server", server.Name, "error", err)
		return
	}

	f.observeClock(server, sent, received, time.Unix(0, reply.Time))
	replyCh <- reply.ToAutopilotServerStats()
}

// Fetch will attempt to query all the servers in parallel.
func (f *StatsFetcher) Fetch(ctx context.Context, servers map[raft.ServerID]*autopilot.Server) map[raft.ServerID]*autopilot.ServerStats {
	type workItem struct {
		server  *autopilot.Server
		replyCh chan *autopilot.ServerStats
	}

	f.serverClocksLock.Lock()
	maps.DeleteFunc(f.serverClocks, func(id raft.ServerID, _ *clockState) bool { return servers[id] == nil })
	f.serverClocksLock.Unlock()

	// Skip any servers that have inflight requests.
	var work []*workItem
	f.inflightLock.Lock()
	for id, server := range servers {
		if _, ok := f.inflight[id]; ok {
			f.logger.Warn("failed retrieving server health; last request still outstanding", "server", server.Name)
		} else {
			workItem := &workItem{
				server:  server,
				replyCh: make(chan *autopilot.ServerStats, 1),
			}
			work = append(work, workItem)
			f.inflight[id] = struct{}{}
			go f.fetch(workItem.server, workItem.replyCh)
		}
	}
	f.inflightLock.Unlock()

	// Now wait for the results to come in, or for the context to be
	// canceled.
	replies := make(map[raft.ServerID]*autopilot.ServerStats)
	for _, workItem := range work {
		// Drain the reply first if there is one.
		select {
		case reply := <-workItem.replyCh:
			replies[workItem.server.ID] = reply
			continue
		default:
		}

		select {
		case reply := <-workItem.replyCh:
			replies[workItem.server.ID] = reply

		case <-ctx.Done():
			f.logger.Warn("failed retrieving server health",
				"server", workItem.server.Name, "error", ctx.Err())

			f.inflightLock.Lock()
			delete(f.inflight, workItem.server.ID)
			f.inflightLock.Unlock()

		}
	}
	return replies
}
