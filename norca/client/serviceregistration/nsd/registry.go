// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package nsd

import (
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/bacanoo-io/norca/norca/client/serviceregistration/checks/checkstore"
	"github.com/bacanoo-io/norca/norca/helper"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/hashicorp/go-hclog"
)

const (
	// syncInterval is how often the health of the registrations is computed
	// and what the servers lack is sent to them.
	syncInterval = 1 * time.Second

	// healthResendInterval is how often the health of every registration with
	// checks is sent to the servers even if it did not change, so a change the
	// servers lost (e.g. one held back by the flapping protection of a leader
	// that lost its leadership) is corrected. Servers skip the Raft write of
	// registrations that did not change.
	healthResendInterval = 1 * time.Minute

	// maxBatch bounds the registrations of one request.
	maxBatch = 200

	// The waits before the next try double from retryBase on. They stay short
	// while the servers do not answer. A refused registration is likely to be
	// refused again.
	retryBase         = 1 * time.Second
	awayRetryLimit    = 30 * time.Second
	refusedRetryLimit = 5 * time.Minute
)

// registry holds the registrations that the servers should have of this
// client, and brings the servers to them.
//
// The callers change what is wanted and send their own changes once. The loop
// (run) sends what is left. The lock is never held during a request, and an ID
// is in one request at a time: what changes meanwhile is sent after it, as it
// is then. So requests of one ID never overtake each other, and nobody waits
// for the request of another workload.
type registry struct {
	log hclog.Logger

	// upsert and remove are the requests to the servers. A removal of a
	// registration that the servers do not have succeeds.
	upsert func([]*structs.ServiceRegistration) error
	remove func(namespace, id string) error

	// checks holds the results of the checks, nil if there are none to follow
	checks checkstore.Shim

	// wakeCh makes the loop look before its next interval
	wakeCh chan struct{}

	lock    sync.Mutex
	entries map[string]*entry

	// awayTries counts the tries in a row that the servers did not answer; the
	// loop sends nothing before awayUntil.
	awayTries uint64
	awayUntil time.Time

	// resendAt is when the health of all is sent again
	resendAt time.Time
}

// entry is what is wanted of one registration ID, and what the servers know.
type entry struct {
	id, namespace string

	// want is the registration with its health, nil if it is to be removed
	want *structs.ServiceRegistration

	// health computes the health of want, nil if it has no checks to follow
	health *readyEntry

	// version counts the changes of want, synced is the one the servers have
	version, synced uint64

	// sending is set while a request with this ID is on its way
	sending bool

	// refusals counts the refusals in a row; the loop does not send the entry
	// before refusedUntil.
	refusals     uint64
	refusedUntil time.Time
}

func (e *entry) pending() bool { return e.version != e.synced }

// change is one entry in a request.
type change struct {
	entry   *entry
	version uint64

	// reg is the registration to send, nil for a removal
	reg *structs.ServiceRegistration

	// refusedBefore is set if the servers refused the entry the last time
	refusedBefore bool
}

// wantedService is a registration that the servers should have, with the
// checks its health follows, if any.
type wantedService struct {
	reg    *structs.ServiceRegistration
	health *readyEntry
}

// droppedService is a registration that the servers should not have.
type droppedService struct {
	namespace, id string
}

func newRegistry(log hclog.Logger, checks checkstore.Shim,
	upsert func([]*structs.ServiceRegistration) error, remove func(namespace, id string) error) *registry {
	return &registry{
		log:     log,
		upsert:  upsert,
		remove:  remove,
		checks:  checks,
		wakeCh:  make(chan struct{}, 1),
		entries: make(map[string]*entry),
		// at random, so that clients started together do not send together
		resendAt: time.Now().Add(helper.RandomStagger(healthResendInterval)),
	}
}

// update changes what is wanted and sends it to the servers. It returns the
// errors of what the servers refused. What they did not answer is no error: the
// loop sends it again. It does so with a refused registration too, until that is
// changed or dropped.
func (r *registry) update(wanted []wantedService, dropped []droppedService) error {
	return r.send(r.set(wanted, dropped))
}

// set changes what is wanted, and returns the changes for the caller to send.
// Those whose ID is in a request already are left to the loop.
func (r *registry) set(wanted []wantedService, dropped []droppedService) []change {
	r.lock.Lock()
	defer r.lock.Unlock()

	var changed []*entry
	results := r.results()

	for _, w := range wanted {
		e := r.entry(w.reg.Namespace, w.reg.ID)
		if w.health == nil {
			w.reg.Ready = true
			w.reg.Health = structs.ServiceHealthPassing
		} else {
			// keep the startup latch across updates of a running workload
			if e.health != nil {
				w.health.started = e.health.started
			}
			w.health.apply(w.reg, results(w.health.allocID))
		}
		e.want, e.health = w.reg, w.health
		e.version++
		changed = append(changed, e)
	}
	for _, d := range dropped {
		e := r.entry(d.namespace, d.id)
		if e.want != nil || e.version == 0 {
			e.version++
		}
		e.want, e.health = nil, nil
		changed = append(changed, e)
	}

	changes := make([]change, 0, len(changed))
	for _, e := range changed {
		e.refusals, e.refusedUntil = 0, time.Time{}
		if !e.sending {
			changes = append(changes, take(e))
		}
	}
	return changes
}

// entry returns the entry of id, a new one if there is none. The caller holds
// the lock.
func (r *registry) entry(namespace, id string) *entry {
	e, ok := r.entries[id]
	if !ok {
		e = &entry{id: id, namespace: namespace}
		r.entries[id] = e
	}
	return e
}

// take puts the present state of e into a request, which has to end in
// delivered, unanswered or refused. The caller holds the lock.
func take(e *entry) change {
	e.sending = true
	return change{entry: e, version: e.version, reg: e.want.Copy(), refusedBefore: e.refusals > 0}
}

// results returns a lookup of the check results by allocation, which reads those
// of an allocation once.
func (r *registry) results() func(allocID string) map[structs.CheckID]*structs.CheckQueryResult {
	read := make(map[string]map[structs.CheckID]*structs.CheckQueryResult)
	return func(allocID string) map[structs.CheckID]*structs.CheckQueryResult {
		results, ok := read[allocID]
		if !ok {
			results = r.checks.List(allocID)
			read[allocID] = results
		}
		return results
	}
}

// resend makes the loop send all that is wanted again, at once: the servers
// answer, and have lost the registrations of this client.
func (r *registry) resend() {
	r.lock.Lock()
	defer r.lock.Unlock()

	for _, e := range r.entries {
		if e.want != nil {
			e.version++
		}
		e.refusals, e.refusedUntil = 0, time.Time{}
	}
	r.awayTries, r.awayUntil = 0, time.Time{}
	r.wake()
}

func (r *registry) wake() {
	select {
	case r.wakeCh <- struct{}{}:
	default:
	}
}

// run brings the servers to what is wanted until stopCh is closed.
func (r *registry) run(stopCh <-chan struct{}) {
	ticker := time.NewTicker(syncInterval)
	defer ticker.Stop()

	for {
		select {
		case <-stopCh:
			return
		case <-ticker.C:
		case <-r.wakeCh:
		}
		r.sync(time.Now())
	}
}

// sync is one pass of the loop.
func (r *registry) sync(now time.Time) {
	r.lock.Lock()
	r.refreshHealth(now)
	changes := r.due(now)
	r.lock.Unlock()

	// the refusals are logged, and there is no caller to tell
	_ = r.send(changes)
}

// refreshHealth computes the health of the registrations with checks. The
// caller holds the lock.
func (r *registry) refreshHealth(now time.Time) {
	resend := !now.Before(r.resendAt)
	if resend {
		r.resendAt = now.Add(healthResendInterval)
	}
	results := r.results()

	for _, e := range r.entries {
		if e.health == nil {
			continue
		}
		reg := e.want.Copy()
		e.health.apply(reg, results(e.health.allocID))
		if resend || !reg.HealthEqual(e.want) {
			e.want = reg
			e.version++
		}
	}
}

// due takes the entries that the servers lack and that need not wait. The
// caller holds the lock.
func (r *registry) due(now time.Time) []change {
	if now.Before(r.awayUntil) {
		return nil
	}
	var changes []change
	for _, e := range r.entries {
		if e.pending() && !e.sending && !now.Before(e.refusedUntil) {
			changes = append(changes, take(e))
		}
	}
	return changes
}

// send sends changes to the servers, and returns the errors of the refused ones.
func (r *registry) send(changes []change) error {
	var refusals []error

	for queue := requests(changes); len(queue) > 0; {
		request := queue[0]
		queue = queue[1:]

		err := r.request(request)
		switch {
		case err == nil:
			r.delivered(request)
		case !isRefusal(err):
			// The next request would wait for the servers as well.
			r.unanswered(err, append(slices.Concat(queue...), request...))
			return errors.Join(refusals...)
		case len(request) > 1:
			// The servers take a request as a whole or not at all: one by
			// one, only what they refuse stays behind.
			alone := make([][]change, 0, len(request)+len(queue))
			for _, c := range request {
				alone = append(alone, []change{c})
			}
			queue = append(alone, queue...)
		default:
			r.refused(err, request[0])
			refusals = append(refusals, err)
		}
	}
	return errors.Join(refusals...)
}

// requests splits changes into requests. The registrations come before the
// removals, so that an update leaves no gap. A registration that was refused is
// alone, and so is each removal, as the servers know no other.
func requests(changes []change) [][]change {
	var together []change
	var alone, removals [][]change
	for _, c := range changes {
		switch {
		case c.reg == nil:
			removals = append(removals, []change{c})
		case c.refusedBefore:
			alone = append(alone, []change{c})
		default:
			together = append(together, c)
		}
	}
	return slices.Concat(slices.Collect(slices.Chunk(together, maxBatch)), alone, removals)
}

func (r *registry) request(changes []change) error {
	if first := changes[0]; first.reg == nil {
		return r.remove(first.entry.namespace, first.entry.id)
	}
	regs := make([]*structs.ServiceRegistration, len(changes))
	for i, c := range changes {
		regs[i] = c.reg
	}
	return r.upsert(regs)
}

// isRefusal returns whether err is the answer of the servers that they do not
// take what the request holds. All other errors end by themselves: there is no
// connection, no leader, or the node has yet to register again.
func isRefusal(err error) bool {
	return errors.Is(structs.RefusalOf(err), structs.ErrPermissionDenied) || structs.IsErrRPCCoded(err)
}

// delivered notes that the servers took changes.
func (r *registry) delivered(changes []change) {
	r.lock.Lock()
	defer r.lock.Unlock()

	// what waited for the servers, or for this request, need not wait longer
	wake := r.awayTries > 0
	if wake {
		r.log.Info("servers take service registrations again")
		r.awayTries, r.awayUntil = 0, time.Time{}
	}
	for _, c := range changes {
		e := c.entry
		e.sending = false
		e.synced = c.version
		e.refusals, e.refusedUntil = 0, time.Time{}
		switch {
		case e.pending():
			wake = true
		case e.want == nil:
			delete(r.entries, e.id)
		}
	}
	if wake {
		r.wake()
	}
}

// unanswered notes that the servers did not answer, and makes the loop wait.
func (r *registry) unanswered(err error, changes []change) {
	r.lock.Lock()
	defer r.lock.Unlock()

	for _, c := range changes {
		c.entry.sending = false
	}

	// Callers that fail at the same time are one try.
	now := time.Now()
	if now.Before(r.awayUntil) {
		return
	}
	if r.awayTries == 0 {
		r.log.Warn("failed to send service registrations, trying again until the servers take them", "error", err)
	}
	r.awayUntil = now.Add(retryWait(awayRetryLimit, r.awayTries))
	r.awayTries++
}

// refused notes that the servers refused c.
func (r *registry) refused(err error, c change) {
	r.lock.Lock()
	defer r.lock.Unlock()

	e := c.entry
	e.sending = false

	if c.reg == nil && e.version == c.version {
		// The leader removes the registrations of allocations that do not
		// run any more in its sweep.
		r.log.Warn("servers refused to delete a service registration, leaving it to them",
			"service_id", e.id, "namespace", e.namespace, "error", err)
		delete(r.entries, e.id)
		return
	}
	if e.refusals == 0 {
		r.log.Warn("servers refused a service registration, trying again",
			"service_id", e.id, "namespace", e.namespace, "error", err)
	}
	e.refusedUntil = time.Now().Add(retryWait(refusedRetryLimit, e.refusals))
	e.refusals++
}

// retryWait returns the wait after a number of failed tries before: the backoff,
// between half and the whole of it at random, so that the clients of a region do
// not come at the same moment when the servers are back.
func retryWait(limit time.Duration, tries uint64) time.Duration {
	half := helper.Backoff(retryBase, limit, tries) / 2
	return half + helper.RandomStagger(half)
}
