// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package store

import (
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/dustin/go-humanize"
)

const (
	imagesDir = "images"
	vmsDir    = "vms"
	tmpDir    = "tmp"

	// markerName is the file that makes a directory a pool. The agent that uses the
	// pool has a lock on it.
	markerName = "norca-pool"
	markerText = "This directory has the disks of VMs of Norca. Its directory tmp is emptied at each start of the agent.\n"
)

// passMode is for directories that the user of the VMs has to pass. It cannot list
// them.
const passMode fs.FileMode = 0o711

// pool is a directory for disks.
type pool struct {
	name       string
	path       string // without links
	reserved   reserve
	overcommit float64

	info os.FileInfo // of the directory when it was opened
	lock *os.File    // nil until the pool is taken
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

// readPools checks the configuration. It changes nothing on the disk.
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
			if err := apart(p, other); err != nil {
				return nil, err
			}
		}
		pools = append(pools, p)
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
	path, err := filepath.EvalSymlinks(c.Path)
	if errors.Is(err, fs.ErrNotExist) {
		// Making it would hide a mount that is missing, and fill the disk of the system.
		return nil, fmt.Errorf("the directory %s does not exist. Is its file system mounted?", c.Path)
	}
	if err != nil {
		return nil, err
	}
	info, err := dirInfo(path)
	if err != nil {
		return nil, err
	}
	return &pool{name: c.Name, path: path, reserved: reserved, overcommit: c.Overcommit, info: info}, nil
}

// apart refuses two pools that would count and clean the same files.
func apart(a, b *pool) error {
	switch {
	case a.name == b.name:
		return fmt.Errorf("two pools have the name %q", a.name)
	case os.SameFile(a.info, b.info):
		return fmt.Errorf("the pools %q and %q are the same directory", b.name, a.name)
	case inside(a, b):
		return fmt.Errorf("the pool %q is inside of the pool %q", a.name, b.name)
	case inside(b, a):
		return fmt.Errorf("the pool %q is inside of the pool %q", b.name, a.name)
	}
	return nil
}

// inside compares the directories and not their names, because one directory can
// have several.
func inside(p, outer *pool) bool {
	for dir := p.path; ; {
		parent := filepath.Dir(dir)
		if parent == dir {
			return false
		}
		if info, err := dirInfo(parent); err == nil && os.SameFile(info, outer.info) {
			return true
		}
		dir = parent
	}
}

// dirInfo describes a directory. It is opened for that: on Windows, os.Stat would
// look at the identity of the directory only later.
func dirInfo(path string) (os.FileInfo, error) {
	dir, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	info, err := dir.Stat()
	if err == nil && !info.IsDir() {
		err = fmt.Errorf("%s is not a directory", path)
	}
	return info, err
}

// check says if the directory is still that one which was opened. If the file
// system of a pool is gone, the directory below its mount is there, and it is on
// the disk of the system.
func (p *pool) check() error {
	info, err := dirInfo(p.path)
	if err == nil && !os.SameFile(info, p.info) {
		err = errors.New("another directory is there now")
	}
	if err != nil {
		return fmt.Errorf("the pool %q is gone, is the file system of %s mounted? %w", p.name, p.path, err)
	}
	return nil
}

// take makes the directory a pool of this agent, and empties tmp.
func (p *pool) take() error {
	err := p.takeLock()
	for _, name := range []string{imagesDir, vmsDir, tmpDir} {
		if err == nil {
			err = makeDir(p.dir(name))
		}
	}
	if err == nil {
		err = p.emptyTmp()
	}
	if err != nil {
		return fmt.Errorf("opening the pool %q: %w", p.name, p.ifFull(err))
	}
	return nil
}

func (p *pool) takeLock() error {
	path := p.dir(markerName)
	file, err := os.OpenFile(path, os.O_RDWR, 0)
	if errors.Is(err, fs.ErrNotExist) {
		if err = p.checkUnused(); err == nil {
			file, err = os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
		}
	}
	if err != nil {
		return err
	}
	switch err := lockFile(file); {
	case errors.Is(err, errLocked):
		return errors.Join(fmt.Errorf("another agent uses the pool %q", p.name), file.Close())
	case err != nil:
		return errors.Join(fmt.Errorf("locking %s: %w", path, err), file.Close())
	}
	p.lock = file
	_, err = file.WriteAt([]byte(markerText), 0)
	return err
}

// checkUnused refuses a directory where somebody else has the names of a pool. With
// "/" as a pool, tmp would be that of the system, and it is emptied.
func (p *pool) checkUnused() error {
	for _, name := range []string{imagesDir, vmsDir, tmpDir} {
		_, err := os.Lstat(p.dir(name))
		if err == nil {
			return fmt.Errorf("%s is no pool of Norca, but it has a directory %q. Take another directory. "+
				"If it is a pool, make an empty file %q in it", p.path, name, markerName)
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}

func (p *pool) giveFree() error {
	if p.lock == nil {
		return nil
	}
	err := p.lock.Close() // this ends the lock
	p.lock = nil
	return err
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

func (p *pool) emptyTmp() error {
	entries, err := os.ReadDir(p.dir(tmpDir))
	if err != nil {
		return err
	}
	for _, e := range entries {
		if err := os.RemoveAll(filepath.Join(p.dir(tmpDir), e.Name())); err != nil {
			return err
		}
	}
	return nil
}
