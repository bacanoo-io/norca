// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"context"
	"errors"
	"math"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/secretengine"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// The dynamic secrets of the built-in engine on the leader (norca-doc
// content/docs/design/secrets-plan.md, "Rotation and dynamic secrets"):
// creating credentials, rotating the admin credential of an engine and
// bringing the backends in line with the leases. Everything runs on the
// leader, the only server whose secret store core can read the engines'
// leases. The writes of an engine are serialized by the engine's lock.

const (
	// secretEngineAccessor is the system accessor of the audit records of
	// the engines' reads of their admin credentials and of the leader's own
	// lease operations.
	secretEngineAccessor = "secret-engine"

	// secretEngineTimeout bounds a backend operation.
	secretEngineTimeout = 30 * time.Second
)

// secretEngineKey identifies an engine.
type secretEngineKey struct {
	namespace, name string
}

// engineLock returns the lock of an engine, created on first use.
func (ss *serverSecrets) engineLock(namespace, name string) *sync.Mutex {
	ss.engineLocksLock.Lock()
	defer ss.engineLocksLock.Unlock()
	if ss.engineLocks == nil {
		ss.engineLocks = map[secretEngineKey]*sync.Mutex{}
	}
	key := secretEngineKey{namespace, name}
	l := ss.engineLocks[key]
	if l == nil {
		l = &sync.Mutex{}
		ss.engineLocks[key] = l
	}
	return l
}

// addSecretRevocation adds a revoked lease to the revocations of its engine: by
// the reference that the operator gave to the credential, and by the ID of the
// lease. Another instance of the operator may have created a credential for it
// whose answer was lost.
func addSecretRevocation(revoked map[string]time.Time, l *structs.SecretLease) {
	revoked[l.BackendRef] = time.Unix(0, l.RevokeTime)
	revoked[l.ID] = time.Unix(0, l.RevokeTime)
}

// secretEngineRevocations returns the references of the revoked leases of an
// engine whose credentials have not expired yet, see addSecretRevocation.
func secretEngineRevocations(store *state.StateStore, namespace, engine string, now time.Time) (map[string]time.Time, error) {
	iter, err := store.SecretLeasesByEngine(nil, namespace, engine)
	if err != nil {
		return nil, err
	}
	out := map[string]time.Time{}
	for raw := iter.Next(); raw != nil; raw = iter.Next() {
		l := raw.(*structs.SecretLease)
		if l.Revoked && l.BackendRef != "" && now.UnixNano() < l.MaxExpireTime {
			addSecretRevocation(out, l)
		}
	}
	return out, nil
}

// secretEngineSyncRequest builds the state an engine's backend is brought in
// line with.
func (s *Server) secretEngineSyncRequest(engine *structs.SecretEngine) (*secretengine.SyncRequest, error) {
	revoked, err := secretEngineRevocations(s.State(), engine.Namespace, engine.Name, time.Now())
	if err != nil {
		return nil, err
	}
	return &secretengine.SyncRequest{Engine: engine, Revoked: revoked, Call: s.secretOperatorCall(engine)}, nil
}

// secretBackendError is the coded error of a failed backend operation.
func secretBackendError(engine *structs.SecretEngine, op string, err error) error {
	return structs.NewErrRPCCodedf(http.StatusBadGateway, "secret engine %q: %s failed: %v", engine.Name, op, err)
}

// secretEngineUpsert validates an engine with its admin credential, brings
// the backend in line with it and writes it. existing engines keep their
// state and creation time.
func (s *Server) secretEngineUpsert(engine *structs.SecretEngine, checkIndex *uint64) (*structs.SecretEngine, uint64, error) {
	lock := s.secrets.engineLock(engine.Namespace, engine.Name)
	lock.Lock()
	defer lock.Unlock()

	existing, err := s.State().SecretEngineByName(nil, engine.Namespace, engine.Name)
	if err != nil {
		return nil, 0, err
	}
	var current uint64
	if existing != nil {
		current = existing.ModifyIndex
		if existing.Type != engine.Type {
			return nil, 0, structs.NewErrRPCCodedf(http.StatusBadRequest,
				"the type of engine %q can't be changed (%s); delete and recreate it", engine.Name, existing.Type)
		}
		engine.CreateTime = existing.CreateTime
	}
	if checkIndex != nil && *checkIndex != current {
		return nil, 0, structs.ErrSecretConflict
	}
	now := time.Now()
	engine.ModifyTime = now.UnixNano()
	if existing == nil {
		engine.CreateTime = engine.ModifyTime
	}

	backend, err := secretengine.For(engine.Type)
	if err != nil {
		return nil, 0, structs.NewErrRPCCoded(http.StatusBadRequest, err.Error())
	}
	if engine.Operator != nil {
		if engine.Operator.JobID, err = s.secretOperatorJob(engine, existing); err != nil {
			return nil, 0, err
		}
	}
	syncReq, err := s.secretEngineSyncRequest(engine)
	if err != nil {
		return nil, 0, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), secretEngineTimeout)
	defer cancel()
	if err := backend.Sync(ctx, syncReq); err != nil {
		return nil, 0, secretBackendError(engine, "configuring the backend", err)
	}
	return s.secretEngineApply(engine, current)
}

// secretEngineApply writes an engine through Raft.
func (s *Server) secretEngineApply(engine *structs.SecretEngine, expected uint64) (*structs.SecretEngine, uint64, error) {
	resp, index, err := s.raftApply(structs.SecretEngineApplyRequestType|structs.IgnoreUnknownTypeFlag,
		&structs.SecretEngineApplyRequest{Engine: engine, ExpectedIndex: expected})
	if err != nil {
		return nil, 0, err
	}
	if err, ok := resp.(error); ok && err != nil {
		return nil, 0, err
	}
	out, err := s.State().SecretEngineByName(nil, engine.Namespace, engine.Name)
	if err != nil {
		return nil, 0, err
	}
	return out.Copy(), index, nil
}

// secretEngineDelete removes an engine without live leases, with its ended
// leases. With force it is removed although leases have expired without
// being revoked, or the revocations can't be sent to the backend; those
// leases are logged, their credentials may still be valid there.
//
// Leases are created without the engine's lock (secretLeaseCreateOperator),
// also while this function talks to the backend. The purge therefore
// carries the index of the state the leases were judged in, and is refused
// in the FSM if a lease of the engine was written after it; the delete then
// looks again, and fails if the engine has a live lease now.
func (s *Server) secretEngineDelete(namespace, name string, checkIndex *uint64, force bool) (uint64, error) {
	lock := s.secrets.engineLock(namespace, name)
	lock.Lock()
	defer lock.Unlock()

	var index uint64
	var err error
	for attempt := 0; attempt < secretEngineDeleteAttempts; attempt++ {
		index, err = s.secretEngineDeleteOnce(namespace, name, checkIndex, force)
		if !errors.Is(err, structs.ErrSecretEngineLeasesChanged) {
			return index, err
		}
	}
	return 0, structs.NewErrRPCCodedf(http.StatusConflict,
		"the leases of secret engine %q keep changing; try again", name)
}

// secretEngineDeleteAttempts is how often a delete judges the leases of the
// engine again after they changed under it.
const secretEngineDeleteAttempts = 3

// secretEngineDeleteOnce is one attempt of secretEngineDelete; the caller
// holds the engine's lock.
func (s *Server) secretEngineDeleteOnce(namespace, name string, checkIndex *uint64, force bool) (uint64, error) {
	// One snapshot for the engine, its leases and the index the purge is
	// bound to.
	snap, err := s.State().Snapshot()
	if err != nil {
		return 0, err
	}
	leasesIndex, err := snap.LatestIndex()
	if err != nil {
		return 0, err
	}
	existing, err := snap.SecretEngineByName(nil, namespace, name)
	if err != nil {
		return 0, err
	}
	if existing == nil {
		return 0, structs.ErrSecretEngineNotFound
	}
	if checkIndex != nil && *checkIndex != existing.ModifyIndex {
		return 0, structs.ErrSecretConflict
	}
	iter, err := snap.SecretLeasesByEngine(nil, namespace, name)
	if err != nil {
		return 0, err
	}
	live, unrevoked := 0, 0
	// The leases whose credential may still be valid in the backend: those
	// never revoked, and those whose revocation is to be sent.
	var neverRevoked, pending []string
	revoked := map[string]time.Time{}
	now := time.Now()
	for raw := iter.Next(); raw != nil; raw = iter.Next() {
		l := raw.(*structs.SecretLease)
		switch {
		case l.Live(now):
			live++
		case !l.Revoked && l.BackendRef != "" && now.UnixNano() < l.MaxExpireTime:
			// Expired, but the lease watcher has not revoked it yet: its
			// credential may still be valid in the backend.
			unrevoked++
			neverRevoked = append(neverRevoked, l.ID)
		case l.Revoked && l.BackendRef != "" && now.UnixNano() < l.MaxExpireTime:
			pending = append(pending, l.ID)
			addSecretRevocation(revoked, l)
		}
	}
	if live > 0 {
		return 0, structs.NewErrRPCCodedf(http.StatusConflict,
			"secret engine %q has %d live leases; revoke them first (norca secret lease revoke -engine %s)", name, live, name)
	}
	if unrevoked > 0 && !force {
		return 0, structs.NewErrRPCCodedf(http.StatusConflict,
			"secret engine %q has %d expired leases that are not revoked yet; revoke them first (norca secret lease revoke -engine %s)",
			name, unrevoked, name)
	}

	// The purge removes the revoked leases too, and with them the only
	// record of the revocations the backend may not have got yet (the lease
	// watcher sends them later, and forgets a deleted engine): send them
	// now, and keep the engine if that fails. They are those of the
	// snapshot (as secretEngineRevocations returns them): a lease revoked
	// later refuses the purge.
	if err := s.secretEngineSendRevocations(existing, revoked); err != nil {
		if !force {
			return 0, err
		}
		s.logger.Named("secrets").Warn("forced delete of a secret engine: the revocations of its leases could not be sent "+
			"to the backend, their credentials may still be valid there",
			"namespace", namespace, "engine", name, "leases", strings.Join(pending, ","), "error", err)
	}
	if len(neverRevoked) > 0 {
		s.logger.Named("secrets").Warn("forced delete of a secret engine: leases that expired were never revoked, "+
			"their credentials may still be valid at the backend",
			"namespace", namespace, "engine", name, "leases", strings.Join(neverRevoked, ","))
	}
	resp, index, err := s.raftApply(structs.SecretEnginePurgeRequestType|structs.IgnoreUnknownTypeFlag,
		&structs.SecretEnginePurgeRequest{Namespace: namespace, Name: name, ExpectedIndex: existing.ModifyIndex,
			LeasesIndex: leasesIndex})
	if err != nil {
		return 0, err
	}
	if err, ok := resp.(error); ok && err != nil {
		return 0, err
	}
	return index, nil
}

// secretEngineSendRevocations sends the revocations of the leases of an engine to
// its backend before the leases are removed.
func (s *Server) secretEngineSendRevocations(engine *structs.SecretEngine, revoked map[string]time.Time) error {
	if len(revoked) == 0 {
		return nil
	}
	backend, err := secretengine.For(engine.Type)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), secretEngineTimeout)
	defer cancel()
	engine = engine.Copy()
	if err := backend.Sync(ctx, &secretengine.SyncRequest{Engine: engine, Revoked: revoked,
		Call: s.secretOperatorCall(engine)}); err != nil {
		return secretBackendError(engine, "sending the revocations of its leases", err)
	}
	return nil
}

// secretLeaseCreate creates a credential of a role for the task of alloc and
// records its lease. The credential is returned to the caller only.
func (s *Server) secretLeaseCreate(alloc *structs.Allocation, task string, args *structs.SecretLeaseCreateRequest) (*structs.SecretLease, *secretengine.Credential, uint64, error) {
	engine, err := s.State().SecretEngineByName(nil, alloc.Namespace, args.Engine)
	if err != nil {
		return nil, nil, 0, err
	}
	if engine == nil {
		return nil, nil, 0, structs.ErrSecretEngineNotFound
	}
	role := engine.Role(args.Role)
	if role == nil {
		return nil, nil, 0, structs.NewErrRPCCodedf(http.StatusNotFound,
			"secret engine %q has no role %q", args.Engine, args.Role)
	}
	return s.secretLeaseCreateOperator(engine, role, alloc, task, args)
}

// secretLeaseApply writes leases through Raft.
func (s *Server) secretLeaseApply(leases []*structs.SecretLease) (uint64, error) {
	resp, index, err := s.raftApply(structs.SecretLeaseApplyRequestType|structs.IgnoreUnknownTypeFlag,
		&structs.SecretLeaseApplyRequest{Leases: leases})
	if err != nil {
		return 0, err
	}
	if err, ok := resp.(error); ok && err != nil {
		return 0, err
	}
	return index, nil
}

// newSecretLease returns a lease of a role for a task.
func newSecretLease(engine *structs.SecretEngine, role *structs.SecretEngineRole, alloc *structs.Allocation, task string,
	args *structs.SecretLeaseCreateRequest, now time.Time) *structs.SecretLease {

	return &structs.SecretLease{
		ID:            uuid.Generate(),
		Namespace:     alloc.Namespace,
		Engine:        engine.Name,
		EngineType:    engine.Type,
		Role:          role.Name,
		SecretName:    args.SecretName,
		AllocID:       alloc.ID,
		JobID:         alloc.JobID,
		TaskGroup:     alloc.TaskGroup,
		Task:          task,
		NodeID:        alloc.NodeID,
		TTL:           role.TTL,
		MaxTTL:        role.MaxTTL,
		IssueTime:     now.UnixNano(),
		ExpireTime:    now.Add(role.TTL).UnixNano(),
		MaxExpireTime: now.Add(role.MaxTTL).UnixNano(),
	}
}

// secretLeaseRenew extends a live lease by its TTL, up to its max_ttl.
func (s *Server) secretLeaseRenew(lease *structs.SecretLease) (*structs.SecretLease, structs.SecretItems, uint64, error) {
	now := time.Now()
	if !lease.Live(now) {
		return nil, nil, 0, structs.ErrSecretLeaseRevoked
	}
	result, err := s.secretLeaseRenewBackend(lease)
	if err != nil {
		return nil, nil, 0, err
	}
	renewed := lease.Copy()
	var items structs.SecretItems
	if result != nil {
		items = result.Items
		// A replaced credential has its own end; the old limit does not hold
		// for it. An end that is too far away for a lease means no end: then
		// max_ttl decides, from now on.
		limit := renewed.MaxExpireTime
		if len(items) > 0 && !result.Expires.IsZero() {
			limit = math.MaxInt64
			if result.Expires.After(time.Unix(0, math.MaxInt64)) {
				limit = now.Add(lease.MaxTTL).UnixNano()
			}
		}
		if renewed.MaxExpireTime, err = secretCredentialEnd(result.Expires, now, limit); err != nil {
			return nil, nil, 0, structs.NewErrRPCCodedf(http.StatusBadGateway,
				"secret engine %q: renewing the credential failed: %v", lease.Engine, err)
		}
	}
	renewed.ExpireTime = min(now.Add(lease.TTL).UnixNano(), renewed.MaxExpireTime)
	renewed.RenewTime = now.UnixNano()
	renewed.Renewals++
	index, err := s.secretLeaseApply([]*structs.SecretLease{renewed})
	if err != nil {
		return nil, nil, 0, err
	}
	out, err := s.State().SecretLeaseByID(nil, lease.ID)
	if err != nil || out == nil {
		return nil, nil, 0, errors.Join(structs.ErrSecretLeaseNotFound, err)
	}
	return out.Copy(), items, index, nil
}

// secretCredentialEnd returns when a credential ends, in the form of a lease:
// when its operator says, zero for nothing said, and at limit at the latest. An
// operator can mean "no end" with a date so far away that it does not fit into
// the form.
func secretCredentialEnd(expires, now time.Time, limit int64) (int64, error) {
	switch {
	case expires.IsZero() || expires.After(time.Unix(0, limit)):
		return limit, nil
	case !expires.After(now):
		return 0, errors.New("the credential of the operator has ended already")
	}
	return expires.UnixNano(), nil
}

// secretLeaseRevoked returns the revoked copy of a lease.
func secretLeaseRevoked(lease *structs.SecretLease, reason string, now time.Time) *structs.SecretLease {
	out := lease.Copy()
	out.Revoked = true
	out.RevokeTime = now.UnixNano()
	out.RevokeReason = reason
	return out
}
