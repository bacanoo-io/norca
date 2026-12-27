// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

// Package dynamic hands out anonymous user IDs to tasks that do not name a
// user, for drivers that run tasks without an image (exec2).
//
// A task gets a UID from a range reserved on the client for this purpose and
// the same value as GID. The user does not exist in /etc/passwd: the task
// runner passes it to the driver as a synthetic user name, which the driver
// turns back into the IDs with LookupUser.
package dynamic

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"

	"github.com/bacanoo-io/norca/norca/helper/users"
)

// UGID is a dynamic user ID, used as both UID and GID.
type UGID int

const (
	// DefaultMin and DefaultMax bound the range of dynamic user IDs when the
	// client configuration does not set one.
	DefaultMin UGID = 80_000
	DefaultMax UGID = 89_999

	// Home is the home directory of a dynamic user: there is none.
	Home = users.DynamicHome
)

var (
	// ErrPoolExhausted is returned when every ID of the range is in use.
	ErrPoolExhausted = errors.New("no free dynamic user ID")

	// ErrNotDynamic is returned by Parse for the name of a real user.
	ErrNotDynamic = errors.New("not a dynamic user")
)

// String is the synthetic user name of id, as the driver receives it.
func String(id UGID) string {
	return users.DynamicPrefix + strconv.Itoa(int(id))
}

// Parse returns the ID in a synthetic user name, or ErrNotDynamic when user
// is not one.
func Parse(user string) (UGID, error) {
	rest, ok := strings.CutPrefix(user, users.DynamicPrefix)
	if !ok {
		return 0, ErrNotDynamic
	}
	n, err := strconv.Atoi(rest)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("invalid dynamic user %q", user)
	}
	return UGID(n), nil
}

// LookupUser returns the UID, GID and home directory of user, which is
// either a synthetic name made by String or the name of a real user.
func LookupUser(user string) (int, int, string, error) {
	if _, err := Parse(user); err != nil && !errors.Is(err, ErrNotDynamic) {
		return 0, 0, "", err
	}

	// users.Lookup answers a dynamic user from its name
	u, err := users.Lookup(user)
	if err != nil {
		return 0, 0, "", fmt.Errorf("failed to look up user %q: %w", user, err)
	}
	uid, err := strconv.Atoi(u.Uid)
	if err != nil {
		return 0, 0, "", fmt.Errorf("user %q has a non-numeric uid %q", user, u.Uid)
	}
	gid, err := strconv.Atoi(u.Gid)
	if err != nil {
		return 0, 0, "", fmt.Errorf("user %q has a non-numeric gid %q", user, u.Gid)
	}
	return uid, gid, u.HomeDir, nil
}

// Holder is the task that holds an ID.
type Holder struct {
	AllocID string
	Task    string
}

// Pool hands out the IDs of a range, each to one task at a time. After a restart of the
// client an ID can have more than one holder. It is free again when it has none.
type Pool interface {
	// Acquire returns a free ID, which holder has from now on.
	Acquire(holder Holder) (UGID, error)

	// Restore makes holder one of the holders of id, for a task the client recovers after a
	// restart. It returns false for an ID outside of the range, which the pool never hands out.
	Restore(holder Holder, id UGID) bool

	// Avoid tells the pool that files of a task that ended before the client started may belong
	// to id. The pool hands it out again only when it has no other.
	Avoid(id UGID)

	// Release takes id from holder. It does nothing when holder does not have it.
	Release(holder Holder, id UGID)
}

// PoolConfig is the range of a Pool, inclusive at both ends.
type PoolConfig struct {
	Min UGID
	Max UGID
}

// Validate checks that the range is usable.
func (c PoolConfig) Validate() error {
	switch {
	case c.Min <= 0 || c.Max <= 0:
		return fmt.Errorf("dynamic user range must be positive, got %d-%d", c.Min, c.Max)
	case c.Min > c.Max:
		return fmt.Errorf("dynamic user range start %d is above its end %d", c.Min, c.Max)
	}
	return nil
}

// New returns a Pool over the range of c, which must be valid.
//
// The first ID is the one behind the highest that Restore and Avoid name before, and the
// pool goes round at the end of the range.
func New(c PoolConfig) Pool {
	return &pool{
		min: c.Min, max: c.Max, next: c.Min,
		holders: make(map[UGID]map[Holder]struct{}),
		avoid:   make(map[UGID]struct{}),
	}
}

type pool struct {
	lock     sync.Mutex
	min, max UGID
	next     UGID                         // where the search for a free ID starts
	highest  UGID                         // of the IDs from before the start of the client, or 0
	holders  map[UGID]map[Holder]struct{} // the IDs in use; none has an empty set
	avoid    map[UGID]struct{}            // the IDs that are taken only when there is no other
}

func (p *pool) Acquire(holder Holder) (UGID, error) {
	p.lock.Lock()
	defer p.lock.Unlock()

	size := int(p.max-p.min) + 1
	if len(p.holders) >= size {
		return 0, ErrPoolExhausted
	}

	// round robin from the last handed out ID, so that an ID just released
	// is not handed out again right away
	for _, last := range []bool{false, true} {
		id := p.next
		for range size {
			_, taken := p.holders[id]
			if _, avoid := p.avoid[id]; !taken && (!avoid || last) {
				p.holders[id] = map[Holder]struct{}{holder: {}}
				delete(p.avoid, id)
				p.next = p.wrap(id + 1)
				return id, nil
			}
			id = p.wrap(id + 1)
		}
	}
	return 0, ErrPoolExhausted
}

func (p *pool) wrap(id UGID) UGID {
	if id > p.max {
		return p.min
	}
	return id
}

func (p *pool) Restore(holder Holder, id UGID) bool {
	if !p.inRange(id) {
		return false
	}
	p.lock.Lock()
	defer p.lock.Unlock()
	if p.holders[id] == nil {
		p.holders[id] = make(map[Holder]struct{})
	}
	p.holders[id][holder] = struct{}{}
	p.beginBehind(id)
	return true
}

func (p *pool) Avoid(id UGID) {
	if !p.inRange(id) {
		return
	}
	p.lock.Lock()
	defer p.lock.Unlock()
	p.avoid[id] = struct{}{}
	p.beginBehind(id)
}

func (p *pool) inRange(id UGID) bool { return id >= p.min && id <= p.max }

func (p *pool) beginBehind(id UGID) {
	if id > p.highest {
		p.highest = id
		p.next = p.wrap(id + 1)
	}
}

func (p *pool) Release(holder Holder, id UGID) {
	p.lock.Lock()
	defer p.lock.Unlock()
	delete(p.holders[id], holder)
	if len(p.holders[id]) == 0 {
		delete(p.holders, id)
	}
}
