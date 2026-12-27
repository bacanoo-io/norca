// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/hashicorp/go-hclog"
	"github.com/hashicorp/go-memdb"
	metrics "github.com/hashicorp/go-metrics"

	"github.com/bacanoo-io/norca/norca/helper/panics"
	"github.com/bacanoo-io/norca/norca/norca/secretengine"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// The lease watcher runs on the leader and ends the leases of the dynamic
// secrets (norca-doc content/docs/design/secrets-plan.md, "Rotation and
// dynamic secrets"). The leases are in Raft, so a new leader's watcher takes
// over where the former leader's stopped. On each change of the leases or
// engines tables, of an allocation holding a lease, and at the next known
// expiry (at least once a minute), it:
//
//   - revokes the leases whose allocation stopped (is client terminal or
//     gone), that expired without renewal, or that reached their max_ttl;
//   - removes revoked leases once their credential has expired (the end of
//     max_ttl), when the backend no longer needs to know them;
//   - sends each engine's operator the revoked credentials whenever they
//     changed, and again every secretLeaseResyncInterval. Failed calls are
//     retried with a backoff. The calls run beside the watcher, one per
//     engine at a time, so that an operator that does not answer holds up
//     nothing else.
//
// Every revocation is an audit record (lease-revoke, accessor
// "secret-engine") and a SecretLeaseRevoked event of the Secret topic.

const (
	// secretLeaseWatcherInterval is the longest time between two
	// evaluations.
	secretLeaseWatcherInterval = time.Minute

	// secretLeaseResyncInterval is how often the backends are brought in
	// line without a change.
	secretLeaseResyncInterval = 5 * time.Minute

	// The backoff of failed backend pushes doubles from the minimum up to
	// the maximum.
	secretSyncBackoffMin = 5 * time.Second
	secretSyncBackoffMax = 5 * time.Minute

	// secretSyncParallel is how many operators are called at the same time.
	// Those that failed the last time have places of their own: many of them
	// that do not answer must not take those of the others.
	secretSyncParallel       = 16
	secretSyncParallelFailed = 4
)

// secretEngineSyncState is the state of the pushes to an engine's backend.
type secretEngineSyncState struct {
	// fingerprint describes the state last pushed successfully, at.
	fingerprint string
	at          time.Time

	failures int
	next     time.Time

	// running is set while a push runs.
	running bool
}

// secretLeaseWatcher is the state of the lease watcher of one leadership
// term. One goroutine evaluates the leases, and one for each push to a backend
// uses only what is guarded by the lock.
type secretLeaseWatcher struct {
	srv    *Server
	logger hclog.Logger

	interval time.Duration
	resync   time.Duration

	// now is replaced in tests.
	now func() time.Time

	// lock guards synced and the states in it.
	lock   sync.Mutex
	synced map[secretEngineKey]*secretEngineSyncState

	// pushes are the running pushes, places and placesFailed bound them, and
	// pushed gets a value when one ends.
	pushes       sync.WaitGroup
	places       chan struct{}
	placesFailed chan struct{}
	pushed       chan struct{}

	// gaugeTicket lets run write the gauge while its term is the newest
	// (gaugeOwner).
	gaugeTicket uint64
}

func newSecretLeaseWatcher(s *Server) *secretLeaseWatcher {
	return &secretLeaseWatcher{
		srv:      s,
		logger:   s.logger.Named("secret_lease_watcher"),
		interval: secretLeaseWatcherInterval,
		resync:   secretLeaseResyncInterval,
		now:      time.Now,
		synced:   map[secretEngineKey]*secretEngineSyncState{},

		places:       make(chan struct{}, secretSyncParallel),
		placesFailed: make(chan struct{}, secretSyncParallelFailed),
		pushed:       make(chan struct{}, 1),
	}
}

// runSecretLeaseWatcher runs the lease watcher until stopCh is closed, which
// happens when the server loses leadership.
func (s *Server) runSecretLeaseWatcher(stopCh chan struct{}) {
	if s.config.secretLeaseWatcherDisabled {
		return
	}
	newSecretLeaseWatcher(s).run(stopCh)
}

func (w *secretLeaseWatcher) run(stopCh <-chan struct{}) {
	w.gaugeTicket = w.srv.secretsGauges.leases.claim()
	defer w.setGauge(0)

	ctx, cancel := context.WithCancel(context.Background())
	defer w.pushes.Wait()
	defer cancel()
	go func() {
		select {
		case <-stopCh:
			cancel()
		case <-ctx.Done():
		}
	}()

	for {
		ws := memdb.NewWatchSet()
		var next time.Time
		err := panics.Pass(w.logger, "secret_leases", func() error {
			next = w.evaluate(ctx, ws)
			return nil
		})
		if err != nil {
			// The next try is after the interval, not at the next change.
			ws = memdb.NewWatchSet()
		}

		wait := w.interval
		if !next.IsZero() {
			if d := next.Sub(w.now()); d < wait {
				wait = max(d, 100*time.Millisecond)
			}
		}
		waitCtx, waitCancel := context.WithTimeout(ctx, wait)
		select {
		case <-ws.WatchCh(waitCtx):
		case <-w.pushed:
		}
		waitCancel()
		if ctx.Err() != nil {
			return
		}
	}
}

// evaluate checks every lease and engine once, and starts the pushes to the
// backends that are due. It returns the next time something is due (zero if
// nothing is known). ws watches the tables and the allocations of the live
// leases.
func (w *secretLeaseWatcher) evaluate(ctx context.Context, ws memdb.WatchSet) time.Time {
	store := w.srv.State()
	now := w.now()
	var next time.Time
	soon := func(t time.Time) {
		if next.IsZero() || t.Before(next) {
			next = t
		}
	}
	retry := now.Add(w.interval)

	iter, err := store.SecretLeases(ws)
	if err != nil {
		w.logger.Error("failed to list the secret leases", "error", err)
		return retry
	}
	var revoke []*structs.SecretLease
	var purge []string
	active := 0
	for raw := iter.Next(); raw != nil; raw = iter.Next() {
		l := raw.(*structs.SecretLease)
		if l.Revoked {
			if now.UnixNano() >= l.MaxExpireTime {
				purge = append(purge, l.ID)
			} else {
				soon(time.Unix(0, l.MaxExpireTime))
			}
			continue
		}
		alloc, err := store.AllocByID(ws, l.AllocID)
		if err != nil {
			w.logger.Error("failed to look up the allocation of a lease", "lease_id", l.ID, "error", err)
			soon(retry)
			continue
		}
		switch {
		case alloc == nil || alloc.ClientTerminalStatus():
			revoke = append(revoke, secretLeaseRevoked(l, structs.SecretLeaseRevokeStopped, now))
		case now.UnixNano() >= l.ExpireTime && l.ExpireTime >= l.MaxExpireTime:
			revoke = append(revoke, secretLeaseRevoked(l, structs.SecretLeaseRevokeMaxTTL, now))
		case now.UnixNano() >= l.ExpireTime:
			revoke = append(revoke, secretLeaseRevoked(l, structs.SecretLeaseRevokeExpired, now))
		default:
			active++
			soon(time.Unix(0, l.ExpireTime))
		}
	}
	w.setGauge(active)

	if len(revoke) > 0 {
		if err := w.revoke(revoke); err != nil {
			soon(now.Add(secretSyncBackoffMin))
		}
	}
	if len(purge) > 0 {
		if _, _, err := w.srv.raftApply(structs.SecretLeasePurgeRequestType|structs.IgnoreUnknownTypeFlag,
			&structs.SecretLeasePurgeRequest{IDs: purge}); err != nil {
			w.logger.Warn("failed to remove ended secret leases", "error", err)
			soon(now.Add(secretSyncBackoffMin))
		}
	}

	engines, err := store.SecretEngines(ws)
	if err != nil {
		w.logger.Error("failed to list the secret engines", "error", err)
		return retry
	}
	seen := map[secretEngineKey]struct{}{}
	for raw := engines.Next(); raw != nil; raw = engines.Next() {
		engine := raw.(*structs.SecretEngine)
		key := secretEngineKey{engine.Namespace, engine.Name}
		seen[key] = struct{}{}
		if t := w.engine(ctx, engine, now); !t.IsZero() {
			soon(t)
		}
	}
	w.lock.Lock()
	defer w.lock.Unlock()
	for key := range w.synced {
		if _, ok := seen[key]; !ok {
			delete(w.synced, key)
		}
	}
	return next
}

// revoke revokes leases through Raft, with an audit record for each.
func (w *secretLeaseWatcher) revoke(leases []*structs.SecretLease) error {
	_, err := w.srv.secretLeaseApply(leases)
	for _, l := range leases {
		rec := &structs.SecretAccessEvent{
			Region:    w.srv.Region(),
			Server:    w.srv.config.NodeName,
			Namespace: l.Namespace,
			Path:      l.CredsPath(),
			Operation: structs.SecretOpLeaseRevoke,
			Accessor: &structs.SecretAccessor{
				System:       secretEngineAccessor,
				Namespace:    l.Namespace,
				JobID:        l.JobID,
				TaskGroup:    l.TaskGroup,
				Task:         l.Task,
				AllocationID: l.AllocID,
				NodeID:       l.NodeID,
			},
			Engine:  l.Engine,
			Role:    l.Role,
			LeaseID: l.ID,
			Reason:  l.RevokeReason,
		}
		rec.Result = secretAccessResult(err)
		if err != nil {
			rec.Error = err.Error()
		}
		_ = w.srv.secretAudit(rec, true)
		if err == nil {
			metrics.IncrCounterWithLabels([]string{"server", "secrets", "leases", "revoked"}, 1,
				[]metrics.Label{{Name: "engine", Value: l.Engine}, {Name: "reason", Value: l.RevokeReason}})
		}
	}
	if err != nil {
		w.logger.Warn("failed to revoke secret leases", "leases", len(leases), "error", err)
		return err
	}
	w.logger.Debug("revoked secret leases", "leases", len(leases))
	return nil
}

// engine starts a push to the backend of an engine if one is due and none runs. It
// returns when to look again; zero while a push runs, whose end wakes the
// watcher.
func (w *secretLeaseWatcher) engine(ctx context.Context, engine *structs.SecretEngine, now time.Time) time.Time {
	key := secretEngineKey{engine.Namespace, engine.Name}
	w.lock.Lock()
	defer w.lock.Unlock()
	st := w.synced[key]
	if st == nil {
		st = &secretEngineSyncState{}
		w.synced[key] = st
	}
	if st.running {
		return time.Time{}
	}
	if _, err := w.srv.secretCore(); err != nil {
		w.logger.Debug("postponing the secret engine sync, the secret store is unavailable",
			"namespace", engine.Namespace, "engine", engine.Name, "error", err)
		return now.Add(w.interval)
	}
	if now.Before(st.next) {
		return st.next
	}
	revoked, err := secretEngineRevocations(w.srv.State(), engine.Namespace, engine.Name, now)
	if err != nil {
		return now.Add(secretSyncBackoffMin)
	}
	if secretEngineFingerprint(w.srv, engine, revoked) == st.fingerprint && now.Sub(st.at) < w.resync {
		return st.at.Add(w.resync)
	}

	places := w.places
	if st.failures > 0 {
		places = w.placesFailed
	}
	st.running = true
	w.pushes.Go(func() {
		fingerprint, err := w.pushInPlace(ctx, key, places)
		w.pushEnded(st, key, fingerprint, err)
		select {
		case w.pushed <- struct{}{}:
		default:
		}
	})
	return time.Time{}
}

// pushInPlace pushes when one of the places is free.
func (w *secretLeaseWatcher) pushInPlace(ctx context.Context, key secretEngineKey, places chan struct{}) (string, error) {
	select {
	case places <- struct{}{}:
		defer func() { <-places }()
	case <-ctx.Done():
		return "", ctx.Err()
	}
	var fingerprint string
	// A pass of the watcher does not catch a panic of this goroutine.
	err := panics.Pass(w.logger, "secret_engine_push", func() (err error) {
		fingerprint, err = w.push(ctx, key)
		return err
	})
	return fingerprint, err
}

// push brings the backend of an engine in line, and returns the state that it
// has then.
func (w *secretLeaseWatcher) push(ctx context.Context, key secretEngineKey) (string, error) {
	lock := w.srv.secrets.engineLock(key.namespace, key.name)
	lock.Lock()
	defer lock.Unlock()

	// The engine may have changed while the lock was taken.
	current, err := w.srv.State().SecretEngineByName(nil, key.namespace, key.name)
	if err != nil || current == nil {
		return "", err
	}
	engine := current.Copy()
	revoked, err := secretEngineRevocations(w.srv.State(), engine.Namespace, engine.Name, w.now())
	if err != nil {
		return "", err
	}
	return secretEngineFingerprint(w.srv, engine, revoked), w.sync(ctx, engine, revoked)
}

// pushEnded records the outcome of a push.
func (w *secretLeaseWatcher) pushEnded(st *secretEngineSyncState, key secretEngineKey, fingerprint string, err error) {
	w.lock.Lock()
	defer w.lock.Unlock()
	st.running = false
	now := w.now()
	logger := w.logger.With("namespace", key.namespace, "engine", key.name)
	if err != nil {
		st.failures++
		backoff := secretSyncBackoffMax
		if st.failures <= 7 {
			backoff = min(secretSyncBackoffMin<<(st.failures-1), secretSyncBackoffMax)
		}
		st.next = now.Add(backoff)
		metrics.IncrCounterWithLabels([]string{"server", "secrets", "engine", "sync_failed"}, 1,
			[]metrics.Label{{Name: "engine", Value: key.name}})
		logger.Warn("failed to bring the secret engine's backend in line with its leases",
			"attempt", st.failures, "retry_in", backoff, "error", err)
		return
	}
	if st.failures > 0 {
		logger.Info("brought the secret engine's backend in line with its leases again")
	}
	st.fingerprint, st.at, st.failures, st.next = fingerprint, now, 0, time.Time{}
	metrics.IncrCounterWithLabels([]string{"server", "secrets", "engine", "synced"}, 1,
		[]metrics.Label{{Name: "engine", Value: key.name}})
}

// sync brings the backend of an engine in line. The caller holds the
// engine's lock.
func (w *secretLeaseWatcher) sync(ctx context.Context, engine *structs.SecretEngine, revoked map[string]time.Time) error {
	backend, err := secretengine.For(engine.Type)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, secretEngineTimeout)
	defer cancel()
	return backend.Sync(ctx, &secretengine.SyncRequest{Engine: engine, Revoked: revoked,
		Call: w.srv.secretOperatorCall(engine)})
}

// secretEngineFingerprint describes the state a sync of an engine brings
// the backend to: the engine's version and the revocations.
func secretEngineFingerprint(s *Server, engine *structs.SecretEngine, revoked map[string]time.Time) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%d", engine.ModifyIndex)
	keys := make([]string, 0, len(revoked))
	for k, at := range revoked {
		keys = append(keys, fmt.Sprintf("%s@%d", k, at.Unix()))
	}
	sort.Strings(keys)
	b.WriteString("|" + strings.Join(keys, ","))
	return b.String()
}

// setGauge publishes the number of active leases. A watcher whose term is
// not the newest any more writes nothing.
func (w *secretLeaseWatcher) setGauge(active int) {
	w.srv.secretsGauges.leases.write(w.gaugeTicket, func() {
		w.srv.secretsGauges.leasesActive.Store(int64(active))
		metrics.SetGauge([]string{"server", "secrets", "leases", "active"}, float32(active))
	})
}
