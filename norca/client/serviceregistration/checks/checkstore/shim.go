// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package checkstore

import (
	"errors"
	"sync"
	"time"

	"github.com/bacanoo-io/norca/norca/client/serviceregistration/checks"
	"github.com/bacanoo-io/norca/norca/client/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/hashicorp/go-hclog"
	"golang.org/x/exp/maps"
	"golang.org/x/exp/slices"
)

// A Shim is used to track the latest check status information, one layer above
// the client persistent store so we can do efficient indexing, etc.
type Shim interface {
	// Set the latest result for a specific check. A pending result is only
	// set for a check that has none yet.
	Set(allocID string, result *structs.CheckQueryResult) error

	// Get returns the latest result of a check, nil if it has none (Norca).
	Get(allocID string, id structs.CheckID) *structs.CheckQueryResult

	// Replace sets the latest result of a check if the one it has is still
	// before, as Get returned it, and returns whether it is. A run of the check
	// that began before its results were reset or removed says nothing about
	// what runs now (Norca).
	Replace(allocID string, before, result *structs.CheckQueryResult) bool

	// List the latest results for a specific allocation.
	List(allocID string) map[structs.CheckID]*structs.CheckQueryResult

	// Difference returns the set of IDs being stored that are not in ids.
	Difference(allocID string, ids []structs.CheckID) []structs.CheckID

	// Remove will remove ids from the cache and persistent store.
	Remove(allocID string, ids []structs.CheckID) error

	// Purge results for a specific allocation.
	Purge(allocID string) error

	// Reset marks the existing results of ids as pending, discarding results
	// that no longer describe the workload (e.g. after a task restart). It is
	// done for all of ids, also when one cannot be saved (Norca).
	Reset(allocID string, ids []structs.CheckID) error

	// Snapshot returns a copy of the current status of every check indexed by
	// checkID, for use by CheckWatcher.
	Snapshot() map[string]string
}

// shim holds the latest result of each check in the memory. The persistent store has its status: a
// result with the status of the one before is not written, unless that one could not be (Norca).
type shim struct {
	log hclog.Logger

	db state.StateDB

	lock    sync.RWMutex
	current checks.ClientResults

	// unsaved has the checks whose latest status the persistent store did not
	// take. Their next result is written, whatever its status.
	unsaved map[string]map[structs.CheckID]struct{}
}

// NewStore creates a new store.
func NewStore(log hclog.Logger, db state.StateDB) Shim {
	s := &shim{
		log:     log.Named("check_store"),
		db:      db,
		current: make(checks.ClientResults),
		unsaved: make(map[string]map[structs.CheckID]struct{}),
	}
	s.restore()
	return s
}

func (s *shim) restore() {
	s.lock.Lock()
	defer s.lock.Unlock()

	results, err := s.db.GetCheckResults()
	if err != nil {
		s.log.Error("failed to restore health check results", "error", err)
		// may as well continue and let the check observers repopulate - maybe
		// the persistent storage error was transitory
		return
	}

	for id, m := range results {
		s.current[id] = maps.Clone(m)
	}
}

func (s *shim) Set(allocID string, qr *structs.CheckQueryResult) error {
	s.lock.Lock()
	defer s.lock.Unlock()

	// only insert a stub if no result exists yet
	if _, exists := s.current[allocID][qr.ID]; exists && qr.Status == structs.CheckPending {
		return nil
	}
	return s.set(allocID, qr)
}

func (s *shim) Get(allocID string, id structs.CheckID) *structs.CheckQueryResult {
	s.lock.RLock()
	defer s.lock.RUnlock()
	return s.current[allocID][id]
}

func (s *shim) Replace(allocID string, before, result *structs.CheckQueryResult) bool {
	s.lock.Lock()
	defer s.lock.Unlock()

	if before == nil || s.current[allocID][result.ID] != before {
		return false
	}
	_ = s.set(allocID, result) // logged, and written with the next result
	return true
}

// set makes qr the latest result of its check. The lock is held.
func (s *shim) set(allocID string, qr *structs.CheckQueryResult) error {
	if _, exists := s.current[allocID]; !exists {
		s.current[allocID] = make(map[structs.CheckID]*structs.CheckQueryResult)
	}
	previous, exists := s.current[allocID][qr.ID]

	s.log.Trace("setting check status", "alloc_id", allocID, "check_id", qr.ID, "status", qr.Status)

	// always keep in-memory shim up to date with latest result
	s.current[allocID][qr.ID] = qr

	// only update persistent store if status changes (optimization)
	// on Client restart restored check results may be outdated but the status
	// is the same as the most recent result
	if _, unsaved := s.unsaved[allocID][qr.ID]; exists && previous.Status == qr.Status && !unsaved {
		return nil
	}
	if err := s.db.PutCheckResult(allocID, qr); err != nil {
		if s.unsaved[allocID] == nil {
			s.unsaved[allocID] = make(map[structs.CheckID]struct{})
		}
		s.unsaved[allocID][qr.ID] = struct{}{}
		s.log.Error("failed to save check status; it is saved with the next result",
			"alloc_id", allocID, "check_id", qr.ID, "error", err)
		return err
	}
	delete(s.unsaved[allocID], qr.ID)
	return nil
}

func (s *shim) List(allocID string) map[structs.CheckID]*structs.CheckQueryResult {
	s.lock.RLock()
	defer s.lock.RUnlock()

	m, exists := s.current[allocID]
	if !exists {
		return nil
	}

	return maps.Clone(m)
}

func (s *shim) Purge(allocID string) error {
	s.lock.Lock()
	defer s.lock.Unlock()

	// remove from our map
	delete(s.current, allocID)
	delete(s.unsaved, allocID)

	// remove from persistent store
	return s.db.PurgeCheckResults(allocID)
}

func (s *shim) Remove(allocID string, ids []structs.CheckID) error {
	s.lock.Lock()
	defer s.lock.Unlock()

	// remove from cache
	for _, id := range ids {
		delete(s.current[allocID], id)
		delete(s.unsaved[allocID], id)
	}

	// remove from persistent store
	return s.db.DeleteCheckResults(allocID, ids)
}

func (s *shim) Reset(allocID string, ids []structs.CheckID) error {
	s.lock.Lock()
	defer s.lock.Unlock()

	var errs []error
	now := time.Now().UTC().Unix()
	for _, id := range ids {
		previous, exists := s.current[allocID][id]
		if !exists {
			continue
		}

		qr := *previous
		qr.Status = structs.CheckPending
		qr.StatusCode = 0
		qr.Output = "nomad: waiting to run"
		qr.Timestamp = now
		// also a new one for a pending result: a run that began before ends
		// without effect
		if err := s.set(allocID, &qr); err != nil {
			errs = append(errs, err)
		}
	}

	return errors.Join(errs...)
}

func (s *shim) Difference(allocID string, ids []structs.CheckID) []structs.CheckID {
	s.lock.Lock()
	defer s.lock.Unlock()

	var remove []structs.CheckID
	for id := range s.current[allocID] {
		if !slices.Contains(ids, id) {
			remove = append(remove, id)
		}
	}

	return remove
}

func (s *shim) Snapshot() map[string]string {
	s.lock.RLock()
	defer s.lock.RUnlock()

	result := make(map[string]string)
	for _, m := range s.current {
		for checkID, status := range m {
			result[string(checkID)] = string(status.Status)
		}
	}
	return result
}
