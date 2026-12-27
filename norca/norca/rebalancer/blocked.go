// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package rebalancer

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/scheduler"
)

// maxUnitWork is how many blocked works a pass checks for one unit, of those that
// are not held and that may run in the unit. See Planner.unitWork.
const maxUnitWork = 10

const (
	reasonNoBlockedWork = "no blocked work waits for room in this unit"

	// The reasons of work the scheduler has nothing to place for.
	reasonWorkComplete = "the scheduler has nothing to place"
	reasonWorkVersion  = "the job does not place its current version yet"

	// reasonWorkMoves is about work whose group has an allocation on a node that
	// is drained for other work. What the group misses is not known before that
	// allocation has its new node.
	reasonWorkMoves = "a drain moves an allocation of its group"
)

// BlockedWork is a group of a job with a blocked evaluation: the scheduler found
// no room for an allocation of it.
type BlockedWork struct {
	Namespace, JobID, Group string

	// JobVersion, JobCreateIndex and Priority are those of the current version of
	// the job. The create index tells a job from one that was purged and registered
	// again, whose version numbers start over.
	JobVersion     uint64
	JobCreateIndex uint64
	Priority       int

	// Since is when the evaluation was created, the oldest one of several.
	Since time.Time

	// HeldUntil is zero when a drain may be started for the work. HeldBy is the
	// ID of the node that was drained for it.
	HeldUntil time.Time
	HeldBy    string

	// NodePool and Datacenters are those of the job.
	NodePool    string
	Datacenters []string

	// Ask is what an allocation of the group takes of a node at least (leastAsk).
	Ask Resources

	// Allocs is how many allocations the state has of the job, whatever their
	// status. The scheduler looks at all of them to place the work.
	Allocs int
}

// Key is the work in a text for people: "<namespace>/<job>/<group>@<version>". Two
// works can have the same: the names of jobs and groups may have a "/", and a job
// that was removed and registered again starts with version 0 again. See ID.
func (w *BlockedWork) Key() string {
	return fmt.Sprintf("%s/%s/%s@%d", w.Namespace, w.JobID, w.Group, w.JobVersion)
}

// ID identifies the work: as Key, with the names escaped as in the path of a URL,
// and with the create index of the job behind the version. A new version of the job
// is other work.
func (w *BlockedWork) ID() string {
	return fmt.Sprintf("%s/%s/%s@%d.%d", url.PathEscape(w.Namespace), url.PathEscape(w.JobID),
		url.PathEscape(w.Group), w.JobVersion, w.JobCreateIndex)
}

// name is the work in the text of a refusal.
func (w *BlockedWork) name() string {
	return fmt.Sprintf("%s/%s group %s", w.Namespace, w.JobID, w.Group)
}

// compare orders the works by whose turn it is: the highest priority, then the
// longest wait.
func (w *BlockedWork) compare(other *BlockedWork) int {
	return cmp.Or(
		cmp.Compare(other.Priority, w.Priority),
		w.Since.Compare(other.Since),
		strings.Compare(w.ID(), other.ID()),
	)
}

// blockedWork reads View.Blocked: the groups the blocked evaluations of service
// and batch jobs could not place, as far as the current version of the job still
// asks for them. System and sysbatch jobs are left out: their allocations stay on
// a drained node, so a drain makes no room for them.
//
// A job has one blocked evaluation, but the state can have several for a moment.
func (b *viewBuilder) blockedWork() ([]*BlockedWork, error) {
	iter, err := b.s.Evals(nil, state.SortDefault)
	if err != nil {
		return nil, fmt.Errorf("rebalancer: reading the evaluations: %w", err)
	}
	works := map[[3]string]*BlockedWork{}
	allocs := map[[2]string]int{} // by job
	for raw := iter.Next(); raw != nil; raw = iter.Next() {
		e := raw.(*structs.Evaluation)
		if e.Status != structs.EvalStatusBlocked || e.Type != structs.JobTypeService && e.Type != structs.JobTypeBatch {
			continue
		}
		job, err := b.job(e.Namespace, e.JobID)
		if err != nil {
			return nil, err
		}
		if job.Stopped() {
			continue
		}
		since := time.Unix(0, e.CreateTime).UTC()
		for group := range e.FailedTGAllocs {
			tg := job.LookupTaskGroup(group)
			if tg == nil || tg.Count <= 0 {
				continue
			}
			key := [3]string{e.Namespace, e.JobID, group}
			if w := works[key]; w != nil {
				if since.Before(w.Since) {
					w.Since = since
				}
				continue
			}
			count, ok := allocs[[2]string{e.Namespace, e.JobID}]
			if !ok {
				ofJob, err := b.s.AllocsByJob(nil, e.Namespace, e.JobID, true)
				if err != nil {
					return nil, fmt.Errorf("rebalancer: reading the allocations of job %s/%s: %w", e.Namespace, e.JobID, err)
				}
				count = len(ofJob)
				allocs[[2]string{e.Namespace, e.JobID}] = count
			}
			works[key] = &BlockedWork{
				Namespace: e.Namespace, JobID: e.JobID, Group: group,
				JobVersion: job.Version, JobCreateIndex: job.CreateIndex, Priority: job.Priority, Since: since,
				NodePool: job.NodePool, Datacenters: job.Datacenters, Ask: leastAsk(tg), Allocs: count,
			}
		}
	}
	return slices.SortedFunc(maps.Values(works), (*BlockedWork).compare), nil
}

// forBlockedWork returns whether a drain is started for blocked work only.
func (p *Planner) forBlockedWork() bool { return p.Config.Trigger == TriggerBlocked }

// inPool returns whether the job of w may run on nodes of the pool.
func (w *BlockedWork) inPool(pool string) bool {
	return w.NodePool == "" || w.NodePool == structs.NodePoolAll || w.NodePool == pool
}

// workWindow is which works of a unit a pass checks, when more than maxUnitWork
// may run in it. Ten works that never fit must not hide the eleventh for ever.
//
// A round of the unit is over when every candidate had its turn (simulatedAfter).
// When it brought no plan, the window moves on, and starts again after the last
// work. The state is not stored: a new leader starts with the first works.
type workWindow struct {
	// after is the last work of the window before, nil for the first window.
	after *BlockedWork

	// planned is whether the round had a plan.
	planned bool
}

// following returns the window of the next pass. found is what this pass found, and
// planned is whether its plan is left (startOrder).
func (w workWindow) following(found *unitPlan, planned bool) workWindow {
	if !found.checkedWork {
		return w
	}
	w.planned = w.planned || planned
	if found.waits {
		return w
	}
	if !w.planned {
		w.after = found.lastWork
	}
	w.planned = false
	return w
}

// unitWork returns the works of Blocked a drain in u could be for, without a
// check of the scheduler: those that are not held, and whose job may run in the
// pool and a datacenter of u. Of more than maxUnitWork it returns the window: the
// first one, which is checked in every pass, and the next ones after AfterWork.
// last is what AfterWork is for the window after it, nil when that is the first
// one. The works that are left out are recorded in checks.
func (p *Planner) unitWork(u *Unit, checks workChecks) (works []*BlockedWork, last *BlockedWork) {
	// One node for each datacenter tells for all.
	var datacenters []*Node
	for _, n := range u.Nodes {
		if !slices.ContainsFunc(datacenters, func(d *Node) bool { return d.Datacenter == n.Datacenter }) {
			datacenters = append(datacenters, n)
		}
	}
	for _, w := range p.Blocked {
		if w.HeldUntil.IsZero() && w.inPool(u.Pool) &&
			slices.ContainsFunc(datacenters, func(n *Node) bool { return inAnyDC(n, w.Datacenters) }) {
			works = append(works, w)
		}
	}
	if len(works) <= maxUnitWork {
		return works, nil
	}

	first, rest := works[0], works[1:]
	from := 0
	if p.AfterWork != nil {
		// None after it: the works before it may be other ones than they were.
		from = max(0, slices.IndexFunc(rest, func(w *BlockedWork) bool { return w.compare(p.AfterWork) > 0 }))
	}
	to := min(from+maxUnitWork-1, len(rest))
	checks.notChecked(reasonWorkLimit, rest[:from]...)
	checks.notChecked(reasonWorkLimit, rest[to:]...)
	if to < len(rest) {
		last = rest[to-1]
	}
	return append([]*BlockedWork{first}, rest[from:to]...), last
}

// notOutranked returns the first ones of works that the drain of candidate may be
// for: work is never moved for blocked work of a lower priority. That of an
// allocation is the priority of the current version of its job, which its
// replacement runs. When there is none, it returns the refusal of candidate.
func notOutranked(candidate *Node, works []*BlockedWork) ([]*BlockedWork, Refusal) {
	var highest *structs.Job
	for _, a := range candidate.moving() {
		job := a.Current
		if job == nil && a.Raw != nil {
			job = a.Raw.Job
		}
		if job == nil {
			continue
		}
		if highest == nil || cmp.Or(
			cmp.Compare(job.Priority, highest.Priority),
			strings.Compare(highest.Namespace, job.Namespace),
			strings.Compare(highest.ID, job.ID),
		) > 0 {
			highest = job
		}
	}
	if highest == nil {
		return works, Refusal{}
	}
	// The highest priority comes first.
	i := slices.IndexFunc(works, func(w *BlockedWork) bool { return w.Priority < highest.Priority })
	switch {
	case i < 0:
		return works, Refusal{}
	case i > 0:
		return works[:i], Refusal{}
	}
	return nil, Refusal{KindBlockedWorkPriority, fmt.Sprintf("%s/%s has priority %d, above the priority %d of the blocked work %s",
		highest.Namespace, highest.ID, highest.Priority, works[0].Priority, works[0].Key())}
}

// waitingWork returns those of works that wait for room in u. Work that fits on a
// node of the region as it is now only waits for its evaluation (Free), and so
// does work the scheduler has nothing to place for. Work that fits on a node of
// Rooms needs no drain of its own. sim is a simulation with the works of Rooms on
// their nodes and no other move, whose checks count on budget. What it finds out
// about each work is recorded in checks.
func (p *Planner) waitingWork(ctx context.Context, sim Simulation, budget *Budget, u *Unit, works []*BlockedWork, checks workChecks) ([]*BlockedWork, error) {
	free := p.Free
	if free == nil {
		free = newFreeRoom(u.Nodes)
	}
	var waiting []*BlockedWork
	for _, w := range works {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if slices.ContainsFunc(p.Rooms, func(r *promisedRoom) bool { return r.moves(w) }) {
			checks.notChecked(reasonWorkMoves, w)
			continue
		}
		reason, err := beginWork(sim, w)
		if err != nil {
			return nil, err
		}
		if reason != "" {
			checks.notChecked(reason, w)
			continue
		}
		if n := free.node(sim, budget, u, w); n != nil {
			checks.fitsNow(w, n)
			continue
		}
		if room := roomBeside(sim, p.Rooms); room != nil {
			checks.fitsDrained(w, room)
			continue
		}
		checks.waits(w)
		waiting = append(waiting, w)
	}
	return waiting, nil
}

// beginWork starts the checks of w. The reason is why the scheduler has nothing
// to place for it, "" when it has.
func beginWork(sim Simulation, w *BlockedWork) (string, error) {
	err := sim.BeginGroup(w)
	switch {
	case err == nil:
		return "", nil
	case errors.Is(err, scheduler.ErrNoPlacement):
		return reasonWorkComplete, nil
	case errors.Is(err, scheduler.ErrNotCurrentVersion):
		return reasonWorkVersion, nil
	default:
		return "", fmt.Errorf("rebalancer: simulating the blocked work %s: %w", w.name(), err)
	}
}

// roomFor returns the first works, at most limit, that fit on n in the state of
// sim. When none does, it returns the refusal of n, with the reason of the first
// of works. Those that do not fit are recorded in checks.
func roomFor(ctx context.Context, sim Simulation, n *Node, works []*BlockedWork, limit int, checks workChecks) ([]*BlockedWork, Refusal, error) {
	var fit []*BlockedWork
	refusal := Refusal{KindNoBlockedWork, reasonNoBlockedWork}
	for i, w := range works {
		if err := ctx.Err(); err != nil {
			return nil, Refusal{}, err
		}
		reason, err := beginWork(sim, w)
		if err != nil {
			return nil, Refusal{}, err
		}
		if reason == "" {
			placement := sim.On(n)
			if placement.Feasible {
				if fit = append(fit, w); len(fit) == limit {
					break
				}
				continue
			}
			reason = placement.Reason
		}
		checks.refused(reason, w)
		if i == 0 {
			refusal = Refusal{KindBlockedWorkNoFit, w.name() + ": " + reason}
		}
	}
	if len(fit) > 0 {
		return fit, Refusal{}, nil
	}
	return nil, refusal, nil
}
