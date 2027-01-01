// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package simtest

import (
	"slices"
	"time"

	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/scheduler/simtest/check"
)

const (
	// NodeCutOff cuts the client of the node Name off. The servers notice it with the next event
	// that takes the node down. Until then the client reports nothing and gets no changes.
	NodeCutOff Kind = "node-cut-off"

	// NodeGlimpse takes the node Name down. Its client is back for one heartbeat, in which it also
	// asks for its allocations, while a scheduler plans that they are lost: before the applier
	// looks at the plan. Then it is cut off as with NodeCutOff.
	NodeGlimpse Kind = "node-glimpse"
)

// The leader lets a client that it answers go on for heartbeatTTL, and takes its node down when it
// heard nothing for heartbeatGrace after that.
const (
	heartbeatTTL   = 20 * time.Second
	heartbeatGrace = 10 * time.Second
)

// stopTimes are the times after which the client of an allocation has stopped it.
type stopTimes struct {
	// index is the one of the change of the servers that the client has.
	index uint64

	// after is stop_after_client_disconnect, negative when the group has none, and kill the time
	// that the end of the tasks takes.
	after, kill time.Duration

	stopping bool // the servers stopped it
}

// cutOff knows what the servers do not: what each client has of the changes of the
// servers, and until when it runs an allocation while it is cut off.
type cutOff struct {
	has   map[string]stopTimes // by the ID of the allocation
	until map[string]time.Time

	// away maps the nodes that are ready, and whose client is cut off, to the end of the last
	// heartbeat that was answered.
	away map[string]time.Time

	// glimpse is the ID of the node whose client is back with the next plan, "" for none.
	glimpse string
}

// CutOffConfig makes the runs of InterruptConfig with jobs whose clients stop them when they are cut
// off, after a time that changes while they run.
func CutOffConfig() Config {
	cfg := InterruptConfig()
	cfg.Nodes = [2]int{3, 8}
	stopAfter := func(g *Gen) time.Duration { return Pick(g, 5*time.Second, 30*time.Second, 2*time.Minute) }
	kill := func(g *Gen) time.Duration { return Pick(g, 0, 0, 20*time.Second, time.Minute) }
	cfg.Shape = func(g *Gen, j *JobSpec) {
		for i := range j.Groups {
			if tg := &j.Groups[i]; tg.StopAfter == 0 && g.Chance(85) {
				tg.StopAfter, tg.Tasks[0].Kill = stopAfter(g), kill(g)
			}
		}
		Interrupted(g, j)
	}
	cfg.Sources = append(cfg.Sources,
		Source{20, func(g *Gen) (Event, bool) {
			return Event{Kind: Pick(g, NodeCutOff, NodeCutOff, NodeGlimpse), Name: Pick(g, g.Nodes...).Name}, true
		}},
		Source{20, func(g *Gen) (Event, bool) {
			if len(g.Jobs) == 0 {
				return Event{}, false
			}
			i := g.IntN(len(g.Jobs))
			j := clone(g.Jobs[i])
			tg := &j.Groups[g.IntN(len(j.Groups))]
			if tg.MaxDisconnect != 0 {
				return Event{}, false
			}
			if tg.Tasks[0].Kill = kill(g); g.Chance(70) {
				tg.StopAfter = stopAfter(g)
			} else if g.Chance(30) {
				tg.StopAfter = 0
			}
			g.Jobs[i] = j
			return Event{Kind: JobRegister, Job: &j}, true
		}},
	)
	return cfg
}

// connected returns whether the client of the node talks to the servers.
func (s *Sim) connected(n *structs.Node) bool {
	return n != nil && n.Status == structs.NodeStatusReady && s.cut.away[n.ID].IsZero()
}

// pull gives the clients that are connected the changes of the servers. They say so when the
// servers wait for it.
func (s *Sim) pull() {
	c := s.Cluster()
	var have []*structs.Allocation
	for _, a := range c.Allocs {
		if a.ClientStatus == structs.AllocClientStatusComplete || a.ClientStatus == structs.AllocClientStatusFailed {
			delete(s.cut.has, a.ID)
			delete(s.cut.until, a.ID)
			continue
		}
		if had, ok := s.cut.has[a.ID]; !s.connected(c.Nodes[a.NodeID]) || ok && had.index == a.AllocModifyIndex {
			continue
		}
		tg := a.Job.LookupTaskGroup(a.TaskGroup)
		times := stopTimes{index: a.AllocModifyIndex, after: -1, kill: structs.DefaultKillTimeout, stopping: a.ServerTerminalStatus()}
		if tg.StopAfterClientDisconnect != nil {
			times.after = *tg.StopAfterClientDisconnect
		}
		for _, t := range tg.Tasks {
			times.kill = max(times.kill, t.KillTimeout)
		}
		times.kill += 15 * time.Second // a killed process may need that long for its end
		s.cut.has[a.ID] = times
		if a.ClientStop != nil {
			up := a.Copy()
			up.ModifyTime = time.Now().UnixNano()
			have = append(have, up)
		}
	}
	if len(have) > 0 {
		s.must(s.State.UpdateAllocsFromClient(structs.AllocClientUpdateRequestType, s.Next(), have))
	}
}

// lose notes until when the client of the node runs its allocations, from the end of its last
// heartbeat on. With again, it was back for this heartbeat: it goes on counting for what the servers
// changed meanwhile.
func (s *Sim) lose(nodeID string, end time.Time, again bool) {
	for _, a := range s.Cluster().Allocs {
		has, ok := s.cut.has[a.ID]
		switch {
		case a.NodeID != nodeID || !ok || has.after < 0 || a.ClientStatus == structs.AllocClientStatusLost || again && a.AllocModifyIndex != has.index:
		case has.stopping:
			s.cut.until[a.ID] = time.Now().Add(has.kill)
		default:
			s.cut.until[a.ID] = end.Add(has.after + has.kill)
		}
	}
}

// statusChanges is to be called before the status of the node changes.
func (s *Sim) statusChanges(n *structs.Node, status string) {
	end, away := s.cut.away[n.ID]
	delete(s.cut.away, n.ID)
	switch {
	case status == structs.NodeStatusReady:
		for _, a := range s.Cluster().Allocs {
			if a.NodeID == n.ID && a.ClientStatus != structs.AllocClientStatusLost {
				delete(s.cut.until, a.ID)
			}
		}
	case away:
		// The leader waits for the heartbeat first
		time.Sleep(time.Until(end.Add(heartbeatGrace)))
	case n.Status == structs.NodeStatusReady:
		s.lose(n.ID, time.Now(), false)
	}
}

// purged is to be called when the node is deleted: then the servers wait no longer than from that
// moment on, which the documentation says.
func (c *cutOff) purged(allocs []*structs.Allocation, nodeID string) {
	delete(c.away, nodeID)
	for _, a := range allocs {
		if a.NodeID == nodeID {
			delete(c.until, a.ID)
		}
	}
}

func nodeCutOff(s *Sim, e Event) error {
	if n := s.Node(e.Name); s.connected(n) {
		end := time.Now().Add(heartbeatTTL)
		s.lose(n.ID, end, false)
		s.cut.away[n.ID] = end
	}
	return nil
}

func nodeGlimpse(s *Sim, e Event) error {
	n := s.Node(e.Name)
	if n == nil {
		return nil
	}
	s.cut.glimpse = n.ID
	return nodeDisconnect(s, e)
}

// glimpse lets the client be back for a heartbeat when the plan is about that.
func (s *Sim) glimpse(plan *structs.Plan) error {
	id := s.cut.glimpse
	lost := func(a *structs.Allocation) bool { return a.ClientStatus == structs.AllocClientStatusLost }
	if id == "" || !slices.ContainsFunc(plan.NodeUpdate[id], lost) {
		return nil
	}
	s.cut.glimpse = ""
	n, err := s.State.NodeByID(nil, id)
	if err != nil || n == nil || n.Status == structs.NodeStatusReady {
		return err
	}
	s.tracef("  the client of %s is back for a heartbeat", n.Name)
	if err := s.State.UpdateNodeStatus(structs.NodeUpdateStatusRequestType, s.Next(), id, structs.NodeStatusReady, time.Now().Unix(), nil); err != nil {
		return err
	}
	end := time.Now().Add(heartbeatTTL)
	s.lose(id, end, true)
	s.cut.away[id] = end
	s.NodeEvals(n)
	return nil
}

// endCutOffs takes the nodes down whose client is still cut off.
func (s *Sim) endCutOffs() {
	s.cut.glimpse = ""
	for _, n := range sortedNodes(s.Cluster()) {
		if !s.cut.away[n.ID].IsZero() {
			s.do(nodeDisconnect, Event{Kind: NodeDisconnect, Name: n.Name})
		}
	}
}

func sortedNodes(c *check.Cluster) []*structs.Node {
	var nodes []*structs.Node
	for _, id := range sortedKeys(c.Nodes) {
		nodes = append(nodes, c.Nodes[id])
	}
	return nodes
}
