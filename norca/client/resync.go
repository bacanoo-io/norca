// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package client

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	hclog "github.com/hashicorp/go-hclog"
	metrics "github.com/hashicorp/go-metrics"
	"github.com/moby/sys/mountinfo"

	"github.com/bacanoo-io/norca/norca/client/allocrunner/interfaces"
	"github.com/bacanoo-io/norca/norca/client/dynamicplugins"
	cstructs "github.com/bacanoo-io/norca/norca/client/structs"
	"github.com/bacanoo-io/norca/norca/helper"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

const (
	// resyncRepeatWindow is how long after a resync the client refuses
	// another one into the same cluster history (decision 5).
	resyncRepeatWindow = 10 * time.Minute

	// resyncDestroyGrace is added to the longest kill timeout of an
	// allocation's group: the time its runner has to be destroyed before
	// the resync reports it blocked (decision 12).
	resyncDestroyGrace = 30 * time.Second

	// resyncBlockedRetry is how often the resync retries the destroy of a
	// runner that does not stop.
	resyncBlockedRetry = 30 * time.Second

	// resyncStepRetry is the base interval of the retries of a failed state
	// DB step.
	resyncStepRetry = 5 * time.Second
)

// resyncManualProcedure is the Error line of a client with auto_resync
// false that the leader told to resync. The host restart or the unmount
// comes before the removal: a stopped agent leaves the alloc-dir mounts in
// place, and removing the alloc dir through them deletes the data of the
// host volumes mounted there.
const resyncManualProcedure = "the client's state is of another cluster history and client.auto_resync is false: " +
	"resync it by hand: save the dynamic node metadata, stop the agent, restart the host " +
	"(or stop the tasks and unmount the alloc-dir mounts), remove the client state and the alloc dir " +
	"but keep client-id and secret-id in the state dir, then start the agent and apply the metadata " +
	"(see 'norca operator backup restore-bootstrap -h')"

// errResyncRunning is returned by procedure while another one runs.
var errResyncRunning = errors.New("a resync is running")

// resyncer resyncs the client with a restored cluster when the leader asks
// it to (design restore-bootstrap-surviving-clients §4.6): it stops and
// removes every allocation, adopts the cluster history and registers again
// from index 0, keeping the node's identity, metadata and plugin state.
type resyncer struct {
	c      *Client
	logger hclog.Logger

	// mu guards running, markIndex, loggedMark, resynced and
	// resyncedLoaded.
	mu sync.Mutex

	// resynced is the cluster history of the last completed resync, read
	// from the state DB once (resyncedLoaded) and set by a procedure that
	// completed.
	resynced       string
	resyncedLoaded bool

	// running is set while a procedure runs.
	running bool

	// markIndex is the mark of the last procedure started; a reply with it
	// is a repeat (failure mode 5.1).
	markIndex uint64

	// loggedMark is the last mark a refusal was logged for, so that a
	// refusal is logged once per mark and not at every heartbeat.
	loggedMark uint64

	// Test hooks. destroyTimeout replaces the deadline of a runner's
	// destroy; blockedRetry is how often a blocked destroy is retried;
	// afterStop is called once the client stopped following the servers
	// (step 4), beforeRegister before the registration with the new history
	// (step 8), beforeResume before it follows them again (step 9).
	destroyTimeout func(interfaces.AllocRunner) time.Duration
	blockedRetry   time.Duration
	afterStop      func()
	beforeRegister func()
	beforeResume   func()
}

func newResyncer(c *Client) *resyncer {
	return &resyncer{
		c:            c,
		logger:       c.logger.Named("resync"),
		blockedRetry: resyncBlockedRetry,
	}
}

// run handles the leader's resync replies until the client shuts down. A
// procedure runs in this goroutine: the replies that arrive meanwhile wait
// in the channel (or are dropped when it is full) and are repeats.
//
// It handles none before the client's run started (runStartedCh): the
// first registration, which may already bring a reply, runs while the
// state is restored, and the procedure must see every restored runner and
// a running watcher to stop. A reply waits in the channel meanwhile; its
// echo is checked against the origin stored with it, and the mark is read
// again by the confirmation.
func (r *resyncer) run() {
	select {
	case <-r.c.runStartedCh:
	case <-r.c.shutdownCh:
		return
	}

	for {
		select {
		case rr := <-r.c.resyncReplies:
			r.handle(rr.reply, &rr.sent)
		case <-r.c.shutdownCh:
			return
		}
	}
}

// handle checks a resync reply of the leader to a request that carried the
// origin sent, confirms it, persists the intent and runs the procedure
// (steps 1 to 3, then 4 to 9).
func (r *resyncer) handle(reply *structs.NodeResyncReply, sent *structs.StateOrigin) {
	c := r.c
	if reply == nil || sent == nil {
		return
	}

	// Step 1: the reply is for this node and answers the origin sent.
	if reply.NodeID != c.NodeID() {
		r.logger.Warn("ignoring a resync reply for another node",
			"node_id", reply.NodeID, "mark_index", reply.MarkIndex)
		return
	}
	if reply.Reported != *sent {
		r.logger.Warn("ignoring a resync reply that does not echo the origin sent",
			"mark_index", reply.MarkIndex,
			"reported_lineage", reply.Reported.Lineage, "reported_index", reply.Reported.Index,
			"sent_lineage", sent.Lineage, "sent_index", sent.Index)
		return
	}

	r.mu.Lock()
	repeat := r.running || reply.MarkIndex == r.markIndex
	r.mu.Unlock()
	if repeat {
		r.logger.Debug("ignoring a resync reply: a resync for it runs or ran", "mark_index", reply.MarkIndex)
		return
	}

	if !c.GetConfig().AutoResync {
		if r.firstRefusal(reply.MarkIndex) {
			r.logger.Error(resyncManualProcedure, "mark_index", reply.MarkIndex, "lineage", reply.Lineage)
		}
		return
	}

	// Decision 5: no second resync into the same cluster history soon.
	last, err := c.stateDB.GetLastResync()
	if err != nil {
		r.logger.Error("failed to read the last resync; asking again at the next heartbeat",
			"mark_index", reply.MarkIndex, "error", err)
		return
	}
	if last != nil && last.Lineage == reply.Lineage && time.Since(last.At) < resyncRepeatWindow {
		if r.firstRefusal(reply.MarkIndex) {
			r.logger.Error("refusing a repeated resync",
				"mark_index", reply.MarkIndex, "lineage", reply.Lineage,
				"last_resync", last.At, "window", resyncRepeatWindow)
		}
		return
	}

	// Step 2: the leader confirms the open mark.
	mark, err := r.confirm(reply)
	if err != nil {
		r.logger.Warn("the resync reply was not confirmed; asking again at the next heartbeat",
			"mark_index", reply.MarkIndex, "error", err)
		return
	}

	// Step 3: from here a restart resumes the procedure.
	p := &cstructs.ResyncPending{
		Lineage:   reply.Lineage,
		MarkIndex: reply.MarkIndex,
		StartedAt: time.Now(),
	}
	if err := c.stateDB.PutResyncPending(p); err != nil {
		r.logger.Error("failed to persist the resync intent; asking again at the next heartbeat",
			"mark_index", reply.MarkIndex, "error", err)
		return
	}

	r.logger.Warn("the client's state is of another cluster history: resyncing, its allocations are stopped and removed",
		"mark_index", reply.MarkIndex, "reason", mark.Reason,
		"allocs", len(c.getAllocRunners()), "lineage", reply.Lineage)

	r.logResult(reply.MarkIndex, r.procedure(p))
}

// logResult logs how the procedure of the mark markIndex ended.
func (r *resyncer) logResult(markIndex uint64, err error) {
	switch {
	case err == nil:
	case errors.Is(err, errResyncRunning):
		r.logger.Debug("a resync is running", "mark_index", markIndex)
	case errors.Is(err, errShuttingDown):
		r.logger.Info("the resync stopped at the shutdown; it resumes at the next start", "mark_index", markIndex)
	default:
		r.logger.Error("the resync failed", "mark_index", markIndex, "error", err)
	}
}

// holdForResume prepares the resume of the procedure of p, the intent a
// restart found in the state DB (failure mode 5.2). The restore calls it
// before it restores the runners. From here the procedure counts as running,
// so a reply with p's mark, as the leader gives to the first registration, is
// a repeat, and no allocation update is sent: the restored runners' updates
// are dropped. The restore then runs the runners as usual (the destroy of a
// restored runner waits for its Run) and starts resume; the client's run
// does not start the watcher, the procedure starts it at its end.
func (r *resyncer) holdForResume(p *cstructs.ResyncPending) {
	// Nothing runs a procedure before the restore: replies wait for the
	// client's run.
	_ = r.begin(p)
	r.c.pendingUpdates.suspend()
}

// resume runs the procedure of p that holdForResume prepared. Step 4 finds no
// watcher, and step 5 destroys the restored runners.
func (r *resyncer) resume(p *cstructs.ResyncPending) {
	defer r.end()
	r.logger.Warn("resuming a resync a restart interrupted: the restored allocations are stopped and removed",
		"mark_index", p.MarkIndex, "allocs", len(r.c.getAllocRunners()),
		"lineage", p.Lineage, "started_at", p.StartedAt)
	r.logResult(p.MarkIndex, r.steps(p))
}

// begin marks the procedure of p as running and its mark as the last one
// started. It returns false while another procedure runs.
func (r *resyncer) begin(p *cstructs.ResyncPending) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.running {
		return false
	}
	r.running = true
	r.markIndex = p.MarkIndex
	return true
}

// end marks the running procedure as ended.
func (r *resyncer) end() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.running = false
}

// completedLineage returns the cluster history the client last completed a
// resync into, for its heartbeats (NodeUpdateStatusRequest.Resynced): the
// leader completes an open mark of that history from it, as when the
// completing registration reached a leader that did not decide. It returns
// "" while a procedure runs, also a resumed one that has not started yet
// (its intent is in the state DB), so that no heartbeat in the middle of a
// procedure reports a completion: a procedure sets it only once its
// registration with the new history succeeded (step 8) and the resync is
// recorded (step 9), and it is reported once the procedure ended. A nil
// resyncer reports none.
func (r *resyncer) completedLineage() string {
	if r == nil {
		return ""
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.running {
		return ""
	}
	if !r.resyncedLoaded {
		pending, err := r.c.stateDB.GetResyncPending()
		if err != nil {
			r.logger.Warn("failed to read the resync intent; no completed resync is reported", "error", err)
			return ""
		}
		if pending != nil {
			// A resumed procedure has not ended yet.
			return ""
		}
		last, err := r.c.stateDB.GetLastResync()
		if err != nil {
			r.logger.Warn("failed to read the last resync; no completed resync is reported", "error", err)
			return ""
		}
		if last != nil {
			r.resynced = last.Lineage
		}
		r.resyncedLoaded = true
	}
	return r.resynced
}

// setResynced records lineage as the history of the last completed resync.
func (r *resyncer) setResynced(lineage string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.resynced, r.resyncedLoaded = lineage, true
}

// firstRefusal reports whether a refusal of markIndex is the first one, and
// records it.
func (r *resyncer) firstRefusal(markIndex uint64) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.loggedMark == markIndex {
		return false
	}
	r.loggedMark = markIndex
	return true
}

// confirm reads the client's node with a consistent read (answered by the
// leader) and returns its resync mark when it is the one of the reply.
func (r *resyncer) confirm(reply *structs.NodeResyncReply) (*structs.NodeResync, error) {
	c := r.c
	req := structs.NodeSpecificRequest{
		NodeID:   c.NodeID(),
		SecretID: c.secretNodeID(),
		QueryOptions: structs.QueryOptions{
			Region:     c.Region(),
			AllowStale: false,
			Consistent: true,
			AuthToken:  c.secretNodeID(),
		},
	}
	var resp structs.SingleNodeResponse
	if err := c.RPC("Node.GetNode", &req, &resp); err != nil {
		return nil, fmt.Errorf("reading the node: %w", err)
	}

	if resp.Node == nil {
		return nil, errors.New("the servers do not know the node")
	}
	mark := resp.Node.Resync
	switch {
	case mark == nil:
		return nil, errors.New("the node has no open resync mark")
	case mark.RequestedIndex != reply.MarkIndex:
		return nil, fmt.Errorf("the open resync mark has index %d, the reply %d", mark.RequestedIndex, reply.MarkIndex)
	case mark.Lineage != reply.Lineage:
		return nil, fmt.Errorf("the open resync mark is into cluster history %q, the reply %q", mark.Lineage, reply.Lineage)
	case mark.Manual:
		return nil, errors.New("the open resync mark asks for the manual procedure")
	}
	return mark, nil
}

// procedure runs steps 4 to 9 of the resync of p. It returns
// errResyncRunning while another one runs, and otherwise what steps returns.
func (r *resyncer) procedure(p *cstructs.ResyncPending) error {
	if !r.begin(p) {
		return errResyncRunning
	}
	defer r.end()
	return r.steps(p)
}

// steps runs steps 4 to 9 of the resync of p, which begin marked running.
// Every step can be run again, so a procedure stopped at any point (a
// shutdown, a crash) resumes from the start. It returns errShuttingDown when
// the client shuts down before it finished; failing state DB writes are
// retried.
func (r *resyncer) steps(p *cstructs.ResyncPending) error {
	c := r.c
	start := time.Now()
	logger := r.logger.With("mark_index", p.MarkIndex)

	// Step 4: no allocation update is sent and none is received any more.
	// Heartbeats go on.
	c.pendingUpdates.suspend()
	c.stopAllocWatcher()
	logger.Info("stopped following the servers")
	if r.afterStop != nil {
		r.afterStop()
	}

	// Step 5.
	destroyed, err := r.destroyRunners(logger)
	if err != nil {
		return err
	}
	logger.Info("destroyed the allocations", "allocs", len(destroyed))

	// Step 6.
	removed, err := r.removeAllocState(logger, destroyed)
	if err != nil {
		return err
	}
	logger.Info("removed the allocation state", "allocs", removed)

	if r.beforeRegister != nil {
		r.beforeRegister()
	}

	// Steps 7 and 8: the allocation state in memory is reset, the lineage
	// adopted and the registration sent under originLock. A heartbeat that
	// carries the origin of before the resync is either answered before
	// (from the open mark: a repeat) or waits and carries the new lineage.
	// The reset is done here, not before, so that no heartbeat reports the
	// old lineage at index 0, which the open mark does not cover: the
	// leader would commit a second mark (review M2). Both are idempotent,
	// so a failed registration repeats them.
	reset := false
	registered := c.retryRegister(nil, func(authToken string) error {
		c.originLock.Lock()
		defer c.originLock.Unlock()
		if err := c.setClusterLineage(p.Lineage); err != nil {
			return fmt.Errorf("storing the cluster history: %w", err)
		}
		r.resetAllocMemory()
		if !reset {
			logger.Info("reset the allocation state in memory")
			reset = true
		}
		// No runners and allocIndex 0: the origin is {p.Lineage, 0}.
		return c.registerNodeLocked(authToken)
	})
	if !registered {
		return errShuttingDown
	}
	logger.Info("registered with the cluster history", "lineage", p.Lineage)

	// Step 9.
	err = r.retryStep(logger, "recording the resync", func() error {
		return c.stateDB.PutLastResync(&cstructs.LastResync{Lineage: p.Lineage, At: time.Now()})
	})
	if err != nil {
		return err
	}
	// Reported by the heartbeats once the procedure ended (completedLineage).
	r.setResynced(p.Lineage)
	err = r.retryStep(logger, "clearing the resync intent", func() error {
		return c.stateDB.PutResyncPending(nil)
	})
	if err != nil {
		return err
	}
	if r.beforeResume != nil {
		r.beforeResume()
	}
	c.pendingUpdates.resume()
	c.startAllocWatcher()

	logger.Info("resync complete", "lineage", p.Lineage, "duration", time.Since(start))
	metrics.IncrCounter([]string{"client", "resync", "total"}, 1)
	metrics.MeasureSince([]string{"client", "resync", "duration"}, start)
	return nil
}

// retryStep runs fn until it succeeds or the client shuts down.
func (r *resyncer) retryStep(logger hclog.Logger, step string, fn func() error) error {
	for {
		err := fn()
		if err == nil {
			return nil
		}
		wait := r.c.retryIntv(resyncStepRetry)
		logger.Error("a resync step failed; retrying", "step", step, "error", err, "retry", wait)
		timer, stop := helper.NewSafeTimer(wait)
		select {
		case <-timer.C:
			stop()
		case <-r.c.shutdownCh:
			stop()
			return errShuttingDown
		}
	}
}

// destroyRunners destroys every runner of the client (step 5): first the
// ones the garbage collector holds (terminal), then those that provide no
// CSI plugin, then the plugin ones, so that the node plugins are still up
// while the volumes are unpublished. It waits for each runner and returns
// the IDs of their allocations.
func (r *resyncer) destroyRunners(logger hclog.Logger) ([]string, error) {
	c := r.c
	seen := make(map[string]struct{})
	var collected, plain, plugins []interfaces.AllocRunner

	// The collector does not wait for the runners it collects.
	for _, ar := range c.garbageCollector.collectAll() {
		id := ar.Alloc().ID
		if _, ok := seen[id]; !ok {
			seen[id] = struct{}{}
			collected = append(collected, ar)
		}
	}
	for id, ar := range c.getAllocRunners() {
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		if allocProvidesCSIPlugin(ar.Alloc()) {
			plugins = append(plugins, ar)
		} else {
			plain = append(plain, ar)
		}
	}

	for _, wave := range [][]interfaces.AllocRunner{collected, plain, plugins} {
		if err := r.destroyWave(logger, wave); err != nil {
			return nil, err
		}
	}

	ids := make([]string, 0, len(seen))
	for id := range seen {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids, nil
}

// destroyWave destroys the runners together and waits for each.
func (r *resyncer) destroyWave(logger hclog.Logger, wave []interfaces.AllocRunner) error {
	deadlines := make([]time.Time, len(wave))
	for i, ar := range wave {
		ar.Destroy()
		deadlines[i] = time.Now().Add(r.destroyTimeoutOf(ar))
	}
	for i, ar := range wave {
		if err := r.waitDestroyed(logger, ar, deadlines[i]); err != nil {
			return err
		}
	}
	return nil
}

// destroyTimeoutOf is how long the runner has to be destroyed: what its
// group takes to stop normally, plus resyncDestroyGrace. A group stops after
// its shutdown_delay, and each task after its own shutdown_delay and its
// kill timeout (capped by the client's max_kill_timeout), so that is the
// group's delay plus the longest delay and kill timeout of a task. A long
// shutdown_delay thus does not raise a false "resync blocked".
func (r *resyncer) destroyTimeoutOf(ar interfaces.AllocRunner) time.Duration {
	if r.destroyTimeout != nil {
		return r.destroyTimeout(ar)
	}
	maxKill := r.c.GetConfig().MaxKillTimeout
	var stop time.Duration
	alloc := ar.Alloc()
	if alloc != nil && alloc.Job != nil {
		if tg := alloc.Job.LookupTaskGroup(alloc.TaskGroup); tg != nil {
			var longestTask time.Duration
			for _, task := range tg.Tasks {
				kill := task.KillTimeout
				if maxKill > 0 {
					kill = min(kill, maxKill)
				}
				longestTask = max(longestTask, task.ShutdownDelay+kill)
			}
			stop = longestTask
			if tg.ShutdownDelay != nil {
				stop += *tg.ShutdownDelay
			}
		}
	}
	return stop + resyncDestroyGrace
}

// waitDestroyed waits until the runner is destroyed. At the deadline the
// resync is blocked (decision 12): it logs that at Error, tells the
// operator once through a node event, and retries the destroy every
// blockedRetry until the runner is destroyed or the client shuts down. The
// state and alloc dir of the allocation stay until then.
func (r *resyncer) waitDestroyed(logger hclog.Logger, ar interfaces.AllocRunner, deadline time.Time) error {
	timer, stop := helper.NewSafeTimer(time.Until(deadline))
	defer stop()

	notified := false
	for {
		select {
		case <-ar.DestroyCh():
			return nil
		case <-r.c.shutdownCh:
			return errShuttingDown
		case <-timer.C:
		}

		allocID := ar.Alloc().ID
		task := blockedTaskName(ar)
		logger.Error("an allocation does not stop: the resync waits and keeps its state and alloc dir",
			"alloc_id", allocID, "task", task, "retry", r.blockedRetry)
		if !notified {
			// Once per runner: the node keeps only its latest events.
			r.c.triggerNodeEvent(structs.NewNodeEvent().
				SetSubsystem(structs.NodeEventSubsystemCluster).
				SetMessage(fmt.Sprintf("resync blocked: allocation %s, task %s does not stop", allocID, task)))
			notified = true
		}
		ar.Destroy()
		timer.Reset(r.blockedRetry)
	}
}

// blockedTaskName names a task of the runner that has not stopped: the
// first by name that is not dead, or the first of its group when all are.
func blockedTaskName(ar interfaces.AllocRunner) string {
	alloc := ar.Alloc()
	var names []string
	if alloc != nil && alloc.Job != nil {
		if tg := alloc.Job.LookupTaskGroup(alloc.TaskGroup); tg != nil {
			for _, task := range tg.Tasks {
				names = append(names, task.Name)
			}
		}
	}
	if len(names) == 0 {
		return "unknown"
	}
	slices.Sort(names)

	var states map[string]*structs.TaskState
	if s := ar.AllocState(); s != nil {
		states = s.TaskStates
	}
	for _, name := range names {
		if ts := states[name]; ts == nil || ts.State != structs.TaskStateDead {
			return name
		}
	}
	return names[0]
}

// removeAllocState removes what the destroyed allocations left (step 6):
// their check results, the dynamic plugin registry entries of the plugins
// they ran, every allocation bucket of the state DB and the contents of the
// alloc dir. The allocations are the destroyed ones and those the state DB
// still holds. It returns how many there were.
func (r *resyncer) removeAllocState(logger hclog.Logger, destroyed []string) (int, error) {
	c := r.c
	ids := make(map[string]struct{}, len(destroyed))
	for _, id := range destroyed {
		ids[id] = struct{}{}
	}
	err := r.retryStep(logger, "reading the allocation state", func() error {
		allocs, allocErrs, err := c.stateDB.GetAllAllocations()
		if err != nil {
			return err
		}
		for _, alloc := range allocs {
			ids[alloc.ID] = struct{}{}
		}
		for id := range allocErrs {
			ids[id] = struct{}{}
		}
		return nil
	})
	if err != nil {
		return 0, err
	}

	// These go first: they are found by the allocation IDs, which a
	// restart reads from the state DB as long as it holds them.
	for id := range ids {
		if err := c.checkStore.Purge(id); err != nil {
			logger.Warn("failed to remove the check results of an allocation", "alloc_id", id, "error", err)
		}
	}
	r.deregisterPlugins(logger, ids)

	err = r.retryStep(logger, "removing the allocation state", c.stateDB.DeleteAllAllocations)
	if err != nil {
		return 0, err
	}
	r.emptyAllocDir(logger)
	c.GetConfig().DynamicIDs.Sweep(c.hasAllocDir)
	return len(ids), nil
}

// deregisterPlugins removes the dynamic plugin registry entries of the
// plugins the allocations ran.
func (r *resyncer) deregisterPlugins(logger hclog.Logger, allocIDs map[string]struct{}) {
	registry := r.c.dynamicRegistry
	for _, ptype := range []string{dynamicplugins.PluginTypeCSIController, dynamicplugins.PluginTypeCSINode} {
		// ListPlugins gives the latest entry of every name; the others
		// are found by allocation.
		for _, info := range registry.ListPlugins(ptype) {
			for id := range allocIDs {
				if _, err := registry.PluginForAlloc(ptype, info.Name, id); err != nil {
					continue
				}
				if err := registry.DeregisterPlugin(ptype, info.Name, id); err != nil {
					logger.Warn("failed to deregister the plugin of an allocation",
						"plugin_type", ptype, "plugin", info.Name, "alloc_id", id, "error", err)
				}
			}
		}
	}
}

// emptyAllocDir removes the children of the alloc dir and keeps the dir. A
// child with a mount at or below it is kept and logged: removing through a
// mount the destroy did not unmount would delete what it mounts.
func (r *resyncer) emptyAllocDir(logger hclog.Logger) {
	dir := r.c.GetConfig().AllocDir
	if dir == "" {
		return
	}
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		dir = resolved
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			logger.Error("failed to read the alloc dir; it is not emptied", "alloc_dir", dir, "error", err)
		}
		return
	}
	mounts, err := mountinfo.GetMounts(mountinfo.PrefixFilter(dir))
	if err != nil {
		logger.Error("failed to read the mounts; the alloc dir is not emptied", "alloc_dir", dir, "error", err)
		return
	}
	for _, entry := range entries {
		path := filepath.Join(dir, entry.Name())
		if mount := mountAtOrBelow(mounts, path); mount != "" {
			logger.Error("kept a path of the alloc dir with a mount in it", "path", path, "mount", mount)
			continue
		}
		if err := os.RemoveAll(path); err != nil {
			logger.Error("failed to remove a path of the alloc dir", "path", path, "error", err)
		}
	}
}

// mountAtOrBelow returns a mount point of mounts that is path or below it,
// "" when there is none.
func mountAtOrBelow(mounts []*mountinfo.Info, path string) string {
	for _, m := range mounts {
		if m.Mountpoint == path || strings.HasPrefix(m.Mountpoint, path+string(filepath.Separator)) {
			return m.Mountpoint
		}
	}
	return ""
}

// resetAllocMemory forgets the destroyed allocations (step 7): the runner
// map, the invalid allocations, the garbage collector's queue and the
// watcher's index, so that the watcher starts from index 0 as at a fresh
// start.
func (r *resyncer) resetAllocMemory() {
	c := r.c
	c.allocLock.Lock()
	clear(c.allocs)
	c.allocLock.Unlock()

	c.invalidAllocsLock.Lock()
	clear(c.invalidAllocs)
	c.invalidAllocsLock.Unlock()

	c.garbageCollector.allocRunners.Clear()
	c.allocIndex.Store(0)
}

// allocProvidesCSIPlugin reports whether a task of the allocation's group
// runs a CSI plugin.
func allocProvidesCSIPlugin(a *structs.Allocation) bool {
	if a == nil || a.Job == nil {
		return false
	}
	tg := a.Job.LookupTaskGroup(a.TaskGroup)
	if tg == nil {
		return false
	}
	for _, task := range tg.Tasks {
		if task.CSIPluginConfig != nil {
			return true
		}
	}
	return false
}
