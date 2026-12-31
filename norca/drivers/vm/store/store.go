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
// is on the disk is the truth: the store reads a pool each time that it needs it, and
// keeps this only for questions about other pools, see turn.
//
// A file system can stop to answer, or be unmounted. Then its pool is away, and the
// others go on. So nobody looks at the files of a pool with a lock that others need,
// see ask, and nobody waits for a pool that he does not need. What the store took for
// a file stays taken until the file is gone.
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
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// ErrNoSpace says that a pool cannot take a disk or an image now. Another host may.
var ErrNoSpace = errors.New("no space in the pool")

// ErrPoolAway says that the file system of a pool is not mounted, does not answer, or
// is another one now. The same call can work later.
var ErrPoolAway = errors.New("the pool cannot be used now")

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

	converting chan struct{} // one image at a time, see conversion

	mu         sync.Mutex // never held while somebody looks at a file
	closed     bool
	loads      map[string]*load       // by digest
	holds      map[string]string      // the digest that an owner needs
	promises   map[string]*promise    // disks that will come, by owner
	making     map[string]*newDisk    // disks that are not complete, by owner
	removals   map[*removal]struct{}  // disks that are not gone yet
	bookings   map[*booking]struct{}  // files that are being written
	conversion *conversion            // the one that runs, or nil
	leaving    map[string]bool        // images that have to go, by path. True while one is removed
	timers     map[string]*time.Timer // end the holds of VMs that get no disk, by owner
	names      int                    // counts the names in tmp/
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

	// answer is how long a file system may take for a look at a file.
	answer time.Duration

	// hold is how long the store waits for the disk of a VM that has its image.
	hold time.Duration

	mounted func(dir *os.File) (bool, error)
	owner   func(os.FileInfo) int
}

// Open opens the pools and takes away what an agent left unfinished in them. No
// other agent can have them open. If the file system of a pool is not mounted or does
// not answer, Open goes on without it, and Space says so. The pool comes back alone.
//
// stateDir is a directory of the agent that outlives it, and is not in a pool. The
// store remembers there which pools are mounts.
//
// imageGroup is the group of the user that runs the VMs, or -1. The images belong
// to the agent, and this group can read them. So a guest that breaks out of its VM
// cannot change the image of the next one.
func Open(pools []PoolConfig, cache CacheConfig, stateDir string, imageGroup int, format virt.DiskFormat, log hclog.Logger) (*Store, error) {
	return open(pools, cache, stateDir, imageGroup, format, log, system{
		space:    spaceOf,
		web:      newWebClient(),
		patience: time.Minute,
		answer:   5 * time.Second,
		hold:     10 * time.Minute,
		mounted:  isMount,
		owner:    ownerOf,
	})
}

func open(pools []PoolConfig, cache CacheConfig, stateDir string, imageGroup int, format virt.DiskFormat, log hclog.Logger, sys system) (_ *Store, err error) {
	if sys.step == nil {
		sys.step = func(string) error { return nil }
	}
	s := &Store{
		format: format, log: log, sys: sys, imageGroup: imageGroup,
		loads:    map[string]*load{},
		holds:    map[string]string{},
		making:   map[string]*newDisk{},
		promises: map[string]*promise{},
		timers:   map[string]*time.Timer{},
		removals: map[*removal]struct{}{},
		bookings: map[*booking]struct{}{},

		leaving: map[string]bool{},

		converting: make(chan struct{}, 1),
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
	remembered, err := readMemory(stateDir)
	if err != nil {
		return nil, err
	}
	for _, p := range s.pools {
		p.sys, p.log, p.memory, p.imageGroup = &s.sys, log, remembered, imageGroup
	}
	if err := s.openPools(); err != nil {
		return nil, err
	}
	if err := s.tidyImages(); err != nil {
		return nil, err
	}
	return s, nil
}

// openPools opens all pools that are there. An error is one that an operator has to
// repair.
func (s *Store) openPools() error {
	there := map[*pool]found{}
	for _, p := range s.pools {
		now, err := ask(s.ctx, p, p.find)
		if _, isKnown := p.memory.of(p.config.Path); isSilent(err) || err != nil && isKnown {
			p.report(err)
			continue
		}
		if err != nil {
			return fmt.Errorf("pool %q: %w", p.name, err)
		}
		there[p] = now
	}
	for i, p := range s.pools {
		for _, other := range s.pools[:i] {
			a, okA := there[p]
			b, okB := there[other]
			if !okA || !okB {
				continue // see take
			}
			if _, err := ask(s.ctx, p, func() (struct{}, error) { return struct{}{}, apart(p, a, other, b) }); err != nil {
				return err
			}
		}
	}

	// Until here nothing was changed on the disk.
	for _, change := range []bool{false, true} {
		for _, p := range s.pools {
			now, ok := there[p]
			if !ok {
				continue
			}
			_, err := ask(s.ctx, p, func() (struct{}, error) {
				if err := p.lost(now); err != nil {
					return struct{}{}, p.ready()
				}
				if !change {
					return struct{}{}, p.hasSpace(now)
				}
				if err := p.open(); err != nil {
					return struct{}{}, fmt.Errorf("opening the pool %q: %w", p.name, err)
				}
				return struct{}{}, nil
			})
			if err != nil && !errors.Is(err, ErrPoolAway) {
				return err
			}
		}
	}
	return nil
}

// Close ends the loads and gives the pools free. A call that still runs returns with
// an error. Work in a pool that hangs cannot be ended: Close does not wait for it, and
// the error says so. No other store gets the pool until then.
func (s *Store) Close() error {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	s.stop(errClosed)

	var ends []<-chan error
	for _, p := range s.pools {
		ends = append(ends, p.shut())
	}
	limit, cancel := context.WithTimeout(context.Background(), 2*s.sys.answer)
	defer cancel()
	var errs []error
	for i, p := range s.pools {
		var err error
		select {
		case err = <-ends[i]:
		case <-limit.Done():
			select {
			case err = <-ends[i]:
			default:
				err = fmt.Errorf("the pool %q has calls that do not return. "+
					"It stays locked until they do, or until the agent ends", p.name)
			}
		}
		errs = append(errs, err)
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
	var all []PoolSpace
	for _, p := range s.pools {
		answer := PoolSpace{Name: p.name}
		var space fileSystem
		err := s.turn(s.ctx, p, func() error { return nil }, func() {
			if p.files != nil {
				space = p.files.space
			}
		})
		if err == nil {
			s.mu.Lock()
			err = s.away(p)
			s.mu.Unlock()
		}
		if err != nil {
			answer.Problem = err.Error()
		} else {
			answer.TotalBytes, answer.FreeBytes = space.total, space.free
		}
		all = append(all, answer)
	}
	return all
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

// lasting marks an error that is the same at the next try. The task does not begin
// again then. All others have no mark, as those of a network or of a full pool.
func lasting(err error) error { return structs.NewRecoverableError(err, false) }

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

// tmpName returns a name in tmp/ that was not in use since the pool was opened.
func (s *Store) tmpName(p *pool, kind string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.names++
	return filepath.Join(p.dir(tmpDir), fmt.Sprintf("%s-%d", kind, s.names))
}

// removeTmp takes away what a call wrote into tmp/, however long that takes. What
// stays is taken by the next Open.
func (s *Store) removeTmp(p *pool, path string) {
	p.settle() // it can still be made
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
