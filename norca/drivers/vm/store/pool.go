// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package store

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/dustin/go-humanize"
	"github.com/hashicorp/go-hclog"

	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/lib/file"
)

const (
	imagesDir = "images"
	vmsDir    = "vms"
	tmpDir    = "tmp"

	// markerName is the file that makes a directory a pool. The agent that uses the
	// pool has a lock on it.
	markerName = "norca-pool"
	markerText = "This directory has the disks of VMs of Norca. Its directory tmp is emptied at each start of the agent.\n"
	markerID   = "ID: "

	// foreignSuffix is for the name of an empty file beside an image, see takeImages.
	foreignSuffix = ".foreign"

	// foreignMode is a right that says the same if that file cannot be made, for example
	// in a full pool. Nobody uses it: an image is no program.
	foreignMode fs.FileMode = 0o010
)

// passMode is for directories that the user of the VMs has to pass. It cannot list
// them.
const passMode fs.FileMode = 0o711

// pool is a directory for disks.
type pool struct {
	name       string
	config     PoolConfig
	reserved   reserve
	overcommit float64
	imageGroup int // see Open

	sys    *system
	log    hclog.Logger
	memory *memory
	others []*pool

	mu      sync.Mutex // never held while somebody looks at a file
	job     *job       // the one that runs, or nil
	running int        // jobs, and work in the background
	idle    *sync.Cond // running is 0
	closed  bool
	opened  *opened // nil until the pool was there once
	problem string  // that the log has, empty if there is none

	// What the last turn found, see turn. These need Store.mu.
	files  *poolFiles // nil if the pool was not there yet
	unread error      // the last turn found no pool, or could not read it
}

// opened is a pool that this agent has.
type opened struct {
	found
	lock    *os.File
	foreign map[string]bool // digests, see takeImages. Only for who has the turn
}

// found is the directory of a pool as it is now.
type found struct {
	path  string // without links
	info  os.FileInfo
	mount bool // it is a mount of its own
}

// fileSystem is the space where a pool is. Two pools with the same id share it.
type fileSystem struct {
	id          uint64
	total, free int64 // bytes, for a user without special rights
}

// reserve is a part of a file system, or a size.
type reserve struct {
	percent float64
	bytes   int64
}

func (r reserve) of(total int64) int64 {
	return r.bytes + int64(math.Ceil(float64(total)*r.percent/100))
}

func parseReserve(text string) (reserve, error) {
	number, isPart := strings.CutSuffix(text, "%")
	if !isPart {
		bytes, err := parseSize(text)
		return reserve{bytes: bytes}, err
	}
	percent, err := strconv.ParseFloat(number, 64)
	if err != nil || !(percent >= 0 && percent < 100) {
		return reserve{}, errors.New("not a part below 100%")
	}
	return reserve{percent: percent}, nil
}

func parseSize(text string) (int64, error) {
	bytes, err := humanize.ParseBytes(text)
	if err != nil {
		return 0, err
	}
	if bytes > math.MaxInt64 {
		return 0, errors.New("the size is too large")
	}
	return int64(bytes), nil
}

// readPools checks the configuration. It does not look at the disk.
func readPools(configs []PoolConfig) ([]*pool, error) {
	if len(configs) == 0 {
		return nil, errors.New("no pool for the disks of VMs is configured")
	}
	var pools []*pool
	for _, c := range configs {
		p, err := readPool(c)
		if err != nil {
			return nil, fmt.Errorf("pool %q: %w", c.Name, err)
		}
		for _, other := range pools {
			if other.name == p.name {
				return nil, fmt.Errorf("two pools have the name %q", p.name)
			}
		}
		pools = append(pools, p)
	}
	for _, p := range pools {
		for _, other := range pools {
			if other != p {
				p.others = append(p.others, other)
			}
		}
	}
	return pools, nil
}

func readPool(c PoolConfig) (*pool, error) {
	if c.Name == "" {
		return nil, errors.New("a pool needs a name")
	}
	reserved, err := parseReserve(c.Reserved)
	if err != nil {
		return nil, fmt.Errorf(`reserved %q has to be a part below 100%%, as "10%%", or a size, as "20GiB"`, c.Reserved)
	}
	if !(c.Overcommit > 0) || math.IsInf(c.Overcommit, 0) {
		return nil, fmt.Errorf("overcommit %v has to be a number above 0", c.Overcommit)
	}
	if !filepath.IsAbs(c.Path) {
		return nil, fmt.Errorf("%q is not a full path", c.Path)
	}
	p := &pool{name: c.Name, config: c, reserved: reserved, overcommit: c.Overcommit}
	p.idle = sync.NewCond(&p.mu)
	return p, nil
}

// find looks at the directory of the pool. It is opened for that: on Windows, os.Stat
// would look at the identity of the directory only later, and on Linux it can be a
// mount that comes when somebody opens it.
func (p *pool) find() (found, error) {
	path, err := filepath.EvalSymlinks(p.config.Path)
	if errors.Is(err, fs.ErrNotExist) {
		// Making it would hide a mount that is missing, and fill the disk of the system.
		return found{}, fmt.Errorf("the directory %s does not exist. Is its file system mounted?", p.config.Path)
	}
	if err != nil {
		return found{}, err
	}
	dir, err := os.Open(path)
	if err != nil {
		return found{}, err
	}
	defer dir.Close()
	info, err := dir.Stat()
	if err != nil {
		return found{}, err
	}
	if !info.IsDir() {
		return found{}, fmt.Errorf("%s is not a directory", path)
	}
	mount, err := p.sys.mounted(dir)
	return found{path, info, mount}, err
}

// apart refuses two pools that would count and clean the same files.
func apart(p *pool, a found, other *pool, b found) error {
	switch {
	case os.SameFile(a.info, b.info):
		return fmt.Errorf("the pools %q and %q are the same directory", p.name, other.name)
	case inside(a, b):
		return fmt.Errorf("the pool %q is inside of the pool %q", p.name, other.name)
	case inside(b, a):
		return fmt.Errorf("the pool %q is inside of the pool %q", other.name, p.name)
	}
	return nil
}

// inside compares the directories and not their names, because one directory can
// have several.
func inside(in, outer found) bool {
	for dir := in.path; ; {
		parent := filepath.Dir(dir)
		if parent == dir {
			return false
		}
		if info, err := os.Stat(parent); err == nil && os.SameFile(info, outer.info) {
			return true
		}
		dir = parent
	}
}

// ready says if the pool can be used. It is the first step of each turn. The
// directory has to be the one that was opened: if a file system is gone, the
// directory below its mount is there, and it is on the disk of the system. A pool
// that was away and is there again is opened here.
func (p *pool) ready() error {
	err := p.open()
	if err != nil {
		err = &awayError{text: fmt.Sprintf("the pool %q is gone: %v", p.name, err)}
	}
	p.report(err)
	return err
}

// report writes each change into the log once.
func (p *pool) report(err error) {
	problem := ""
	if err != nil {
		problem = err.Error()
	}
	p.mu.Lock()
	before := p.problem
	p.problem = problem
	p.mu.Unlock()
	switch {
	case problem == before:
	case problem == "":
		p.log.Info("the pool can be used again", "pool", p.name, "path", p.config.Path)
	default:
		p.log.Warn("a pool cannot be used", "pool", p.name, "path", p.config.Path, "error", problem)
	}
}

func (p *pool) current() *opened {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.opened
}

func (p *pool) open() error {
	now, err := p.find()
	if err != nil {
		return err
	}
	before := p.current()
	if before != nil {
		if before.path == now.path && os.SameFile(before.info, now.info) {
			return nil
		}
		// While the agent runs, only a file system comes and goes.
		if known, _ := p.memory.of(p.config.Path); !now.mount && !known.Mount {
			return fmt.Errorf("another directory is at %s now", p.config.Path)
		}
	}
	return p.take(now, before)
}

// take makes the directory a pool of this agent, and empties tmp.
func (p *pool) take(now found, before *opened) (err error) {
	for _, other := range p.others {
		if o := other.current(); o != nil {
			if err := apart(p, now, other, o.found); err != nil {
				return err
			}
		}
	}
	if err := p.lost(now); err != nil {
		return err
	}
	if err := p.hasSpace(now); err != nil {
		return err
	}
	if before != nil {
		// The former file system can be unmounted now, or it is this one in a new mount.
		p.mu.Lock()
		p.opened = nil
		p.mu.Unlock()
		if err := before.lock.Close(); err != nil {
			p.log.Warn("cannot close the former directory of a pool", "pool", p.name, "error", err)
		}
	}
	lock, err := p.takeMarker(now)
	if err != nil {
		return p.ifFull(err)
	}
	o := &opened{found: now, lock: lock, foreign: map[string]bool{}}
	for _, name := range []string{imagesDir, vmsDir, tmpDir} {
		if err == nil {
			err = makeDir(filepath.Join(now.path, name))
		}
	}
	if err == nil {
		err = emptyDir(filepath.Join(now.path, tmpDir))
	}
	if err == nil {
		err = p.takeImages(o)
	}
	if err != nil {
		return errors.Join(p.ifFull(err), lock.Close())
	}

	p.mu.Lock()
	p.opened = o
	p.mu.Unlock()
	return nil
}

func (p *pool) hasSpace(now found) error {
	space, err := p.sys.space(now.path)
	if err != nil {
		return fmt.Errorf("the space of the pool %q: %w", p.name, err)
	}
	if p.reserved.of(space.total) >= space.total {
		return fmt.Errorf("the pool %q has %s, and all of it is reserved", p.name, human(space.total))
	}
	return nil
}

// lost says if the file system of the pool is not mounted. What is found then is on
// the disk of the system, and nothing is written there.
func (p *pool) lost(now found) error {
	known, _ := p.memory.of(p.config.Path)
	if now.mount || !known.Mount {
		return nil
	}
	// Only an operator makes an empty marker. Another one is no proof: the directory
	// below a mount can be an older pool, or even a copy of this one.
	path := filepath.Join(now.path, markerName)
	info, err := os.Lstat(path)
	if err == nil && info.Size() == 0 {
		return nil
	}
	return fmt.Errorf("the file system of %s is not mounted, and it was before. Mount it, and the pool is there again. "+
		"If the pool has to be in the directory itself from now on, stop the agent, make an empty file %s, "+
		"in place of one that is there, and start the agent",
		p.config.Path, path)
}

// takeMarker locks the marker of a pool, and makes one in a new pool.
func (p *pool) takeMarker(now found) (_ *os.File, err error) {
	path := filepath.Join(now.path, markerName)
	known, isKnown := p.memory.of(p.config.Path)
	if _, err := os.Lstat(path); errors.Is(err, fs.ErrNotExist) {
		if err := checkUnused(now.path); err != nil {
			return nil, err
		}
	}
	marker, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, marker.Close())
		}
	}()
	switch err := lockFile(marker); {
	case errors.Is(err, errLocked):
		return nil, fmt.Errorf("another agent uses the pool %q", p.name)
	case err != nil:
		return nil, fmt.Errorf("locking %s: %w", path, err)
	}
	id, err := markerIDOf(marker)
	if err != nil {
		return nil, err
	}
	if id == "" {
		id = uuid.Generate()
		if _, err := marker.WriteAt([]byte(markerText+markerID+id+"\n"), 0); err != nil {
			return nil, err
		}
		if err := errors.Join(marker.Sync(), file.SyncDir(now.path)); err != nil {
			return nil, err
		}
	}

	warn := func(text string) { p.log.Warn(text, "pool", p.name, "path", p.config.Path) }
	switch {
	case isKnown && now.mount && id != known.ID:
		warn("another file system is mounted at the pool, and it is a new pool now")
	case isKnown && !now.mount && id != known.ID:
		warn("the pool was here before, and its files are gone. It begins new. If a file system belongs there, it is not mounted")
	case !isKnown && !now.mount:
		warn("a new pool begins in a directory that is no mount of its own. If a file system belongs there, it is not mounted")
	}
	// Before anything else is written there.
	return marker, p.memory.set(p.config.Path, knownPool{ID: id, Mount: now.mount})
}

// markerIDOf reads the ID of a pool. It is empty if an operator made the marker.
func markerIDOf(marker *os.File) (string, error) {
	text, err := io.ReadAll(io.NewSectionReader(marker, 0, 4096))
	if err != nil {
		return "", err
	}
	for line := range strings.Lines(string(text)) {
		if id, found := strings.CutPrefix(strings.TrimSpace(line), markerID); found {
			return id, nil
		}
	}
	return "", nil
}

// checkUnused refuses a directory where somebody else has the names of a pool. With
// "/" as a pool, tmp would be that of the system, and it is emptied.
func checkUnused(dir string) error {
	for _, name := range []string{imagesDir, vmsDir, tmpDir} {
		_, err := os.Lstat(filepath.Join(dir, name))
		if err == nil {
			return fmt.Errorf("%s is no pool of Norca, but it has a directory %q. Take another directory. "+
				"If it is a pool, make an empty file %q in it", dir, name, markerName)
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}

// makeDir makes a directory of a pool, or takes the one that is there. It does not
// take a link, because the files of others can be behind it.
func makeDir(path string) error {
	if err := os.Mkdir(path, passMode); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("%s is not a directory", path)
	}
	return os.Chmod(path, passMode) // Mkdir follows the umask of the agent
}

func emptyDir(path string) error {
	entries, err := os.ReadDir(path)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if err := os.RemoveAll(filepath.Join(path, e.Name())); err != nil {
			return err
		}
	}
	return nil
}

// takeImages gives the images their owner and their rights back. The group can be
// another one since the last start, and somebody can have given an image away.
//
// An image that belonged to another user can have another content. It is not in the
// cache any more: only a disk that was made from it keeps it, until a new load replaces
// it. An empty file beside it says so to the next start, when the owner is right again.
func (p *pool) takeImages(o *opened) error {
	dir := filepath.Join(o.path, imagesDir)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if digest, found := strings.CutSuffix(e.Name(), foreignSuffix); found && validSum.MatchString(digest) {
			o.foreign[digest] = true
		}
	}
	isThere := map[string]bool{}
	for _, e := range entries {
		digest, kind, _ := strings.Cut(e.Name(), ".")
		if !validSum.MatchString(digest) || "."+kind == foreignSuffix || !e.Type().IsRegular() {
			continue
		}
		p.alive()
		info, err := e.Info()
		if err != nil {
			return err
		}
		isThere[digest] = true
		user := p.sys.owner(info)
		if user != os.Geteuid() {
			p.log.Warn("an image belonged to another user, who could change it. No new disk is made from it",
				"pool", p.name, "digest", digestPrefix+digest, "uid", user)
		}
		var mark fs.FileMode
		if isForeign := user != os.Geteuid() || info.Mode()&foreignMode != 0; isForeign && !o.foreign[digest] {
			o.foreign[digest] = true
			if err := errors.Join(writeSynced(filepath.Join(dir, digest+foreignSuffix), nil), file.SyncDir(dir)); err != nil {
				p.log.Warn("cannot write the mark of an image of another user", "pool", p.name, "digest", digestPrefix+digest, "error", err)
				mark = foreignMode
			}
		}
		if err := p.giveToGroup(filepath.Join(dir, e.Name()), mark); err != nil {
			return err
		}
	}
	for digest := range o.foreign {
		if isThere[digest] {
			continue
		}
		if err := os.Remove(filepath.Join(dir, digest+foreignSuffix)); err != nil {
			return err
		}
	}
	return nil
}

// trust ends the mark of an image: another file is in its place, or none.
func (p *pool) trust(digest string) error {
	o := p.current()
	if !o.foreign[digest] {
		return nil
	}
	err := os.Remove(filepath.Join(o.path, imagesDir, digest+foreignSuffix))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	delete(o.foreign, digest)
	return nil
}

// giveToGroup lets the user of the VMs read an image, and nothing more. It belongs to
// the agent. The image is on the disk with its rights then, and with more, see takeImages.
func (p *pool) giveToGroup(path string, more fs.FileMode) error {
	image, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	mode := fs.FileMode(0o600)
	if p.imageGroup >= 0 {
		mode = 0o640
	}
	// The group first, or another one could read it for a moment.
	if user := os.Geteuid(); user >= 0 { // not on Windows
		err = image.Chown(user, p.imageGroup)
	}
	if err == nil {
		err = image.Chmod(mode | more)
	}
	if err == nil {
		err = image.Sync()
	}
	return errors.Join(err, image.Close())
}

// dir is a directory of a pool that was opened.
func (p *pool) dir(name string) string {
	if o := p.current(); o != nil {
		return filepath.Join(o.path, name)
	}
	return filepath.Join(p.config.Path, name)
}
