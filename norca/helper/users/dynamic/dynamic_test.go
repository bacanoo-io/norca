// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package dynamic

import (
	"errors"
	"sync"
	"testing"

	"github.com/bacanoo-io/norca/norca/helper/users"
	"github.com/shoenig/test/must"
)

var web = Holder{AllocID: "one", Task: "web"}

func TestStringParse(t *testing.T) {
	name := String(80_042)
	must.Eq(t, "norca:80042", name)

	id, err := Parse(name)
	must.NoError(t, err)
	must.Eq(t, UGID(80_042), id)

	_, err = Parse("nobody")
	must.True(t, errors.Is(err, ErrNotDynamic))

	for _, bad := range []string{"norca:", "norca:x", "norca:-1", "norca:0"} {
		_, err = Parse(bad)
		must.Error(t, err, must.Sprint(bad))
		must.False(t, errors.Is(err, ErrNotDynamic), must.Sprint(bad))
	}
}

func TestLookupUser_dynamic(t *testing.T) {
	uid, gid, home, err := LookupUser("norca:80001")
	must.NoError(t, err)
	must.Eq(t, 80001, uid)
	must.Eq(t, 80001, gid)
	must.Eq(t, Home, home)

	_, _, _, err = LookupUser("norca:nope")
	must.Error(t, err)
}

func TestPoolConfig_Validate(t *testing.T) {
	must.NoError(t, PoolConfig{Min: DefaultMin, Max: DefaultMax}.Validate())
	must.NoError(t, PoolConfig{Min: 5, Max: 5}.Validate())
	must.Error(t, PoolConfig{Min: 0, Max: 5}.Validate())
	must.Error(t, PoolConfig{Min: 6, Max: 5}.Validate())
}

func TestPool_acquireRelease(t *testing.T) {
	p := New(PoolConfig{Min: 10, Max: 12})

	a, err := p.Acquire(web)
	must.NoError(t, err)
	b, err := p.Acquire(web)
	must.NoError(t, err)
	c, err := p.Acquire(web)
	must.NoError(t, err)
	must.Eq(t, []UGID{10, 11, 12}, []UGID{a, b, c})

	_, err = p.Acquire(web)
	must.True(t, errors.Is(err, ErrPoolExhausted))

	p.Release(web, b)
	p.Release(web, b) // releasing twice is harmless
	got, err := p.Acquire(web)
	must.NoError(t, err)
	must.Eq(t, b, got)
}

func TestPool_roundRobin(t *testing.T) {
	p := New(PoolConfig{Min: 10, Max: 12})
	a, _ := p.Acquire(web)
	p.Release(web, a)

	// the next ID comes after the last one handed out, not the freed one
	b, err := p.Acquire(web)
	must.NoError(t, err)
	must.Eq(t, UGID(11), b)
}

func TestPool_restore(t *testing.T) {
	p := New(PoolConfig{Min: 10, Max: 11})
	must.True(t, p.Restore(web, 10))
	must.True(t, p.Restore(web, 10))
	must.False(t, p.Restore(web, 99)) // outside the range
	p.Release(web, 99)

	got, err := p.Acquire(web)
	must.NoError(t, err)
	must.Eq(t, UGID(11), got)

	_, err = p.Acquire(web)
	must.True(t, errors.Is(err, ErrPoolExhausted))
}

// An ID is free when nobody holds it any more, whoever else gives it back.
func TestPool_holders(t *testing.T) {
	p := New(PoolConfig{Min: 10, Max: 10})
	other := Holder{AllocID: "two", Task: "web"}
	must.True(t, p.Restore(web, 10))
	must.True(t, p.Restore(other, 10))

	for _, holder := range []Holder{web, web, {AllocID: "two", Task: "db"}, {AllocID: "three", Task: "web"}} {
		p.Release(holder, 10)
		_, err := p.Acquire(web)
		must.ErrorIs(t, err, ErrPoolExhausted)
	}

	p.Release(other, 10)
	id, err := p.Acquire(web)
	must.NoError(t, err)
	must.Eq(t, UGID(10), id)
}

// After a start of the client the IDs begin behind the highest one that the allocations on the
// disk have. One that files may belong to is taken again only when there is no other.
func TestPool_Avoid(t *testing.T) {
	acquire := func(p Pool, n int) (ids []UGID) {
		for range n {
			id, err := p.Acquire(web)
			must.NoError(t, err)
			ids = append(ids, id)
		}
		return ids
	}

	p := New(PoolConfig{Min: 10, Max: 15})
	p.Avoid(13)
	must.True(t, p.Restore(Holder{AllocID: "two", Task: "web"}, 12))
	p.Avoid(11)
	p.Avoid(9) // outside of the range
	p.Avoid(99)
	must.Eq(t, []UGID{14, 15, 10, 11, 13}, acquire(p, 5))
	_, err := p.Acquire(web)
	must.ErrorIs(t, err, ErrPoolExhausted)

	// It was taken again, so it is one as all others now.
	p.Release(web, 11)
	p.Release(web, 14)
	must.Eq(t, []UGID{14, 11}, acquire(p, 2))

	// The one behind the highest is the first of the range.
	p = New(PoolConfig{Min: 10, Max: 13})
	p.Avoid(13)
	p.Avoid(10)
	must.Eq(t, []UGID{11, 12, 13, 10}, acquire(p, 4))

	// Also the ID of a task that goes on moves the begin.
	p = New(PoolConfig{Min: 10, Max: 13})
	must.True(t, p.Restore(web, 11))
	must.Eq(t, []UGID{12, 13, 10}, acquire(p, 3))
}

func TestPool_concurrent(t *testing.T) {
	p := New(PoolConfig{Min: 1, Max: 200})
	var (
		wg   sync.WaitGroup
		lock sync.Mutex
		seen = make(map[UGID]bool)
	)
	for range 200 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			id, err := p.Acquire(web)
			must.NoError(t, err)
			lock.Lock()
			defer lock.Unlock()
			must.False(t, seen[id], must.Sprintf("id %d handed out twice", id))
			seen[id] = true
		}()
	}
	wg.Wait()
	must.MapLen(t, 200, seen)
}

func TestLookup_sharedWithUsersPackage(t *testing.T) {
	// helper/users answers dynamic names too, for the hooks that write
	// files owned by the task user
	u, err := users.Lookup(String(80_007))
	must.NoError(t, err)
	must.Eq(t, "80007", u.Uid)
	must.Eq(t, "80007", u.Gid)
	must.Eq(t, Home, u.HomeDir)

	uid, err := users.UIDforUser(String(80_007))
	must.NoError(t, err)
	must.Eq(t, 80_007, uid)
}
