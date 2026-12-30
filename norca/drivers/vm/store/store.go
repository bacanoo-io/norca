// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

// Package store keeps the files of VMs on a host: their disks in pools, and the
// images from which the disks are made in a cache.
//
// A pool is a directory that the operator names:
//
//	<pool>/norca-pool                 marks the pool, and is locked by its agent
//	<pool>/images/<sha256>.qcow2      an image, converted to a clean disk
//	<pool>/vms/<owner>/root.qcow2     the root disk of a VM
//	<pool>/vms/<owner>/disk.json      whose disk it is, and what it needs
//	<pool>/tmp/                       what is not complete yet
//
// A file gets its name in images/ or vms/ only when it is complete. So an agent
// that ends at any moment leaves whole files there, and Open empties tmp/. What
// is on the disk is the truth: the store reads it each time and remembers only
// what is going on.
//
// The disk of a VM is deleted only by RemoveRootDisk. A disk that nobody knows is
// reported by Strays. Images are only copies, and one that nobody uses can go at
// any time.
package store

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/dustin/go-humanize"
	"github.com/hashicorp/go-hclog"

	"github.com/bacanoo-io/norca/norca/drivers/vm/virt"
)

// ErrNoSpace says that a pool cannot take a disk or an image now. Another host may.
var ErrNoSpace = errors.New("no space in the pool")

// errClosed ends what still runs when the store is closed.
var errClosed = errors.New("the store for the disks of VMs is closed")

// PoolConfig is a pool as the operator describes it.
type PoolConfig struct {
	Name string
	Path string // has to exist

	// Reserved stays free: a part of the pool, "10%", or a size, "20GiB".
	Reserved string

	// Overcommit is how often the rest can be promised to disks, which are mostly
	// not full. With 1 all of them can be full at the same time.
	Overcommit float64
}

// CacheConfig says where the images are, and how much space they take at most.
// Pool can be empty if there is only one.
type CacheConfig struct {
	Pool, MaxSize string
}

// Store has the pools of one host. Only one store can have a pool open.
type Store struct {
	format     virt.DiskFormat
	log        hclog.Logger
	sys        system
	imageGroup int

	pools    []*pool
	cache    *pool // has the images
	maxCache int64

	ctx  context.Context // ends with Close
	stop context.CancelCauseFunc
	work sync.WaitGroup // all that writes files

	mu       sync.Mutex // also for each look at the files, so that it fits to the rest
	closed   bool
	loads    map[string]*load      // by digest
	holds    map[string]string     // the digest that an owner needs
	making   map[string]*newDisk   // disks that are not complete, by owner
	promises map[*promise]struct{} // disks of VMs that wait for their image
	bookings map[*booking]struct{} // files that are being written
	removed  int                   // counts the disks, for names that are not in use
}

// system is what a test replaces.
type system struct {
	space func(dir string) (fileSystem, error)
	web   *http.Client

	// patience is how long a server may take for its answer, and for each piece of
	// a file.
	patience time.Duration

	// step is called at each step that leaves something on the disk.
	step func(name string) error
}

// Open opens the pools and takes away what an agent left unfinished in them. No
// other agent can have them open.
//
// imageGroup is the group of the user that runs the VMs, or -1. The images belong
// to the agent, and this group can read them. So a guest that breaks out of its VM
// cannot change the image of the next one.
func Open(pools []PoolConfig, cache CacheConfig, imageGroup int, format virt.DiskFormat, log hclog.Logger) (*Store, error) {
	return open(pools, cache, imageGroup, format, log, system{
		space:    spaceOf,
		web:      newWebClient(),
		patience: time.Minute,
	})
}

func open(pools []PoolConfig, cache CacheConfig, imageGroup int, format virt.DiskFormat, log hclog.Logger, sys system) (_ *Store, err error) {
	if sys.step == nil {
		sys.step = func(string) error { return nil }
	}
	s := &Store{
		format: format, log: log, sys: sys, imageGroup: imageGroup,
		loads:    map[string]*load{},
		holds:    map[string]string{},
		making:   map[string]*newDisk{},
		promises: map[*promise]struct{}{},
		bookings: map[*booking]struct{}{},
	}
	s.ctx, s.stop = context.WithCancelCause(context.Background())
	defer func() {
		if err != nil {
			err = errors.Join(err, s.Close())
		}
	}()

	// First all that needs no change on the disk.
	if s.pools, err = readPools(pools); err != nil {
		return nil, err
	}
	if s.cache, err = s.poolNamed(cache.Pool); err != nil {
		return nil, fmt.Errorf("image_cache: %w", err)
	}
	s.maxCache, err = parseSize(cache.MaxSize)
	if err != nil || s.maxCache == 0 {
		return nil, fmt.Errorf(`image_cache: max_size %q is not a size above 0, as "50GiB"`, cache.MaxSize)
	}
	for _, p := range s.pools {
		space, err := sys.space(p.path)
		if err != nil {
			return nil, fmt.Errorf("the space of the pool %q: %w", p.name, err)
		}
		if p.reserved.of(space.total) >= space.total {
			return nil, fmt.Errorf("the pool %q has %s, and all of it is reserved", p.name, human(space.total))
		}
	}

	for _, p := range s.pools {
		if err := p.take(); err != nil {
			return nil, err
		}
	}
	if err := s.tidyImages(); err != nil {
		return nil, err
	}
	return s, nil
}

// Close ends the loads and gives the pools free. A call that still runs returns
// with an error.
func (s *Store) Close() error {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	s.stop(errClosed)
	s.work.Wait()

	s.mu.Lock()
	defer s.mu.Unlock()
	var errs []error
	for _, p := range s.pools {
		errs = append(errs, p.giveFree())
	}
	return errors.Join(errs...)
}

// PoolSpace is the space of the file system of a pool. Pools on the same file
// system each show all of it.
type PoolSpace struct {
	Name       string
	TotalBytes int64
	FreeBytes  int64

	// Problem says why the pool cannot be used now. The sizes are 0 then.
	Problem string
}

// Space returns the space of all pools.
func (s *Store) Space() []PoolSpace {
	s.mu.Lock()
	defer s.mu.Unlock()
	var all []PoolSpace
	for _, p := range s.pools {
		answer := PoolSpace{Name: p.name}
		if space, err := s.spaceOf(p); err != nil {
			answer.Problem = err.Error()
		} else {
			answer.TotalBytes, answer.FreeBytes = space.total, space.free
		}
		all = append(all, answer)
	}
	return all
}

// spaceOf looks at the file system of a pool that is still there.
func (s *Store) spaceOf(p *pool) (fileSystem, error) {
	if err := p.check(); err != nil {
		return fileSystem{}, err
	}
	space, err := s.sys.space(p.path)
	if err != nil {
		return fileSystem{}, fmt.Errorf("the space of the pool %q: %w", p.name, err)
	}
	return space, nil
}

// poolNamed finds a pool. Without a name it is that of the cache, or the only one
// while there is no cache yet.
func (s *Store) poolNamed(name string) (*pool, error) {
	switch {
	case name == "" && s.cache != nil:
		return s.cache, nil
	case name == "" && len(s.pools) == 1:
		return s.pools[0], nil
	case name == "":
		return nil, errors.New("there are several pools, so a pool has to be named")
	}
	for _, p := range s.pools {
		if p.name == name {
			return p, nil
		}
	}
	return nil, fmt.Errorf("there is no pool %q on this host", name)
}

// validOwner has the IDs of VMs. They become the names of directories.
var validOwner = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

func checkOwner(owner string) error {
	if !validOwner.MatchString(owner) {
		return fmt.Errorf("%q is not a name of a VM", owner)
	}
	return nil
}

const digestPrefix = "sha256:"

var validSum = regexp.MustCompile(`^[0-9a-f]{64}$`)

// parseDigest returns the sum in small letters. It is the name of a file.
func parseDigest(digest string) (string, error) {
	sum, found := strings.CutPrefix(strings.ToLower(digest), digestPrefix)
	if !found || !validSum.MatchString(sum) {
		return "", errors.New(`the digest of the image has to be "sha256:" and 64 hexadecimal digits`)
	}
	return sum, nil
}

// spaceError is an error that is ErrNoSpace, with a text of its own.
type spaceError struct {
	text  string
	cause error // can be nil
}

func (e *spaceError) Error() string        { return e.text }
func (e *spaceError) Is(target error) bool { return target == ErrNoSpace }
func (e *spaceError) Unwrap() error        { return e.cause }

// ifFull names the pool if an error says that its file system is full.
func (p *pool) ifFull(err error) error {
	if errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EDQUOT) {
		return &spaceError{fmt.Sprintf("the pool %q is full: %v", p.name, err), err}
	}
	return err
}

// human writes bytes for people. What is missing is no space.
func human(bytes int64) string { return humanize.IBytes(uint64(max(bytes, 0))) }

// removeTmp takes away what a call wrote into tmp/. What stays is taken by the next
// Open.
func (s *Store) removeTmp(path string) {
	if err := os.RemoveAll(path); err != nil {
		s.log.Warn("a temporary file of a pool stays until the next start", "path", path, "error", err)
	}
}

func writeSynced(path string, data []byte) error {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = file.Write(data)
	if err == nil {
		err = file.Sync()
	}
	return errors.Join(err, file.Close())
}

func (p *pool) dir(name string) string { return filepath.Join(p.path, name) }
