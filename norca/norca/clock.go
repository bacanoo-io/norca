// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	metrics "github.com/hashicorp/go-metrics"

	"github.com/bacanoo-io/norca/norca/helper/panics"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// The leader compares the clocks of the clients and the servers of its region with its own, and
// tells when one differs. It changes nothing by that: the administrator keeps the clocks right.
//
// A client finds the difference out by itself, from the time that the leader puts into the answer
// to its heartbeat, and reports it with the next one. The time of the client in the heartbeat would
// not do: on its way it gets older, by a time that the leader does not know, and a client would
// look late when the network or the leader is slow.

const (
	// clockLimit is the difference from which on a clock counts as different. It agrees again
	// below half of it.
	clockLimit = time.Second

	// maxClockDifference bounds what a client reports, so that nothing overflows.
	maxClockDifference = 100 * 365 * 24 * time.Hour

	// clockPassInterval is how often the leader looks at what the clients reported.
	clockPassInterval = 10 * time.Second

	// maxClockEvents is the number of node events that one pass writes, all in one entry of the
	// Raft log. The others follow with the next passes.
	maxClockEvents = 50

	// clockEventPause is how long the clock of a node has to agree before an event says that it
	// differs again.
	clockEventPause = 10 * time.Minute

	// minCrowd is the number of nodes that show together whether the clock of the leader is the
	// one that is off. With fewer the events of the nodes have to tell.
	minCrowd = 5
)

// clockVerdict is what the samples of a clock say.
type clockVerdict uint8

const (
	clockUnknown clockVerdict = iota
	clockAgrees
	clockAhead
	clockBehind
)

// clockState is what the leader knows about the clock of a client or of another server.
type clockState struct {
	verdict    clockVerdict  // of the last two samples in a row that said the same
	last       clockVerdict  // of the last sample
	difference time.Duration // by which the clock is ahead, negative when it is behind
	isKnown    bool          // the difference
}

func (c clockState) differs() bool {
	return c.verdict == clockAhead || c.verdict == clockBehind
}

// observe takes a sample, which may be wrong by half of its round trip. One alone does not
// change the verdict: the clock can have been set in that moment.
func (c *clockState) observe(ahead, roundTrip time.Duration) {
	ahead = min(max(ahead, -maxClockDifference), maxClockDifference)
	errorBound := roundTrip / 2
	isPrecise := errorBound >= 0 && errorBound <= clockLimit/2

	verdict := clockUnknown
	switch size := ahead.Abs(); {
	case errorBound < 0: // no client measures this
	case size-errorBound > clockLimit && ahead > 0:
		verdict = clockAhead
	case size-errorBound > clockLimit:
		verdict = clockBehind
	case size < clockLimit/2 && isPrecise:
		verdict = clockAgrees
	}

	if verdict == c.last {
		if verdict != clockUnknown {
			c.verdict = verdict
		}
		if verdict != clockUnknown || isPrecise {
			c.difference, c.isKnown = ahead, true
		}
	}
	c.last = verdict
}

// nodeClock is what the leader knows about the clock of a node.
type nodeClock struct {
	clockState
	told bool // whether the events of the node said at its last heartbeat that its clock differs

	latest, previous time.Time // when the last two samples came
	changed          time.Time // when the first one of the present verdict came
}

// nodeClocks is what the heartbeats told about the clocks of all nodes.
type nodeClocks struct {
	active      int             // the nodes whose heartbeat is tracked
	differing   int             // those of them whose clock differs
	previous    []time.Time     // when each one sent the sample before its last one
	differences []time.Duration // of those that are known

	// untold are the nodes whose events seem to say something else than their clock does.
	untold map[string]nodeClock
}

// observeClock takes the sample of a node. told is whether the events of the node say that its
// clock differs. A sample about the clock of another server, the leader before, does not count.
func (h *nodeHeartbeater) observeClock(id string, sample *structs.ClockSample, told bool) {
	h.heartbeatTimersLock.Lock()
	defer h.heartbeatTimersLock.Unlock()
	timer, ok := h.heartbeatTimers[id]
	if !ok {
		return
	}
	clock := &timer.clock
	clock.told = told
	if sample == nil || sample.Server != h.srv.config.NodeID {
		return
	}
	clock.previous, clock.latest = clock.latest, time.Now()
	before := clock.verdict
	clock.observe(sample.Ahead, sample.RoundTrip)
	if clock.verdict != before {
		clock.changed = clock.previous
	}
}

func (h *nodeHeartbeater) clocks() nodeClocks {
	h.heartbeatTimersLock.Lock()
	defer h.heartbeatTimersLock.Unlock()
	clocks := nodeClocks{
		active:      len(h.heartbeatTimers),
		previous:    make([]time.Time, 0, len(h.heartbeatTimers)),
		differences: make([]time.Duration, 0, len(h.heartbeatTimers)),
		untold:      map[string]nodeClock{},
	}
	for id, timer := range h.heartbeatTimers {
		clock := &timer.clock
		if !clock.previous.IsZero() {
			clocks.previous = append(clocks.previous, clock.previous)
		}
		if clock.isKnown {
			clocks.differences = append(clocks.differences, clock.difference)
		}
		if clock.differs() {
			clocks.differing++
		}
		if clock.verdict != clockUnknown && clock.differs() != clock.told {
			clocks.untold[id] = *clock
		}
	}
	return clocks
}

// clockWatcher tells about the clocks of the nodes, for one term of the leader.
//
// The leader cannot tell whose clock is off from one node, only from many: when most of them
// differ from it by the same, it is its own. Then it says so once, and nothing about the nodes.
type clockWatcher struct {
	srv *Server

	// suspect is set while the clock of this server seems to be the one that is off, trusted is
	// when that ended. Samples from before say nothing about the nodes.
	suspect bool
	trusted time.Time
}

// watchClocks runs on the leader until stopCh is closed.
func (s *Server) watchClocks(stopCh <-chan struct{}) {
	watcher := &clockWatcher{srv: s}
	ticker := time.NewTicker(clockPassInterval)
	defer ticker.Stop()
	defer clockGauges{}.emit()
	for {
		select {
		case <-stopCh:
			return
		case <-ticker.C:
			err := panics.Pass(s.logger, "clocks", func() error { return watcher.pass(time.Now()) })
			if err != nil {
				s.logger.Error("failed to write the node events about the clocks, it is tried again", "error", err)
			}
		}
	}
}

func (w *clockWatcher) pass(now time.Time) error {
	w.srv.clockGauges().emit()
	clocks := w.srv.nodeHeartbeater.clocks()

	// The clock of this server can have been set. The first nodes that find this out must not be
	// taken for the ones that are off, so each waits until most nodes have sent two samples since
	// its clock changed. It is the same with the first nodes that a new leader hears of.
	most := clocks.active / 2
	if len(clocks.previous) <= most {
		return nil
	}
	slices.SortFunc(clocks.previous, func(a, b time.Time) int { return b.Compare(a) })
	heardSince := clocks.previous[most]

	var usual time.Duration
	if len(clocks.differences) >= minCrowd {
		slices.Sort(clocks.differences)
		usual = clocks.differences[len(clocks.differences)/2]
	}
	w.checkOwn(usual, clocks)
	if w.suspect {
		return nil
	}

	maps.DeleteFunc(clocks.untold, func(_ string, clock nodeClock) bool {
		// While the clock of this server drifts, the nodes reach the limit one by one, though
		// they agree with each other.
		isUsual := clock.differs() && (clock.difference-usual).Abs() < clockLimit/2
		return isUsual || clock.changed.After(heardSince) || !clock.previous.After(w.trusted)
	})
	return w.tellNodes(clocks, now)
}

// checkOwn finds out whether the clock of this server is the one that is off, from the difference
// that is usual among the nodes, 0 when they are too few.
func (w *clockWatcher) checkOwn(usual time.Duration, clocks nodeClocks) {
	switch {
	case !w.suspect && usual.Abs() > clockLimit:
		w.suspect = true
		w.srv.logger.Warn("the clocks of most nodes differ from that of this server in the same direction, its own clock seems to be off",
			"nodes", clocks.active, "differing", clocks.differing, "usual_difference", structs.DescribeClock(usual))
	case w.suspect && usual.Abs() < clockLimit/2:
		w.suspect, w.trusted = false, time.Now()
		w.srv.logger.Info("the clocks of most nodes agree with that of this server again")
	}
}

// tellNodes writes the events of nodes whose clock begins to differ or agrees again. What was told
// before is read from the state, so that a new leader neither repeats it nor forgets the end.
func (w *clockWatcher) tellNodes(clocks nodeClocks, now time.Time) error {
	var begins, ends []string
	events := map[string][]*structs.NodeEvent{}
	state := w.srv.State()
	for id, clock := range clocks.untold {
		if len(events) == maxClockEvents {
			break
		}
		node, err := state.NodeByID(nil, id)
		if err != nil {
			return err
		}
		if node == nil || node.ClockDiffers() == clock.differs() {
			continue
		}
		difference := structs.DescribeClock(clock.difference)
		event := structs.NewNodeEvent().SetSubsystem(structs.NodeEventSubsystemClock).SetTimestamp(now).
			AddDetail("difference", difference).
			AddDetail("leader", w.srv.config.NodeName)
		if clock.differs() {
			if last := node.LastClockEvent(); last != nil {
				if since := now.Sub(last.Timestamp); since >= 0 && since < clockEventPause {
					continue
				}
			}
			event.SetMessage(structs.NodeClockEventDiffers)
			begins = append(begins, id+" "+difference)
		} else {
			event.SetMessage(structs.NodeClockEventAgrees)
			ends = append(ends, id)
		}
		events[id] = []*structs.NodeEvent{event}
	}
	if len(events) == 0 {
		return nil
	}

	_, _, err := w.srv.raftApply(structs.UpsertNodeEventsType, &structs.EmitNodeEventsRequest{
		NodeEvents:   events,
		WriteRequest: structs.WriteRequest{Region: w.srv.config.Region},
	})
	if err != nil {
		return err
	}
	if len(begins) > 0 {
		w.srv.logger.Warn("the clocks of nodes differ from that of this server",
			"nodes", listNodes(begins), "all_differing", clocks.differing)
	}
	if len(ends) > 0 {
		w.srv.logger.Info("the clocks of nodes agree with that of this server again", "nodes", listNodes(ends))
	}
	return nil
}

// listNodes names a few of the nodes for the log. Each has an event of its own.
func listNodes(nodes []string) string {
	const maxNodes = 10
	if more := len(nodes) - maxNodes; more > 0 {
		nodes = append(nodes[:maxNodes:maxNodes], fmt.Sprintf("%d more", more))
	}
	return strings.Join(nodes, ", ")
}

// clockGauges are the metrics of the clocks, which only the leader has.
type clockGauges struct {
	nodesDiffering, serversDiffering int
	nodeMax, serverMax               time.Duration // the largest differences
}

func (s *Server) clockGauges() clockGauges {
	nodes := s.nodeHeartbeater.clocks()
	gauges := clockGauges{nodesDiffering: nodes.differing}
	for _, difference := range nodes.differences {
		gauges.nodeMax = max(gauges.nodeMax, difference.Abs())
	}
	for _, clock := range s.statsFetcher.clocks() {
		if clock.differs() {
			gauges.serversDiffering++
		}
		gauges.serverMax = max(gauges.serverMax, clock.difference.Abs())
	}
	return gauges
}

func (g clockGauges) emit() {
	metrics.SetGauge([]string{"server", "clock", "nodes_differing"}, float32(g.nodesDiffering))
	metrics.SetGauge([]string{"server", "clock", "node_difference_max_seconds"}, float32(g.nodeMax.Seconds()))
	metrics.SetGauge([]string{"server", "clock", "servers_differing"}, float32(g.serversDiffering))
	metrics.SetGauge([]string{"server", "clock", "server_difference_max_seconds"}, float32(g.serverMax.Seconds()))
}
