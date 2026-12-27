// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package rebalancer

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/bacanoo-io/norca/norca/helper/panics"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/hashicorp/go-hclog"
	metrics "github.com/hashicorp/go-metrics"
)

// maxStatusSkips is the number of skips Status keeps.
const maxStatusSkips = 1000

// The reasons of the skips the controller adds to those of the view and
// the planner.
const (
	reasonMaxConcurrent     = "max_concurrent_drains reached"
	reasonRestoreOperator   = structs.RebalanceRestoreReasonOperator
	reasonRestoreClientAway = structs.RebalanceRestoreReasonClientAway
	reasonRestoreChanged    = "not restored: the node changed since the pass read it"
	reasonDryRunRestore     = "not restored in dry_run"
	reasonDryRunCancel      = "not canceled in dry_run: "
	reasonStartChanged      = "not started: since the pass read it, the node started draining or is no candidate any more, or its allocations or their jobs changed"
	reasonCancelChanged     = "not canceled: the drain completed or changed since the pass read it"
	reasonProtectedCancel   = `node protected: ` + structs.NodeMetaRebalanceProtect + ` = "true"`
)

// Applier writes the decisions of a pass to the region. It writes no
// allocation and sets no placement hint: the drainer sets the hint of a
// rebalance drain from its meta.
type Applier interface {
	// StartDrain starts a drain of the node with the meta, never forced
	// and leaving the system jobs.
	StartDrain(nodeID string, meta map[string]string) error

	// CancelDrain cancels the drain of the node, makes it eligible and
	// replaces the meta of the drain with meta.
	CancelDrain(nodeID string, meta map[string]string) error

	// MarkEligible makes the node eligible after its completed rebalance
	// drain. It returns structs.ErrRebalanceDrainChanged, and writes
	// nothing, when structs.Node.CheckRebalanceRestore refuses the node as
	// it is at the write.
	MarkEligible(nodeID string) error
}

// Deps are the dependencies of the controller.
type Deps struct {
	// Snapshot returns the state a pass of the loop reads. It must return
	// a state snapshot, never the live store: BuildView reads each
	// StateReader method in its own read transaction, and only a snapshot
	// gives the pass one consistent cut of the region. A pass that
	// canceled or restored a drain calls it again before it plans, so the
	// snapshot must show the writes the Applier made. A pass and a move also
	// call it right before each start of a drain (recheck).
	Snapshot func() (StateReader, error)

	// Applier writes the decisions.
	Applier Applier

	// Publish publishes an event of the topic Rebalance. Nil publishes
	// nothing.
	Publish func(eventType string, ev *structs.RebalanceEvent)

	// Now is the clock of the decisions. Nil is time.Now.
	Now func() time.Time

	// WriteHold is how long a write that failed with an unknown outcome
	// may still apply after the Applier returned its error: an Applier
	// that gives up waiting for a write leaves it running. After a start
	// of a manual move or of a pass that failed so, a disabled loop stays
	// up until it ran a pass on a snapshot taken WriteHold or more, by
	// Now, after the failure. Zero holds it no longer than that failure
	// itself.
	WriteHold time.Duration
}

// Status is what the controller knows after its last pass.
type Status struct {
	// Enabled, DryRun and Scope are those of the configuration of the pass.
	Enabled, DryRun bool
	Scope           string

	// Supervising is set when the pass ran with the rebalancer disabled,
	// only to supervise and restore its drains, those of manual moves and
	// those left from before it was disabled.
	Supervising bool

	// LastPass is when the last pass ran, by the clock of Deps.Now, and
	// LastPassDuration how long it took.
	LastPass         time.Time
	LastPassDuration time.Duration

	// LastError is the error of the last pass, "" for none.
	LastError string

	// Fragmentation is the fragmentation of every pool x datacenter that
	// has a node, by pool and datacenter.
	Fragmentation []UnitFragmentation

	// Plans are the plans of the pass, in the order their drains start.
	Plans []*Plan

	// Skips are the units and nodes the pass made no plan or write for,
	// in the order of the pass: the restores, the units of the view, the
	// skips of the planner by unit, then the units whose blocked work gets the
	// drain of another one, then the plans over max_concurrent_drains. A skip
	// of a node carries the datacenter of the node, with the region scope too.
	// At most maxStatusSkips; SkipsDropped counts the rest.
	Skips        []Skip
	SkipsDropped int

	// Drains are the running rebalance drains, by node ID, then those the
	// pass started.
	Drains []DrainStatus

	// Cooldowns are the nodes in their cooldown, by node ID.
	Cooldowns []Cooldown

	// DatacenterChanges are the allocations the drains of the rebalancer moved
	// to another datacenter, by drained node and allocation (datacenterChanges).
	DatacenterChanges []DatacenterChange

	// BlockedWork is the work that waits for room with TriggerBlocked, in the
	// order of View.Blocked, and what the pass found out about it; nil when the
	// pass did not come to its planning. At most maxStatusWork;
	// BlockedWorkDropped counts the rest.
	BlockedWork        []BlockedWorkStatus
	BlockedWorkDropped int

	// BlockedWorkChecked is whether the pass looked for room for blocked work.
	BlockedWorkChecked bool
}

// UnitFragmentation is the fragmentation of a pool x datacenter.
type UnitFragmentation struct {
	NodePool, Datacenter string
	Frag
}

// DrainStatus is a running rebalance drain.
type DrainStatus struct {
	NodeID, NodeName string
	StartedAt        time.Time
	Meta             map[string]string
}

// Cooldown is a node the rebalancer does not drain before Until.
type Cooldown struct {
	NodeID, NodeName string
	Until            time.Time

	// DrainBy is the accessor of the last drain of the node
	// (LastDrain.AccessorID): "rebalancer" for a drain of the rebalancer,
	// a drain the pass started too; the accessor ID of an ACL token;
	// "alloc:<ID>" for a workload identity; "autoscaler" for the node
	// scaler; the bare node ID for an update by the node of a drain that
	// was not its own, with ACLs on, and with ACLs off too when the node's
	// shutdown drain met a drain that started after the server checked the
	// request (see structs.DrainMetadata.AccessorID); "node:<ID>" when the
	// node's own shutdown drain followed the drain that started the
	// cooldown; "" with ACLs off or the anonymous token.
	DrainBy string

	// BackedOff is set when the drain is the rebalancer's and it canceled
	// the drain itself; CancelReason is why.
	BackedOff    bool
	CancelReason string
}

// Copy returns a deep copy of the status.
func (s *Status) Copy() *Status {
	if s == nil {
		return nil
	}
	c := *s
	c.Fragmentation = slices.Clone(s.Fragmentation)
	c.Skips = slices.Clone(s.Skips)
	c.Cooldowns = slices.Clone(s.Cooldowns)
	c.DatacenterChanges = slices.Clone(s.DatacenterChanges)
	c.BlockedWork = slices.Clone(s.BlockedWork)
	c.Plans = nil
	for _, p := range s.Plans {
		pc := *p
		pc.Moves = slices.Clone(p.Moves)
		pc.Hints = maps.Clone(p.Hints)
		if p.Work != nil {
			work := *p.Work
			work.Datacenters = slices.Clone(p.Work.Datacenters)
			pc.Work = &work
		}
		c.Plans = append(c.Plans, &pc)
	}
	c.Drains = nil
	for _, d := range s.Drains {
		d.Meta = maps.Clone(d.Meta)
		c.Drains = append(c.Drains, d)
	}
	return &c
}

// Rebalancer is the controller of the rebalancer. On the leader, while it
// is enabled, its loop takes a state snapshot every interval and runs
// Reconcile on it: it supervises the rebalance drains, restores the nodes
// whose drain completed, and starts the drains of the best plans.
//
// Disabled, the loop supervises: it runs while drains of the rebalancer
// exist (a manual move starts one, see Move), cancels and restores them as
// above, plans and starts nothing, and stops itself once no work of the
// rebalancer is left (OwnWork). It probes for such work when the server
// becomes the leader and at a reload, so that a new leader takes over the
// drains of the old one.
//
// The rebalancer touches only its own drains: those whose last drain has
// the accessor "rebalancer" and the meta norca.rebalance = "true".
//
// Dry run writes nothing at all: a pass decides and publishes, but starts,
// cancels and restores nothing. A reload that turns dry_run on while a
// rebalance drain runs therefore also suspends the cancel of that drain
// (after drain_timeout or a blocked evaluation) and its restore, until
// dry_run is off again.
type Rebalancer struct {
	logger hclog.Logger
	deps   Deps

	// newSimulation starts the simulation of one drain on a state snapshot.
	// Only tests replace it, and set unitChecks and passChecks, the limits of
	// the Budget of a pass, 0 for the defaults.
	newSimulation func(s StateReader) Simulation
	unitChecks    int
	passChecks    int

	// pass serializes the passes and the manual moves, and guards prevSkips,
	// prevChanges, prevEpoch, simulated, windows and turn: the skips of the
	// previous pass, the allocations of its datacenter changes, the epoch of the
	// loop it ran in, by unit the candidates the next pass simulates last
	// (simulatedAfter) and the blocked works it checks, and the unit it begins
	// with. A pass of the loop and a move take their snapshot while they hold it,
	// so that each sees the drains the other started (R7). It is taken before l,
	// never while l is held. The loop waits for it with its context
	// (passLock.LockContext), so that stopping or replacing a loop never waits for
	// a move in flight.
	pass        passLock
	prevSkips   map[skipKey]struct{}
	prevChanges map[string]struct{}
	prevEpoch   uint64
	simulated   map[unitKey]map[string]bool
	windows     map[unitKey]workWindow
	turn        unitTurn

	// l guards the fields below.
	l      sync.Mutex
	cfg    *Config
	leader bool
	cancel context.CancelFunc
	doneCh chan struct{}
	status *Status

	// epoch counts the starts of the loop. A pass of another epoch than
	// the previous one publishes every skip and datacenter change again and
	// forgets simulated, windows and turn.
	epoch uint64

	// pending asks the loop of a disabled rebalancer to run: set by the
	// leadership, a reload into disabled and a move that started a drain,
	// cleared by the loss of leadership and the self-stop of the loop.
	pending bool

	// moves counts the drains started by manual moves, and the starts whose
	// outcome is unknown. A loop that found no work stops itself only when
	// no move started a drain since it read the count.
	moves uint64

	// cancelMove ends the simulation of the manual move that holds pass. The
	// loss of leadership calls it, so that it does not wait for a long one.
	// Nil before the first move, and without effect after the move.
	cancelMove context.CancelCauseFunc

	// movesWaiting are the manual moves that wait for pass, each with the
	// channel it closes when it took pass or gave up. stopPlanning ends the
	// planning of the pass that holds pass, nil when it does not plan or must
	// not be stopped. See lockForMove and planContext.
	movesWaiting map[chan struct{}]struct{}
	stopPlanning context.CancelCauseFunc

	// holdUntil is when the last write of a move or a pass with an unknown
	// outcome can no longer apply (nodeWrite.until). A loop that found no work stops
	// itself only on a snapshot taken at or after it.
	holdUntil time.Time

	// unsettled are the writes with an unknown outcome, the last one of each node
	// ID. See write and settle. The lock pass guards it.
	unsettled map[string]*nodeWrite
}

// New returns the controller of cfg, not running: SetLeader starts it.
// A nil cfg is DefaultConfig.
func New(logger hclog.Logger, cfg *Config, deps *Deps) (*Rebalancer, error) {
	if deps == nil || deps.Snapshot == nil {
		return nil, errors.New("rebalancer: Deps.Snapshot is required")
	}
	if deps.Applier == nil {
		return nil, errors.New("rebalancer: Deps.Applier is required")
	}
	if logger == nil {
		logger = hclog.NewNullLogger()
	}
	if cfg == nil {
		cfg = DefaultConfig()
	}
	d := *deps
	if d.Now == nil {
		d.Now = time.Now
	}
	// Every time that is reported is in UTC, as those of the state.
	now := d.Now
	d.Now = func() time.Time { return now().UTC() }
	logger = logger.Named("rebalancer")
	return &Rebalancer{
		logger: logger,
		deps:   d,
		cfg:    cfg.Copy(),
		pass:   make(passLock, 1),

		movesWaiting: map[chan struct{}]struct{}{},
		unsettled:    map[string]*nodeWrite{},
		newSimulation: func(s StateReader) Simulation {
			return newPlacementSimulation(logger, s)
		},
	}, nil
}

// passLock is a mutex whose wait the loop can give up when its context is
// canceled, unlike sync.Mutex: a loop stopped or replaced while a move holds
// the lock ends at once, and SetConfig does not wait for the move.
type passLock chan struct{}

// Lock takes the lock.
func (p passLock) Lock() { p <- struct{}{} }

// Unlock releases the lock.
func (p passLock) Unlock() { <-p }

// LockContext takes the lock unless ctx is canceled first, and returns
// whether it took it. A ctx canceled by the time it took the lock releases
// it again and returns false.
func (p passLock) LockContext(ctx context.Context) bool {
	select {
	case p <- struct{}{}:
	case <-ctx.Done():
		return false
	}
	if ctx.Err() != nil {
		p.Unlock()
		return false
	}
	return true
}

// SetLeader starts the loop when the server becomes the leader, and stops
// it when the server loses leadership. Disabled, the loop first probes for
// drains of the rebalancer, and stops itself when there are none. Stopping
// waits for a running pass and a move in flight to end; both stop simulating
// at their next allocation.
func (r *Rebalancer) SetLeader(leader bool) {
	r.l.Lock()
	r.leader = leader
	r.pending = leader
	if !leader && r.cancelMove != nil {
		r.cancelMove(ErrNotLeader)
	}
	stopped := r.reconcileLocked(false)
	r.l.Unlock()

	if stopped != nil {
		<-stopped
	}
	if !leader {
		// A barrier: a move in flight holds pass until it ends. A move
		// that sees leader false afterwards refuses. Another leader decides
		// about the nodes from now on, so nothing of this term is left for the
		// next one of this server.
		r.pass.Lock()
		clear(r.unsettled)
		r.l.Lock()
		r.status = nil
		r.l.Unlock()
		r.pass.Unlock()
	}
}

// SetConfig applies a reloaded configuration: the loop restarts when the
// configuration changed. Disabled, the loop probes for drains of the
// rebalancer and supervises them, and stops itself when there are none.
// Stopping waits for a running pass to end. A nil cfg is ignored.
func (r *Rebalancer) SetConfig(cfg *Config) {
	if cfg == nil {
		return
	}

	r.l.Lock()
	changed := !configEqual(r.cfg, cfg)
	r.cfg = cfg.Copy()
	if !cfg.Enabled {
		r.pending = true
	}
	stopped := r.reconcileLocked(changed)
	r.l.Unlock()

	if stopped != nil {
		<-stopped
	}
}

// Leader returns whether the rebalancer is the leader's: SetLeader(true) is
// in effect.
func (r *Rebalancer) Leader() bool {
	r.l.Lock()
	defer r.l.Unlock()
	return r.leader
}

// Running returns whether the loop runs. SetLeader and SetConfig start or
// stop it before they return. With enabled = false the loop also runs while
// drains of the rebalancer exist, and for the probe after SetLeader(true)
// and a reload; it stops itself after the probe or a pass that leaves no
// such work. So right after SetLeader(true) or SetConfig with the
// rebalancer disabled, Running may be true for a moment: wait for the
// self-stop rather than expect false at once.
func (r *Rebalancer) Running() bool {
	r.l.Lock()
	defer r.l.Unlock()
	return r.cancel != nil
}

// Status returns a copy of the status of the last pass, nil before the
// first.
func (r *Rebalancer) Status() *Status {
	r.l.Lock()
	defer r.l.Unlock()
	return r.status.Copy()
}

// reconcileLocked starts or stops the loop to match the leadership, the
// configuration and pending, and returns the done channel of a loop it
// stopped, which the caller waits on after releasing the lock. The lock l
// must be held.
func (r *Rebalancer) reconcileLocked(restart bool) <-chan struct{} {
	shouldRun := r.leader && (r.cfg.Enabled || r.pending)

	var stopped chan struct{}
	if r.cancel != nil && (!shouldRun || restart) {
		r.logger.Info("stopping the rebalancer")
		r.cancel()
		stopped = r.doneCh
		r.cancel, r.doneCh = nil, nil
	}

	if shouldRun && r.cancel == nil {
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		r.cancel, r.doneCh = cancel, done
		r.epoch++
		go r.run(ctx, r.cfg.Interval, r.cfg.Enabled, done)
	}
	return stopped
}

// run is the loop: a pass over a fresh snapshot every interval, until ctx
// is canceled. With enabled false the loop supervises: it probes for work
// of the rebalancer at once, and stops itself after the probe or a pass
// that leaves none (stopIdle). The configuration of the loop never changes
// while it runs: a reload that changes it restarts the loop.
func (r *Rebalancer) run(ctx context.Context, interval time.Duration, enabled bool, done chan struct{}) {
	defer close(done)

	if interval <= 0 {
		r.logger.Error("the rebalancer does not run: its interval is not positive", "interval", interval)
		return
	}
	if enabled {
		r.logger.Info("starting the rebalancer", "interval", interval)
	} else {
		r.logger.Info("starting the rebalancer to supervise its drains", "interval", interval)
		if r.probe(ctx, done) {
			return
		}
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}

		moves := r.moveCount()
		work, at := r.loopPass(ctx)
		if !enabled && !work && ctx.Err() == nil && r.stopIdle(done, moves, at) {
			return
		}
	}
}

// loopPass runs one pass of the loop. A manual move that waits stops the pass
// while it plans: the move runs then, and the pass starts over at once on a
// fresh snapshot, not only at the next tick. After maxPassStops stops the pass
// plans to its end.
//
// It returns what tryPass returns of the last try.
func (r *Rebalancer) loopPass(ctx context.Context) (bool, time.Time) {
	for stops := 0; ; stops++ {
		work, at, err := r.tryPass(ctx, stops < maxPassStops)
		if !errors.Is(err, errMoveWaiting) {
			return work, at
		}
		r.logger.Debug("a manual move stopped the pass while it planned", "stops", stops+1)
		r.letMovesIn(ctx)
	}
}

// tryPass is one try of loopPass. It takes the snapshot only once it
// holds pass, so that it sees the drain of a move that ran just before it
// (R7). It returns whether work of the rebalancer is left after the pass,
// true when the pass did not find out, and the time by Deps.Now before the
// snapshot was taken. A loop stopped while it waits for pass runs no pass. The
// error is that of the pass; tryPass logs it, except errMoveWaiting.
// stoppable is that of reconcilePass.
func (r *Rebalancer) tryPass(ctx context.Context, stoppable bool) (bool, time.Time, error) {
	if !r.pass.LockContext(ctx) {
		return true, time.Time{}, ctx.Err()
	}
	defer r.pass.Unlock()

	at, work := r.deps.Now(), true
	err := r.guard(func() error {
		snap, err := r.deps.Snapshot()
		if err != nil {
			r.logger.Error("failed to take a state snapshot", "error", err)
			err = fmt.Errorf("rebalancer: taking a state snapshot: %w", err)
			r.setError(err)
			return err
		}
		_, work, err = r.reconcilePass(ctx, snap, stoppable)
		if err != nil && ctx.Err() == nil && !errors.Is(err, errMoveWaiting) {
			r.logger.Error("the rebalancer pass failed", "error", err)
		}
		return err
	})
	return work, at, err
}

// guard runs a pass, or the probe, and returns its error. After a panic the error is in
// the status too, and the loop goes on at its next interval.
func (r *Rebalancer) guard(pass func() error) error {
	err := panics.Pass(r.logger, "rebalancer", pass)
	if errors.Is(err, panics.ErrPass) {
		r.setError(err)
	}
	return err
}

// probe looks for work of the rebalancer when the loop of a disabled
// rebalancer starts, and stops the loop when there is none. It returns
// whether the loop is to end. It takes its snapshot while it holds pass, as
// loopPass does: a reload into disabled starts the new loop before the pass
// of the old one ended, and a write of that pass still in flight would
// otherwise land after the probe found no work, unsupervised. That pass
// arms holdUntil when its start fails with an unknown outcome. A move waits
// for the probe too: after it, the move finds the loop up, or stopped and
// starts it again.
//
// The probe waits for pass with the context of its loop: a loop stopped or
// replaced meanwhile (SetLeader, SetConfig) ends without the probe, so they
// never wait for a move in flight through it. They wait for the done of the
// loop without holding pass, and the holders of pass (a pass, a move) never
// wait for a loop, so a probe waiting on pass deadlocks with none of them.
func (r *Rebalancer) probe(ctx context.Context, done chan struct{}) bool {
	if !r.pass.LockContext(ctx) {
		return true
	}
	defer r.pass.Unlock()

	moves := r.moveCount()
	at, work := r.deps.Now(), true
	_ = r.guard(func() error {
		snap, err := r.deps.Snapshot()
		if err != nil {
			r.logger.Error("failed to take a state snapshot", "error", err)
			r.setError(fmt.Errorf("rebalancer: taking a state snapshot: %w", err))
			return nil
		}
		r.l.Lock()
		cfg := r.cfg.Copy()
		r.l.Unlock()
		if err = r.settle(snap, at); err == nil {
			work, err = OwnWork(snap, cfg)
		}
		if err != nil {
			work = true
			r.logger.Error("failed to look for drains of the rebalancer", "error", err)
		}
		return nil
	})
	return !work && r.stopIdle(done, moves, at)
}

// holdLocked extends holdUntil to hold; an earlier hold changes nothing.
// The lock l must be held.
func (r *Rebalancer) holdLocked(hold time.Time) {
	if hold.After(r.holdUntil) {
		r.holdUntil = hold
	}
}

// moveCount returns the count of the drains started by manual moves.
func (r *Rebalancer) moveCount() uint64 {
	r.l.Lock()
	defer r.l.Unlock()
	return r.moves
}

// stopIdle stops the loop of a disabled rebalancer that found no work, when
// no move started a drain since the loop read the count moves and the
// snapshot that found no work was taken (at, by Deps.Now) no earlier than
// holdUntil, and returns whether the loop is to end. It stops the loop only
// while done is still
// the loop's channel: it clears pending, cancels the loop and clears its
// cancel and done channel, and the deferred close of done in run follows.
// When done is another loop's, this loop was stopped or replaced: it
// changes nothing and the loop ends.
func (r *Rebalancer) stopIdle(done chan struct{}, moves uint64, at time.Time) bool {
	r.l.Lock()
	defer r.l.Unlock()

	if r.moves != moves || at.Before(r.holdUntil) {
		return false
	}
	if r.doneCh != done {
		return true
	}
	r.logger.Info("stopping the rebalancer: no drain of the rebalancer is left to supervise")
	r.pending = false
	r.cancel()
	r.cancel, r.doneCh = nil, nil
	return true
}

// setError records an error of the loop outside a pass in the status.
func (r *Rebalancer) setError(err error) {
	r.l.Lock()
	defer r.l.Unlock()
	if r.status == nil {
		r.status = &Status{Enabled: r.cfg.Enabled, DryRun: r.cfg.DryRun, Scope: r.cfg.Scope}
	}
	r.status.LastError = err.Error()
}

// Reconcile runs one pass over s, in the order of the drain life cycle:
// supervise the rebalance drains, restore the nodes whose drain completed,
// then measure, plan and start drains. It never runs two passes at once,
// and it makes no write once ctx is canceled: it returns nil and ctx.Err()
// then, publishes no more decisions and keeps the status of the last pass.
// A write in flight when ctx is canceled still publishes its event when it
// succeeds.
// Errors of single writes do not stop the pass; they are returned joined with the
// error that ended it.
// s should be a state snapshot (see Deps.Snapshot). After a cancel or a
// restore that succeeded, the pass plans from a fresh Deps.Snapshot; when
// that fails it plans nothing and returns the error. A waiting manual move
// does not stop it, unlike a pass of the loop.
//
// With the rebalancer disabled the pass only supervises and restores: it
// plans, starts, measures and skips no unit (Status.Supervising).
func (r *Rebalancer) Reconcile(ctx context.Context, s StateReader) (*Status, error) {
	r.pass.Lock()
	defer r.pass.Unlock()

	st, _, err := r.reconcilePass(ctx, s, false)
	return st, err
}

// reconcilePass is Reconcile with pass held. It also returns whether work of
// the rebalancer is left after a pass of a disabled rebalancer (ownWork);
// it is true with the rebalancer enabled and when the pass did not find
// out.
//
// A stoppable pass ends with errMoveWaiting when a manual move waits while
// it plans. As after a canceled ctx, the status, the events and what the next
// pass remembers are then as if it had not planned; only its cancels and
// restores, with their events, stay. The errors of those are only logged: the pass
// that follows makes every such write again that is still due, so one that keeps
// failing is in the status of that pass.
func (r *Rebalancer) reconcilePass(ctx context.Context, s StateReader, stoppable bool) (*Status, bool, error) {
	wall := time.Now()
	defer metrics.MeasureSince([]string{"rebalancer", "reconcile"}, wall)

	r.l.Lock()
	cfg := r.cfg.Copy()
	epoch := r.epoch
	r.l.Unlock()

	p := &pass{r: r, ctx: ctx, s: s, cfg: cfg, now: r.deps.Now(), stoppable: stoppable, ownWork: true}
	if epoch == r.prevEpoch {
		p.simulated, p.windows, p.turn = r.simulated, r.windows, r.turn
	}
	// A pass that is stopped, or panics, tells the errors of its writes in no other way.
	told := false
	defer func() {
		if told {
			return
		}
		for _, err := range p.errs {
			r.logger.Error("the stopped rebalancer pass had an error", "error", err)
		}
	}()
	err := p.run()
	if stopped := ctx.Err(); stopped != nil {
		return nil, true, stopped
	}
	if errors.Is(err, errMoveWaiting) {
		return nil, true, errMoveWaiting
	}

	if p.complete {
		r.simulated, r.windows, r.turn = p.simulatedNext, p.windowsNext, p.turnNext
		if epoch != r.prevEpoch {
			r.prevSkips, r.prevChanges = nil, nil
		}
		r.publishDatacenterChanges(p)
		r.publishSkips(p)
		r.prevEpoch = epoch
	}

	st := p.status()
	st.LastPassDuration = time.Since(wall)
	if err != nil {
		st.LastError = err.Error()
	}

	r.l.Lock()
	r.status = st.Copy()
	r.l.Unlock()
	told = true
	return st, p.ownWork, err
}

// skipKey identifies a skip from one pass to the next: the unit or node and
// the kind of the reason, not its text, whose numbers change at every pass.
type skipKey struct {
	NodePool, Datacenter, NodeID string
	Kind                         SkipKind
}

// publishSkips publishes the skips of p whose key the previous pass of the
// same epoch did not have, and remembers the keys. The event carries the text
// of the current pass. The lock pass must be held.
func (r *Rebalancer) publishSkips(p *pass) {
	current := make(map[skipKey]struct{}, len(p.skips))
	for _, s := range p.skips {
		key := skipKey{NodePool: s.NodePool, Datacenter: s.Datacenter, NodeID: s.NodeID, Kind: s.Kind}
		current[key] = struct{}{}
		if _, ok := r.prevSkips[key]; ok {
			continue
		}
		ev := p.event(s.NodePool, s.Datacenter, s.NodeID)
		ev.Reason = s.Reason
		ev.ReasonKind = string(s.Kind)
		p.publish(structs.TypeRebalanceSkipped, ev)
	}
	r.prevSkips = current
}

// planner returns the planner of cfg, which checks the targets on s: the state
// its units were read from. It has no Budget: a pass sets its own (pass.plan),
// and a manual move needs none.
func (r *Rebalancer) planner(cfg *Config, s StateReader) *Planner {
	return &Planner{
		Config:        cfg,
		NewSimulation: func() Simulation { return r.newSimulation(s) },
	}
}

// unitKey identifies a unit from one pass to the next.
type unitKey struct{ NodePool, Datacenter string }

// keyOf returns the key of u.
func keyOf(u *Unit) unitKey { return unitKey{NodePool: u.Pool, Datacenter: u.Datacenter} }

// compare orders the keys as the units of a view.
func (k unitKey) compare(other unitKey) int {
	return cmp.Or(strings.Compare(k.NodePool, other.NodePool), strings.Compare(k.Datacenter, other.Datacenter))
}

// unitTurn is where a pass begins to plan, so that every unit has its turn when
// the budget of a pass is not enough for all.
type unitTurn struct {
	// unit is the first unit the budget of an earlier pass was used up for; the
	// zero value is before all units. When it is not planned, the one after it
	// begins. It stays while the budget is enough for all.
	unit unitKey

	// short is set when that was the previous pass. Then the candidates of a
	// unit that had their turn wait for the units after it (Planner.HoldLast).
	short bool
}

// simulatedAfter returns the candidates of u the next pass simulates last, so
// that every candidate has its turn when a pass can simulate only some, and
// whether u waits: the limit skipped a candidate that had no turn yet.
// simulated is the answer of the pass before; found is what this one found.
//
//   - A pass that simulated nothing, as u is below the threshold or nothing was
//     left of the budget, changes nothing. In the second case u waits.
//   - A pass with a plan adds the candidates it refused. The planned node is
//     not among them, so while the plan waits for a slot of
//     max_concurrent_drains, the next pass tries that node first. When its
//     start is refused with KindStartChanged, triedLast adds it. The candidates
//     it passed over for the plan (unitPlan.passed) are added like the refused
//     ones, so that the next pass goes on with those that may be better.
//   - So is the planned node when the plan is for a later work and the limit
//     skipped a candidate that had no turn yet. Tried first again, it could use
//     up the unit in every pass that cannot start its drain, and the others would
//     never have their turn. When all had it, it is tried first again.
//   - A pass without a plan that reached its limit adds them too, while a
//     candidate the limit skipped waits for its turn. When none does, the
//     round is over and the next pass starts a new one.
//   - A pass without a plan and without the limit tried them all: nothing is
//     remembered.
//
// Nodes that left u are dropped.
func simulatedAfter(u *Unit, simulated map[string]bool, found *unitPlan) (next map[string]bool, waits bool) {
	next = map[string]bool{}
	for _, n := range u.Nodes {
		if simulated[n.ID] {
			next[n.ID] = true
		}
	}
	for _, id := range found.passed {
		next[id] = true
	}
	keep := found.plan != nil
	checked, limited := found.plan != nil, false
	for _, s := range found.skips {
		switch {
		case s.NodeID == "":
			keep = true
		case s.Simulated:
			next[s.NodeID] = true
			checked = true
		case s.Kind == KindSimulationLimit:
			limited = true
			waits = waits || !simulated[s.NodeID]
		}
	}
	waits = waits || limited && !checked
	if !keep && !waits {
		return nil, false
	}
	switch {
	case found.plan == nil:
	case found.beatable && waits:
		next[found.plan.NodeID] = true
	default:
		delete(next, found.plan.NodeID)
	}
	return next, waits
}

// configEqual returns whether two configurations are the same.
func configEqual(a, b *Config) bool {
	if a == nil || b == nil {
		return a == b
	}
	x, y := *a, *b
	x.NodePools, y.NodePools = nil, nil
	return reflect.DeepEqual(x, y) && slices.Equal(a.NodePools, b.NodePools)
}

// ownDrain returns whether the last drain of n is the rebalancer's.
func ownDrain(n *structs.Node) bool {
	return n.RebalanceOwnsLastDrain()
}

// cooldownEnd returns the end of the cooldown of n, measured from the start
// of its last drain that counts, and whether there is such a drain. Every
// drain counts, running or done, except the node's own shutdown drain
// (structs.Node.LastDrainIsSelf): a drain of the rebalancer, of an
// operator, of the node scaler or of a workload identity, with ACLs off
// too, and a drain of the rebalancer that an operator took over, which
// keeps its start and carries the operator's accessor. The node's own drain
// neither starts nor ends a cooldown: when it is the last drain, the
// cooldown runs from the start of the counted drain before it, which it
// carries (DrainMetadata.CountedStartedAt), and there is none when it
// carries no start.
func cooldownEnd(n *structs.Node, cooldown time.Duration) (time.Time, bool) {
	if n.LastDrain == nil {
		return time.Time{}, false
	}
	started := n.LastDrain.StartedAt
	if n.LastDrainIsSelf() {
		started = n.LastDrain.CountedStartedAt
		if started.IsZero() {
			return time.Time{}, false
		}
	}
	return started.Add(cooldown), true
}

// pass is the work of one Reconcile.
type pass struct {
	r   *Rebalancer
	ctx context.Context
	cfg *Config
	now time.Time

	// stoppable is set when a waiting manual move may stop the planning.
	stoppable bool

	// s is the state view was read from; nodes are its nodes by ID. See
	// setView.
	s     StateReader
	view  *View
	nodes map[string]*structs.Node

	// simulated and simulatedNext are Rebalancer.simulated before and after
	// the pass.
	simulated, simulatedNext map[unitKey]map[string]bool

	// windows and windowsNext are Rebalancer.windows before and after the pass.
	windows, windowsNext map[unitKey]workWindow

	// turn and turnNext are Rebalancer.turn before and after the pass.
	turn, turnNext unitTurn

	// wrote is set when the pass made a cancel or a restore that applied, or may
	// have. Then it reads the state again before it plans.
	wrote bool

	frags  []UnitFragmentation
	plans  []*Plan
	skips  []Skip
	drains []DrainStatus

	// changes are the datacenter changes of the state the pass plans from.
	changes []DatacenterChange

	// found are the results of the units of view, nil before all are planned.
	found []*unitPlan

	// ordered is whether plans are those of startOrder. Before that a plan may
	// have no drain, so nothing is told about the blocked work.
	ordered bool

	// newSimulation starts a simulation with the held works on their nodes
	// (heldRooms).
	newSimulation func() Simulation

	// outcomes are what became of the starts, as the reason of a planned work.
	// A plan the pass did not come to has none.
	outcomes map[*Plan]string

	// started holds the node IDs of the drains this pass started.
	started map[string]bool

	// errs are the failed writes, and the reads that failed for a single drain.
	errs []error

	// complete is set when the pass ran to its end.
	complete bool

	// ownWork is whether work of the rebalancer is left after a pass of a
	// disabled rebalancer (see OwnWork); it stays true otherwise.
	ownWork bool
}

// run runs the pass and returns errs joined with the error that ended it.
func (p *pass) run() error {
	err := p.steps()
	return errors.Join(append(slices.Clone(p.errs), err)...)
}

// steps supervises and restores first, with the nodes alone: a drain past its
// timeout must not wait for the view of the jobs, which takes long in a large region
// and may fail. It stops at a failed read, except those of single drains, when the
// context is canceled before a write, or when the snapshot after a cancel or a
// restore fails. With the rebalancer disabled it does nothing else, and sets ownWork
// from the state after its writes.
func (p *pass) steps() error {
	p.started = map[string]bool{}
	if err := p.readNodes(p.s); err != nil {
		return err
	}

	if err := p.supervise(); err != nil {
		return err
	}
	if err := p.restore(); err != nil {
		return err
	}
	if err := p.ctx.Err(); err != nil {
		return err
	}
	if p.wrote {
		// A cancel or a restore changed the nodes the pass would plan
		// with: a node back in its pool changes the fragmentation, and a
		// canceled drain frees its slot. Plan from the state after them.
		snap, err := p.r.deps.Snapshot()
		if err != nil {
			return fmt.Errorf("rebalancer: taking a state snapshot after the writes of the pass: %w", err)
		}
		if err := p.readNodes(snap); err != nil {
			return err
		}
	}
	var err error
	if p.changes, err = datacenterChanges(p.s, p.view.Nodes, p.now, datacenterChangeWindow(p.cfg.Interval)); err != nil {
		return err
	}
	if !p.cfg.Enabled {
		p.ownWork = ownWork(p.view.Nodes, p.cfg)
		p.complete = true
		return nil
	}
	v, err := BuildView(p.ctx, p.s, p.cfg, p.now)
	if err != nil {
		return err
	}
	p.setView(v, p.s)
	p.skip(p.view.Skips...)
	if err := p.planAndStart(); err != nil {
		return err
	}
	if err := p.ctx.Err(); err != nil {
		return err
	}
	p.complete = true
	return nil
}

// readNodes makes a view of the nodes of s alone the view of the pass, and settles
// the writes with an unknown outcome.
func (p *pass) readNodes(s StateReader) error {
	nodes, err := (&viewBuilder{s: s}).readNodes()
	if err != nil {
		return err
	}
	p.setView(&View{Nodes: nodes}, s)
	return p.r.settle(s, p.now)
}

// setView makes v, read from s, the view the pass reads. The pass simulates on
// s too: a plan of one state is never checked on another.
func (p *pass) setView(v *View, s StateReader) {
	p.view, p.s = v, s
	p.nodes = make(map[string]*structs.Node, len(v.Nodes))
	for _, n := range v.Nodes {
		p.nodes[n.ID] = n
	}
}

// supervise cancels the rebalance drains whose node was protected, that met
// a blocked evaluation of a moved job or ran past drain_timeout. The error is that
// of the context.
func (p *pass) supervise() error {
	for _, n := range p.view.Nodes {
		if n.DrainStrategy == nil || !ownDrain(n) {
			continue
		}
		kind, reason := p.cancelReason(n)
		if kind == "" {
			p.drains = append(p.drains, drainStatus(n))
			continue
		}
		if p.cfg.DryRun {
			p.r.logger.Info("dry run: would cancel a rebalance drain", "node_id", n.ID, "reason", reason)
			p.skip(nodeSkip(n, KindDryRunCancel, reasonDryRunCancel+reason))
			p.drains = append(p.drains, drainStatus(n))
			continue
		}

		if err := p.ctx.Err(); err != nil {
			return err
		}
		meta := maps.Clone(n.LastDrain.Meta)
		meta[structs.DrainMetaRebalanceCancelReason] = reason
		ev := p.event(n.NodePool, n.Datacenter, n.ID)
		ev.Scope = meta[structs.DrainMetaRebalanceScope]
		ev.Reason = reason
		ev.ReasonKind = string(kind)
		r := p.r
		err := r.write(&nodeWrite{
			nodeID:  n.ID,
			call:    func() error { return r.deps.Applier.CancelDrain(n.ID, meta) },
			applied: cancelApplied(n),
			report: func() {
				metrics.IncrCounter([]string{"rebalancer", "drains_canceled"}, 1)
				r.logger.Info("canceled a rebalance drain", "node_id", n.ID, "reason", reason)
				r.publish(structs.TypeRebalanceCanceled, ev)
			},
		})
		if errors.Is(err, structs.ErrRebalanceDrainChanged) {
			// The drain completed or was taken over since the snapshot:
			// nothing was written, and it is no running drain of ours.
			p.r.logger.Info("did not cancel a rebalance drain that changed since the pass read it", "node_id", n.ID)
			p.skip(nodeSkip(n, KindCancelChanged, reasonCancelChanged))
			continue
		}
		p.wrote = true
		if err != nil {
			p.errs = append(p.errs, fmt.Errorf("rebalancer: canceling the drain of node %s: %w", n.ID, err))
			p.drains = append(p.drains, drainStatus(n))
		}
	}
	return nil
}

// cancelReason returns the kind and the text of why the rebalance drain of n
// is to be canceled, an empty kind when it may go on. The reasons are
// checked in this order: the node is protected, a moved allocation has no place
// (blockedJob), the drain ran past drain_timeout. A read that fails is recorded in
// errs and leaves out only the second.
func (p *pass) cancelReason(n *structs.Node) (SkipKind, string) {
	if n.Meta[structs.NodeMetaRebalanceProtect] == "true" {
		return KindProtected, reasonProtectedCancel
	}
	started := n.DrainStrategy.StartedAt
	if p.cfg.CancelOnBlockedEvals {
		job, err := p.blockedJob(n.ID, started)
		if err != nil {
			p.errs = append(p.errs, err)
		}
		if job != "" {
			return KindBlockedEvaluation, "blocked evaluation of job " + job
		}
	}
	if p.now.Sub(started) > p.cfg.DrainTimeout {
		return KindDrainTimeout, fmt.Sprintf("drain_timeout %s exceeded", p.cfg.DrainTimeout)
	}
	return "", ""
}

// blockedJob returns "<namespace>/<job>" of the first job, by namespace and
// ID, that the drain of the node, started at since, left without a place; ""
// for none. System and sysbatch jobs do not count.
//
// Such a job has an evaluation, blocked and created at or after since, that
// could not place a group of which the drain stopped an allocation, and that
// allocation has no replacement (replaced). The groups matter: every
// evaluation of a job looks at all its groups, so the one that moves an
// allocation is blocked anew for a group that found no room long before the
// drain.
//
// An evaluation that gave up because its plans were refused does not say what
// it could not move. It counts for every job that has an allocation on the
// node that is not terminal (the drain has still to move it) or was modified
// at or after since. The drain stops an allocation through a plan, which sets
// its ModifyTime, so a terminal allocation that left the node before the drain
// does not count, although the GC keeps it for hours.
func (p *pass) blockedJob(nodeID string, since time.Time) (string, error) {
	allocs, err := p.s.AllocsByNode(nil, nodeID)
	if err != nil {
		return "", fmt.Errorf("rebalancer: reading the allocations of node %s: %w", nodeID, err)
	}
	// The allocations the drain stopped without a linked replacement, by job
	// and group.
	stopped := map[[2]string]map[string][]*structs.Allocation{}
	for _, a := range allocs {
		if a.Job != nil && (a.Job.Type == structs.JobTypeSystem || a.Job.Type == structs.JobTypeSysBatch) {
			continue
		}
		if a.TerminalStatus() && a.ModifyTime < since.UnixNano() {
			continue
		}
		job := [2]string{a.Namespace, a.JobID}
		if stopped[job] == nil {
			stopped[job] = map[string][]*structs.Allocation{}
		}
		if a.DesiredStatus != structs.AllocDesiredStatusStop || !a.DesiredTransition.ShouldMigrate() {
			continue
		}
		// It may name a replacement from the time when its client was away.
		var next *structs.Allocation
		if a.NextAllocation != "" {
			if next, err = p.s.AllocByID(nil, a.NextAllocation); err != nil {
				return "", fmt.Errorf("rebalancer: reading the replacement of allocation %s: %w", a.ID, err)
			}
		}
		if !a.IsReplaced(next) {
			stopped[job][a.TaskGroup] = append(stopped[job][a.TaskGroup], a)
		}
	}
	keys := slices.SortedFunc(maps.Keys(stopped), func(a, b [2]string) int {
		return cmp.Or(strings.Compare(a[0], b[0]), strings.Compare(a[1], b[1]))
	})
	for _, k := range keys {
		evals, err := p.s.EvalsByJob(nil, k[0], k[1])
		if err != nil {
			return "", fmt.Errorf("rebalancer: reading the evaluations of job %s/%s: %w", k[0], k[1], err)
		}
		for _, e := range evals {
			if e.Status != structs.EvalStatusBlocked || time.Unix(0, e.CreateTime).Before(since) {
				continue
			}
			if e.TriggeredBy == structs.EvalTriggerMaxPlans || len(e.FailedTGAllocs) == 0 {
				return k[0] + "/" + k[1], nil
			}
			for group := range e.FailedTGAllocs {
				for _, a := range stopped[k][group] {
					replaced, err := p.replaced(a, since)
					if err != nil {
						return "", err
					}
					if !replaced {
						return k[0] + "/" + k[1], nil
					}
				}
			}
		}
	}
	return "", nil
}

// replaced returns whether an allocation of the name of a, created at or after
// since, is not terminal. The replacement that a blocked evaluation places once
// there is room has no link from a, only its name.
func (p *pass) replaced(a *structs.Allocation, since time.Time) (bool, error) {
	allocs, err := p.s.AllocsByJob(nil, a.Namespace, a.JobID, true)
	if err != nil {
		return false, fmt.Errorf("rebalancer: reading the allocations of job %s/%s: %w", a.Namespace, a.JobID, err)
	}
	return slices.ContainsFunc(allocs, func(b *structs.Allocation) bool {
		return b.Name == a.Name && !b.TerminalStatus() && b.CreateTime >= since.UnixNano()
	}), nil
}

// restore makes the nodes eligible again whose rebalance drain completed,
// with after_drain = "eligible", unless the eligibility changed since the
// drain started. When the client shut down meanwhile, its node waits until it is
// back. The servers
// check the same rule (structs.Node.CheckRebalanceRestore) on the node as it
// is at the write; a node that changed since the snapshot is a skip.
func (p *pass) restore() error {
	if p.cfg.AfterDrain != AfterDrainEligible {
		return nil
	}
	for _, n := range p.view.Nodes {
		if !n.RebalanceRestorePending() {
			continue
		}
		if reason := n.RebalanceRestoreBlock(); reason != "" {
			kind := KindRestoreOperator
			if reason == reasonRestoreClientAway {
				kind = KindRestoreClientAway
			}
			p.skip(nodeSkip(n, kind, reason))
			continue
		}
		if p.cfg.DryRun {
			p.r.logger.Info("dry run: would make a rebalanced node eligible again", "node_id", n.ID)
			p.skip(nodeSkip(n, KindDryRunRestore, reasonDryRunRestore))
			continue
		}

		if err := p.ctx.Err(); err != nil {
			return err
		}
		ev := p.event(n.NodePool, n.Datacenter, n.ID)
		ev.Scope = n.LastDrain.Meta[structs.DrainMetaRebalanceScope]
		r := p.r
		err := r.write(&nodeWrite{
			nodeID:  n.ID,
			call:    func() error { return r.deps.Applier.MarkEligible(n.ID) },
			applied: restoreApplied(n),
			report: func() {
				metrics.IncrCounter([]string{"rebalancer", "drains_restored"}, 1)
				r.logger.Info("made a rebalanced node eligible again", "node_id", n.ID)
				r.publish(structs.TypeRebalanceRestored, ev)
			},
		})
		if errors.Is(err, structs.ErrRebalanceDrainChanged) {
			// An operator changed the node since the snapshot: nothing was
			// written.
			p.r.logger.Info("did not make a rebalanced node eligible: it changed since the pass read it", "node_id", n.ID)
			p.skip(nodeSkip(n, KindRestoreChanged, reasonRestoreChanged))
			continue
		}
		p.wrote = true
		if err != nil {
			p.errs = append(p.errs, fmt.Errorf("rebalancer: making node %s eligible: %w", n.ID, err))
		}
	}
	return nil
}

// planAndStart measures every pool x datacenter, plans every unit, and
// starts the best plans (startOrder) while max_concurrent_drains allows. It
// stops at the next allocation it would simulate when the context is canceled,
// or with errMoveWaiting when a manual move waits and the pass is stoppable. It
// publishes the plans once every unit is planned, so that a stopped pass
// publishes none.
func (p *pass) planAndStart() error {
	keys := slices.SortedFunc(maps.Keys(p.view.Measured), func(a, b [2]string) int {
		return cmp.Or(strings.Compare(a[0], b[0]), strings.Compare(a[1], b[1]))
	})
	for _, k := range keys {
		f := p.view.Measured[k]
		metrics.SetGaugeWithLabels([]string{"rebalancer", "fragmentation"}, float32(f.Max()),
			[]metrics.Label{{Name: "node_pool", Value: k[0]}, {Name: "datacenter", Value: k[1]}})
		p.frags = append(p.frags, UnitFragmentation{NodePool: k[0], Datacenter: k[1], Frag: f})
	}

	if err := p.plan(); err != nil {
		return err
	}
	order, err := p.startOrder(p.plans)
	if err != nil {
		return err
	}
	for _, plan := range p.plans {
		if !slices.Contains(order, plan) {
			continue
		}
		if p.cfg.DryRun {
			p.r.logger.Info("dry run: planned a rebalance drain", "node_id", plan.NodeID, "reason", planReason(plan))
		} else {
			p.r.logger.Debug("planned a rebalance drain", "node_id", plan.NodeID, "reason", planReason(plan))
		}
		p.publish(structs.TypeRebalancePlanned, p.planEvent(plan))
	}
	p.plans, p.ordered = order, true
	for i, u := range p.view.Units {
		key, found := keyOf(u), p.found[i]
		planned := found.plan != nil && slices.Contains(order, found.plan)
		found.works.planned(found.plan, planned)
		if window := p.windows[key].following(found, planned); window != (workWindow{}) {
			p.windowsNext[key] = window
		}
	}

	// attempted are the nodes with a started or failed start.
	attempted := map[string]bool{}
	check := &recheck{r: p.r, cfg: p.cfg, now: p.now, attempted: attempted}
	for _, w := range p.view.Blocked {
		if !w.HeldUntil.IsZero() {
			check.promised = append(check.promised, workDrain{work: w, nodeID: w.HeldBy})
		}
	}
	p.outcomes = map[*Plan]string{}
	refuse := func(plan *Plan, kind SkipKind, reason string) {
		p.outcomes[plan] = reason
		if kind == KindStartChanged {
			p.triedLast(plan)
		}
		p.skip(Skip{NodePool: plan.NodePool, Datacenter: plan.Datacenter, NodeID: plan.NodeID, Kind: kind, Reason: reason})
	}
	for _, plan := range p.plans {
		if err := p.ctx.Err(); err != nil {
			return err
		}
		if p.view.Draining+len(attempted) >= p.cfg.MaxConcurrentDrains {
			refuse(plan, KindMaxConcurrentDrains, reasonMaxConcurrent)
			continue
		}
		if p.cfg.DryRun {
			// The plan would start: it takes its slot.
			attempted[plan.NodeID] = true
			p.outcomes[plan] = reasonWorkDryRun
			p.r.logger.Info("dry run: would start a rebalance drain", "node_id", plan.NodeID, "reason", planReason(plan))
			continue
		}

		refusal, err := check.refusal(p.ctx, p.view.node(plan.NodeID), plan.Work)
		if err != nil {
			// Not to be read now, so no later plan can be checked either.
			p.errs = append(p.errs, err)
			return nil
		}
		if refusal.Refused() {
			p.r.logger.Info("did not start a rebalance drain: the state changed since the pass read it", "node_id", plan.NodeID, "kind", refusal.Kind, "reason", refusal.Reason)
			refuse(plan, refusal.Kind, refusal.Reason)
			continue
		}

		if err := p.ctx.Err(); err != nil {
			return err
		}
		meta := startMeta(plan)
		ev := p.planEvent(plan)
		r, nodeID := p.r, plan.NodeID
		err = r.write(&nodeWrite{
			nodeID:  nodeID,
			call:    func() error { return r.deps.Applier.StartDrain(nodeID, meta) },
			applied: startApplied(p.nodes[nodeID]),
			report: func() {
				metrics.IncrCounter([]string{"rebalancer", "drains_started"}, 1)
				r.logger.Info("started a rebalance drain", "node_id", nodeID, "reason", meta[structs.DrainMetaRebalanceReason])
				r.publish(structs.TypeRebalanceStarted, ev)
			},
		})
		// A failed start keeps its slot: an ambiguous error of Raft or the
		// RPC may still have started the drain, and a node that started
		// draining since the check above drains now.
		attempted[plan.NodeID] = true
		if errors.Is(err, structs.ErrRebalanceDrainChanged) {
			p.r.logger.Info("did not start a rebalance drain: the node changed since the pass read it", "node_id", plan.NodeID)
			refuse(plan, KindStartChanged, reasonStartChanged)
			continue
		}
		if plan.Work != nil {
			check.promised = append(check.promised, workDrain{work: plan.Work, nodeID: plan.NodeID})
		}
		if err != nil {
			p.errs = append(p.errs, fmt.Errorf("rebalancer: starting the drain of node %s: %w", plan.NodeID, err))
			p.outcomes[plan] = "the start of the drain failed: " + err.Error()
			continue
		}
		p.started[plan.NodeID] = true
		// The unit begins with its first works again after the drain.
		delete(p.windowsNext, unitKey{NodePool: plan.NodePool, Datacenter: plan.Datacenter})
		p.outcomes[plan] = reasonWorkStarted
		p.drains = append(p.drains, DrainStatus{NodeID: plan.NodeID, NodeName: plan.NodeName, StartedAt: p.now, Meta: meta})
	}
	return nil
}

// triedLast makes the next pass try the node of plan after the other
// candidates of its unit. The work of a node may change during every pass, and
// such a node, planned first each time, would keep the unit from draining any
// other.
//
// When the pass tried the node last already, all others had their turn. Then a
// new round starts, with only this node remembered: otherwise every candidate
// would be remembered in the end, and the node would be planned first again.
func (p *pass) triedLast(plan *Plan) {
	key := unitKey{NodePool: plan.NodePool, Datacenter: plan.Datacenter}
	if p.simulatedNext[key] == nil || p.simulated[key][plan.NodeID] {
		p.simulatedNext[key] = map[string]bool{}
	}
	p.simulatedNext[key][plan.NodeID] = true
}

// plan plans every unit of the view on one Budget. It begins with the unit of
// turn and goes around; the plans and the skips are in the order of the view all
// the same.
func (p *pass) plan() error {
	ctx := p.ctx
	if p.stoppable {
		var end func()
		ctx, end = p.r.planContext(p.ctx)
		defer end()
	}

	planner := p.r.planner(p.cfg, p.s)
	planner.Blocked, planner.Free = p.view.Blocked, newFreeRoom(p.view.Schedulable)
	planner.Budget = newBudget(p.r.unitChecks, p.r.passChecks)
	var err error
	if planner.Rooms, p.newSimulation, err = p.heldRooms(); err != nil {
		return err
	}
	planner.NewSimulation = p.newSimulation
	p.simulatedNext, p.windowsNext = map[unitKey]map[string]bool{}, map[unitKey]workWindow{}
	for _, s := range p.view.Skips {
		// A skipped unit simulates nothing: the turns wait with it.
		key := unitKey{NodePool: s.NodePool, Datacenter: s.Datacenter}
		if window, ok := p.windows[key]; ok {
			p.windowsNext[key] = window
		}
		if last := p.simulated[key]; len(last) > 0 {
			p.simulatedNext[key] = last
		}
	}

	units := p.view.Units
	first := max(0, slices.IndexFunc(units, func(u *Unit) bool { return keyOf(u).compare(p.turn.unit) >= 0 }))
	p.turnNext = unitTurn{unit: p.turn.unit}
	found := make([]*unitPlan, len(units))
	for i := range units {
		at := (first + i) % len(units)
		u, key := units[at], keyOf(units[at])
		planner.Last, planner.AfterWork = p.simulated[key], p.windows[key].after
		planner.HoldLast = p.turn.short && i < len(units)-1
		if found[at], err = planner.search(ctx, u); err != nil {
			if errors.Is(err, context.Canceled) && context.Cause(ctx) == errMoveWaiting {
				return errMoveWaiting
			}
			return err
		}
		next, waits := simulatedAfter(u, planner.Last, found[at])
		if len(next) > 0 {
			p.simulatedNext[key] = next
		}
		found[at].waits = waits
		// A unit at its own limit had all it may have: the next pass goes on
		// with the units after it, or a large one would keep them waiting.
		if waits && !p.turnNext.short && !planner.Budget.unitReached() {
			p.turnNext = unitTurn{unit: key, short: true}
		}
	}

	for _, f := range found {
		p.skip(f.skips...)
		if f.plan != nil {
			p.plans = append(p.plans, f.plan)
		}
	}
	p.found = found
	return nil
}

// startOrder returns the plans in the order their drains start: with
// TriggerBlocked in the order of the work they are for, then those that improve
// most, and of equal ones that of the least used node.
//
// Work gets no drain that the drains before it make needless. Of several plans for
// the same work only the first is left, and so of the works that fit on one node
// together: the units of the others are skipped with KindNoBlockedWork. A plan
// whose work has no room any more with the works of the plans before it on their
// nodes is refused with KindBlockedWorkNoFit, as with a quota that has room for one
// of them. Such a unit has no plan in this pass; it is planned with the drains that
// started in the next one. These checks are not on the budget: they are at most two
// BeginGroup for each plan, and a check for each two of them.
func (p *pass) startOrder(plans []*Plan) ([]*Plan, error) {
	order := slices.Clone(plans)
	slices.SortFunc(order, func(a, b *Plan) int {
		return cmp.Or(
			cmp.Compare(slices.Index(p.view.Blocked, a.Work), slices.Index(p.view.Blocked, b.Work)),
			cmp.Compare(b.Improvement, a.Improvement),
			cmp.Compare(a.Utilization, b.Utilization),
			strings.Compare(a.NodePool, b.NodePool),
			strings.Compare(a.Datacenter, b.Datacenter),
			strings.Compare(a.NodeID, b.NodeID),
		)
	})
	if p.cfg.Trigger != TriggerBlocked || len(order) < 2 {
		return order, nil
	}

	b := newViewBuilder(p.s, p.cfg, p.now)
	sim := p.newSimulation()
	var rooms []*promisedRoom // of the plans that are left
	var left []*Plan
	for _, plan := range order {
		if err := p.ctx.Err(); err != nil {
			return nil, err
		}
		skip := Skip{NodePool: plan.NodePool, Datacenter: plan.Datacenter, Kind: KindNoBlockedWork}
		if i := slices.IndexFunc(rooms, func(r *promisedRoom) bool { return r.work == plan.Work }); i >= 0 {
			skip.Reason = fmt.Sprintf("a drain for %s was planned on node %s", plan.Work.Key(), rooms[i].node.Name)
			p.skip(skip)
			continue
		}
		checks := p.found[slices.IndexFunc(p.found, func(f *unitPlan) bool { return f.plan == plan })].works
		reason, err := beginWork(sim, plan.Work)
		if err != nil {
			return nil, err
		}
		if reason == "" {
			if room := roomBeside(sim, rooms); room != nil {
				checks.fitsDrained(plan.Work, room)
				skip.Reason = fmt.Sprintf("%s: %s", plan.Work.name(), room.besideReason())
				p.skip(skip)
				continue
			}
		}

		room, err := b.promisedRoom(plan.Work, p.nodes[plan.NodeID], true)
		if err != nil {
			return nil, err
		}
		with := sim.Clone()
		if reason, err = room.place(with); err != nil {
			return nil, err
		}
		if reason != "" {
			checks.refused(reason, plan.Work)
			skip.NodeID, skip.NodeName = plan.NodeID, plan.NodeName
			skip.Kind, skip.Reason = KindBlockedWorkNoFit, plan.Work.name()+": "+reason
			p.skip(skip)
			continue
		}
		sim, rooms, left = with, append(rooms, room), append(left, plan)
	}
	return left, nil
}

// planReason is the reason of the drain of a plan. It begins with the blocked work
// the drain is for.
func planReason(plan *Plan) string {
	forWork := ""
	if plan.Work != nil {
		forWork = "room for blocked work " + plan.Work.Key() + ", "
	}
	score := plan.ScoreChange
	if math.Abs(score) < 0.005 {
		score = 0 // the rest of a sum of floats would print as -0.00
	}
	return forWork + fmt.Sprintf("pool %s, datacenter %s, fragmentation %.3f -> %.3f, improvement %.2f, utilization %.2f, %d allocations, score %+.2f",
		plan.NodePool, plan.Datacenter, plan.Before.Max(), plan.After.Max(), plan.Improvement, plan.Utilization, len(plan.Moves), score)
}

// startMeta returns the meta of the drain of a plan.
func startMeta(plan *Plan) map[string]string {
	meta := map[string]string{
		structs.DrainMetaRebalance:              "true",
		structs.DrainMetaRebalanceReason:        planReason(plan),
		structs.DrainMetaRebalanceFragmentation: fmt.Sprintf("%.3f->%.3f", plan.Before.Max(), plan.After.Max()),
		structs.DrainMetaRebalanceScope:         plan.Scope,
	}
	if plan.Work != nil {
		meta[structs.DrainMetaRebalanceBlockedWork] = plan.Work.ID()
	}
	return meta
}

// event returns an event of the pass about a node, or about a unit when
// nodeID is "".
func (p *pass) event(pool, datacenter, nodeID string) *structs.RebalanceEvent {
	ev := &structs.RebalanceEvent{Time: p.now, NodePool: pool, Datacenter: datacenter, NodeID: nodeID, DryRun: p.cfg.DryRun}
	if n := p.nodes[nodeID]; n != nil {
		ev.NodeName = n.Name
	}
	return ev
}

// planEvent returns the event of a plan, with the datacenter of its node.
func (p *pass) planEvent(plan *Plan) *structs.RebalanceEvent {
	datacenter := plan.Datacenter
	if n := p.nodes[plan.NodeID]; n != nil {
		datacenter = n.Datacenter
	}
	ev := p.event(plan.NodePool, datacenter, plan.NodeID)
	fillPlanEvent(ev, plan)
	return ev
}

// fillPlanEvent sets the fields of the event of a plan: the node name, the
// scope, the numbers, the allocations, the reason and the blocked work.
func fillPlanEvent(ev *structs.RebalanceEvent, plan *Plan) {
	ev.NodeName = plan.NodeName
	ev.Scope = plan.Scope
	ev.Fragmentation = plan.Before.Max()
	ev.ExpectedFragmentation = plan.After.Max()
	ev.ExpectedImprovement = plan.Improvement
	ev.Utilization = plan.Utilization
	ev.ExpectedScoreChange = plan.ScoreChange
	ev.MaxScoreLoss = plan.MaxScoreLoss
	for _, m := range plan.Moves {
		ev.Allocs = append(ev.Allocs, m.AllocID)
	}
	ev.Reason = planReason(plan)
	if plan.Work != nil {
		ev.BlockedWork = plan.Work.Key()
	}
}

// publish publishes a decision (RebalancePlanned, RebalanceSkipped) or a
// RebalanceDatacenterChanged; a canceled pass publishes no more of them. The event
// of a write that applied is always published (nodeWrite.report), also when the
// context was canceled while the write was in flight: the state changed.
func (p *pass) publish(eventType string, ev *structs.RebalanceEvent) {
	if p.ctx.Err() == nil {
		p.r.publish(eventType, ev)
	}
}

// status returns the status of the pass.
func (p *pass) status() *Status {
	st := &Status{
		Enabled:       p.cfg.Enabled,
		DryRun:        p.cfg.DryRun,
		Scope:         p.cfg.Scope,
		Supervising:   !p.cfg.Enabled,
		LastPass:      p.now,
		Fragmentation: p.frags,
		Plans:         p.plans,
		Drains:        p.drains,

		DatacenterChanges: p.changes,
	}
	st.Skips = p.skips
	if len(st.Skips) > maxStatusSkips {
		st.SkipsDropped = len(st.Skips) - maxStatusSkips
		st.Skips = st.Skips[:maxStatusSkips:maxStatusSkips]
	}
	if p.view != nil {
		st.BlockedWork, st.BlockedWorkDropped = p.blockedWork()
		st.BlockedWorkChecked = p.ordered && p.cfg.Trigger == TriggerBlocked
		st.Cooldowns = p.cooldowns()
	}
	return st
}

// cooldowns returns the nodes in their cooldown, by node ID: those whose
// last drain counts (cooldownEnd) and started less than node_cooldown ago,
// running drains included, and those the pass started.
func (p *pass) cooldowns() []Cooldown {
	if p.cfg.NodeCooldown <= 0 {
		return nil
	}
	var out []Cooldown
	for _, n := range p.view.Nodes {
		if p.started[n.ID] {
			out = append(out, Cooldown{
				NodeID: n.ID, NodeName: n.Name, Until: p.now.Add(p.cfg.NodeCooldown),
				DrainBy: structs.RebalancerAccessorID,
			})
			continue
		}
		until, counts := cooldownEnd(n, p.cfg.NodeCooldown)
		if !counts || !p.now.Before(until) {
			continue
		}
		c := Cooldown{NodeID: n.ID, NodeName: n.Name, Until: until, DrainBy: n.LastDrain.AccessorID}
		if reason, ok := n.LastDrain.Meta[structs.DrainMetaRebalanceCancelReason]; ok &&
			n.RebalanceOwnsLastDrain() && n.LastDrain.Status == structs.DrainStatusCanceled {
			c.BackedOff, c.CancelReason = true, reason
		}
		out = append(out, c)
	}
	return out
}

// skip adds skips to the pass. A skip of a node gets the datacenter of the
// node, so that a skip of the planner or of max_concurrent_drains names the
// node's datacenter with the region scope too, as every event of a node
// does, and its name.
func (p *pass) skip(skips ...Skip) {
	for _, s := range skips {
		if n := p.nodes[s.NodeID]; s.NodeID != "" && n != nil {
			s.Datacenter, s.NodeName = n.Datacenter, n.Name
		}
		p.skips = append(p.skips, s)
	}
}

// nodeSkip returns a skip of the node n.
func nodeSkip(n *structs.Node, kind SkipKind, reason string) Skip {
	return Skip{NodePool: n.NodePool, Datacenter: n.Datacenter, NodeID: n.ID, NodeName: n.Name, Kind: kind, Reason: reason}
}

// drainStatus returns the status of the running drain of n.
func drainStatus(n *structs.Node) DrainStatus {
	return DrainStatus{NodeID: n.ID, NodeName: n.Name, StartedAt: n.DrainStrategy.StartedAt, Meta: maps.Clone(n.LastDrain.Meta)}
}
