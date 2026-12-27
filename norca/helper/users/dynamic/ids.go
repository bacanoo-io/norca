// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package dynamic

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/hashicorp/go-hclog"
)

// Record is what the client saves of the dynamic users of an allocation. All its IDs are in use
// as long as the record is there, as files in the directory of the allocation belong to them.
type Record struct {
	// Tasks has the IDs by the name of the task. It can have tasks that the job does not have
	// any more, or that name a user now: files that came with the data belong to them.
	Tasks map[string]UGID

	// Others are IDs that files belong to, and of which the task is not known.
	Others []UGID

	// TakenBy is the allocation that got the data and the IDs, if any. No second one does.
	TakenBy string

	// LeftSince is the run of the machine in which a process of the allocation could not be
	// stopped. The IDs are in use until the next one, also when the directory is gone.
	LeftSince string
}

// Copy returns a copy of r, which may be nil.
func (r *Record) Copy() *Record {
	if r == nil {
		return &Record{}
	}
	c := *r
	c.Tasks, c.Others = maps.Clone(r.Tasks), slices.Clone(r.Others)
	return &c
}

func (r *Record) all() []UGID {
	return slices.AppendSeq(slices.Clone(r.Others), maps.Values(r.Tasks))
}

// addOther adds an ID whose task is not known, or has another one.
func (r *Record) addOther(id UGID) {
	if !slices.Contains(r.Others, id) {
		r.Others = append(r.Others, id)
	}
}

// Store is where the client keeps the records, by the ID of the allocation.
type Store interface {
	// PutDynamicUsers saves the record of an allocation. A nil one deletes it.
	PutDynamicUsers(allocID string, r *Record) error
}

// unknownBoot stands for a run of a machine that does not name them.
const unknownBoot = "unknown"

// IDs hands out the dynamic users of a client to its allocations, and knows which allocation has
// which. It saves each change before it returns, so that a client that ends at any time finds
// the same IDs again. A nil IDs has none.
type IDs struct {
	store  Store
	bootID string
	logger hclog.Logger

	min, max UGID

	lock    sync.Mutex
	records map[string]*Record           // by allocation
	users   map[UGID]map[string]struct{} // the allocations that have an ID; never an empty set
	next    UGID                         // where the search for a free ID starts
	highest UGID                         // of the IDs from before the start of the client, or 0
}

// NewIDs returns the IDs of the range of c, which must be valid. bootID names this run of the
// machine.
func NewIDs(c PoolConfig, store Store, bootID string, logger hclog.Logger) *IDs {
	if bootID == "" {
		bootID = unknownBoot
	}
	return &IDs{
		store: store, bootID: bootID, logger: logger.Named("dynamic_users"),
		min: c.Min, max: c.Max, next: c.Min,
		records: make(map[string]*Record),
		users:   make(map[UGID]map[string]struct{}),
	}
}

// Load takes the saved records after a start of the client. A nil one did not read. The first
// new ID is the one behind the highest that is in use.
func (s *IDs) Load(records map[string]*Record) {
	s.lock.Lock()
	defer s.lock.Unlock()
	for allocID, r := range records {
		if r == nil {
			if err := s.store.PutDynamicUsers(allocID, nil); err != nil {
				s.logger.Error("failed to remove a damaged record of dynamic users", "alloc_id", allocID, "error", err)
			}
			continue
		}
		s.set(allocID, r)
		s.beginBehind(r)
		if r.LeftSince != "" && r.LeftSince != s.bootID {
			// the processes ended with the machine
			r = r.Copy()
			r.LeftSince = ""
			if err := s.save(allocID, r); err != nil {
				s.logger.Warn("dynamic users stay in use", "alloc_id", allocID, "error", err)
			}
		}
		if outside := slices.DeleteFunc(r.all(), s.inRange); len(outside) > 0 {
			s.logger.Warn("an allocation keeps dynamic users that are outside of the configured range",
				"alloc_id", allocID, "ids", outside)
		}
	}
}

// Learn takes what the files of an allocation tell of its IDs, when no record does. The IDs are
// in use also when they cannot be saved: the next client learns them again.
func (s *IDs) Learn(allocID string, r *Record) error {
	s.lock.Lock()
	defer s.lock.Unlock()
	s.beginBehind(r)
	s.set(allocID, r)
	return s.save(allocID, r)
}

// Has returns whether there is a record of the allocation.
func (s *IDs) Has(allocID string) bool {
	s.lock.Lock()
	defer s.lock.Unlock()
	return s.records[allocID] != nil
}

// Sweep releases the IDs of all allocations that are not there any more.
func (s *IDs) Sweep(there func(allocID string) bool) {
	s.lock.Lock()
	defer s.lock.Unlock()
	for allocID := range s.records {
		if !there(allocID) {
			if err := s.release(allocID); err != nil {
				s.logger.Warn("dynamic users stay in use", "alloc_id", allocID, "error", err)
			}
		}
	}
}

// Of returns the ID of a task, or 0 when it has none.
func (s *IDs) Of(allocID, task string) UGID {
	if s == nil {
		return 0
	}
	s.lock.Lock()
	defer s.lock.Unlock()
	if r := s.records[allocID]; r != nil {
		return r.Tasks[task]
	}
	return 0
}

// Assign gives an ID to each of the tasks that has none yet, or to none of them.
func (s *IDs) Assign(allocID string, tasks ...string) error {
	if s == nil {
		if len(tasks) == 0 {
			return nil
		}
		return errors.New("the driver runs tasks as dynamic users, but the client has no dynamic users")
	}
	s.lock.Lock()
	defer s.lock.Unlock()
	r := s.records[allocID].Copy()
	changed := false
	for _, task := range tasks {
		if r.Tasks[task] != 0 {
			continue
		}
		id, ok := s.free(r)
		if !ok {
			return fmt.Errorf("%w for task %q: the allocations on this node, with those that have ended and are not "+
				"collected yet, use those of the range %d-%d (dynamic_user_min and dynamic_user_max of the client)",
				ErrPoolExhausted, task, s.min, s.max)
		}
		if r.Tasks == nil {
			r.Tasks = make(map[string]UGID)
		}
		r.Tasks[task] = id
		changed = true
	}
	if !changed {
		return nil
	}
	return s.save(allocID, r)
}

// free returns the next ID that neither an allocation nor r has. It goes round, so that an ID
// that has just become free is not handed out again right away.
func (s *IDs) free(r *Record) (UGID, bool) {
	taken := r.all()
	for range int(s.max-s.min) + 1 {
		id := s.next
		s.next = s.wrap(id + 1)
		if len(s.users[id]) == 0 && !slices.Contains(taken, id) {
			return id, true
		}
	}
	return 0, false
}

// Take gives the IDs of the allocation from to the allocation to, which takes over its data.
// from keeps them too, as its directory still has other files. It is an error when the data
// must not go: another allocation has got it, or a process of from may still run and use it.
//
// from is saved first: a client that ends before to is saved gives the IDs to nobody else.
func (s *IDs) Take(from, to string) error {
	if s == nil {
		return nil
	}
	s.lock.Lock()
	defer s.lock.Unlock()
	old := s.records[from]
	switch {
	case old == nil:
		return nil
	case old.TakenBy != "" && old.TakenBy != to:
		return fmt.Errorf("allocation %s has taken the data of allocation %s already", old.TakenBy, from)
	case old.LeftSince != "":
		return fmt.Errorf("processes of allocation %s may still use its data, as they could not be stopped", from)
	}

	if old.TakenBy == "" {
		old = old.Copy()
		old.TakenBy = to
		if err := s.save(from, old); err != nil {
			return err
		}
	}
	r := s.records[to].Copy()
	if r.Tasks == nil {
		r.Tasks = make(map[string]UGID)
	}
	for task, id := range old.Tasks {
		if own := r.Tasks[task]; own != 0 && own != id {
			r.addOther(own)
		}
		r.Tasks[task] = id
	}
	for _, id := range old.Others {
		r.addOther(id)
	}
	return s.save(to, r)
}

// MarkLeft says that a process of the allocation could not be stopped. Its IDs stay in use until
// the machine is started again.
func (s *IDs) MarkLeft(allocID string) {
	if s == nil {
		return
	}
	s.lock.Lock()
	defer s.lock.Unlock()
	if s.records[allocID] == nil {
		return
	}
	r := s.records[allocID].Copy()
	r.LeftSince = s.bootID
	s.logger.Warn("keeping the dynamic users of an allocation until the machine is started again, as processes may be left",
		"alloc_id", allocID, "ids", r.all())
	if err := s.save(allocID, r); err != nil {
		s.logger.Error("a restarted client will not know that processes of an allocation may be left",
			"alloc_id", allocID, "error", err)
		s.set(allocID, r)
	}
}

// Release says that the directory of the allocation is gone. Its IDs are free when no other
// allocation has them, and no process may be left.
func (s *IDs) Release(allocID string) error {
	if s == nil {
		return nil
	}
	s.lock.Lock()
	defer s.lock.Unlock()
	return s.release(allocID)
}

func (s *IDs) release(allocID string) error {
	r := s.records[allocID]
	if r == nil || r.LeftSince != "" {
		return nil
	}
	if err := s.store.PutDynamicUsers(allocID, nil); err != nil {
		return fmt.Errorf("failed to remove the saved dynamic users of the allocation: %w", err)
	}
	delete(s.records, allocID)
	for _, id := range r.all() {
		delete(s.users[id], allocID)
		if len(s.users[id]) == 0 {
			delete(s.users, id)
		}
	}
	return nil
}

func (s *IDs) save(allocID string, r *Record) error {
	if err := s.store.PutDynamicUsers(allocID, r); err != nil {
		return fmt.Errorf("failed to save the dynamic users of the allocation: %w", err)
	}
	s.set(allocID, r)
	return nil
}

// set puts r in the place of the record of the allocation. r has all IDs of that one.
func (s *IDs) set(allocID string, r *Record) {
	s.records[allocID] = r
	for _, id := range r.all() {
		if s.users[id] == nil {
			s.users[id] = make(map[string]struct{})
		}
		s.users[id][allocID] = struct{}{}
	}
}

func (s *IDs) beginBehind(r *Record) {
	for _, id := range r.all() {
		if s.inRange(id) && id > s.highest {
			s.highest = id
			s.next = s.wrap(id + 1)
		}
	}
}

func (s *IDs) wrap(id UGID) UGID {
	if id > s.max {
		return s.min
	}
	return id
}

func (s *IDs) inRange(id UGID) bool { return id >= s.min && id <= s.max }

// InRange returns whether the client hands out id.
func (s *IDs) InRange(id int) bool { return s != nil && s.inRange(UGID(id)) }

// ownerPrefix starts the name of the owner of a file in an archive, when that is a dynamic user.
// The name of the task follows, if it is known. No user of a machine has a name with a colon.
const ownerPrefix = "norca-task:"

// OwnerName returns the name that a file of the allocation has as its owner in an archive. The
// number means nothing on another node. It is empty for an ID that is not a dynamic one.
func (s *IDs) OwnerName(allocID string, id int) string {
	if s == nil {
		return ""
	}
	s.lock.Lock()
	defer s.lock.Unlock()
	if r := s.records[allocID]; r != nil {
		for task, own := range r.Tasks {
			if own == UGID(id) {
				return ownerPrefix + task
			}
		}
		if slices.Contains(r.Others, UGID(id)) {
			return ownerPrefix
		}
	}
	if s.inRange(UGID(id)) {
		return ownerPrefix
	}
	return ""
}

// ParseOwnerName returns the task in a name of OwnerName, empty when the sender did not know it,
// and whether name is one.
func ParseOwnerName(name string) (task string, dynamic bool) {
	return strings.CutPrefix(name, ownerPrefix)
}
