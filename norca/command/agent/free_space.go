// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package agent

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/dustin/go-humanize"
	"github.com/hashicorp/go-hclog"
	metrics "github.com/hashicorp/go-metrics"
	"github.com/shirou/gopsutil/v3/disk"
)

const (
	// minFreeSpace is the free space below which an agent does not start: its
	// databases make their files at the start, and one that ends in the middle
	// of it for want of space is harder to repair than one that did not begin.
	minFreeSpace = 256 << 20

	// lowFreeSpace is the free space below which a running agent warns.
	lowFreeSpace = 1 << 30

	freeSpaceInterval = 30 * time.Second

	// freeSpaceRepeat is how often the warning comes again while it stays true.
	freeSpaceRepeat = time.Hour
)

// freeSpace watches the space on the disks of the state directories.
type freeSpace struct {
	logger hclog.Logger
	dirs   map[string]string // by the part of the agent: "server", "client"
	warned map[string]time.Time
	// free returns the bytes that are free for the agent on the disk of a path.
	free func(path string) (uint64, error)
}

func newFreeSpace(logger hclog.Logger) *freeSpace {
	return &freeSpace{logger: logger, dirs: map[string]string{}, warned: map[string]time.Time{}, free: diskFree}
}

func diskFree(path string) (uint64, error) {
	usage, err := disk.Usage(path)
	if err != nil {
		return 0, err
	}
	return usage.Free, nil
}

// require adds the state directory of a part of the agent, which need not exist
// yet, and returns an error when its disk has too little space to start. A disk
// that can't be asked is no reason not to start.
func (f *freeSpace) require(part, dir string) error {
	if dir == "" {
		return nil
	}
	dir, err := existingParent(dir)
	if err != nil {
		f.logger.Debug("the free disk space is not watched", "part", part, "error", err)
		return nil
	}
	free, err := f.free(dir)
	if err != nil {
		f.logger.Debug("the free disk space is not watched", "part", part, "path", dir, "error", err)
		return nil
	}
	if free < minFreeSpace {
		return fmt.Errorf("only %s are free on the disk of %s, the state of the %s needs at least %s to start",
			humanize.IBytes(free), dir, part, humanize.IBytes(minFreeSpace))
	}
	f.dirs[part] = dir
	return nil
}

// existingParent returns dir, or the nearest directory above it that exists.
func existingParent(dir string) (string, error) {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	for {
		_, err := os.Stat(dir)
		if err == nil {
			return dir, nil
		}
		up := filepath.Dir(dir)
		if !errors.Is(err, fs.ErrNotExist) || up == dir {
			return "", err
		}
		dir = up
	}
}

// watch reports the free space until stop is closed.
func (f *freeSpace) watch(stop <-chan struct{}) {
	if len(f.dirs) == 0 {
		return
	}
	ticker := time.NewTicker(freeSpaceInterval)
	defer ticker.Stop()
	for {
		f.report(time.Now())
		select {
		case <-stop:
			return
		case <-ticker.C:
		}
	}
}

func (f *freeSpace) report(now time.Time) {
	for part, dir := range f.dirs {
		free, err := f.free(dir)
		if err != nil {
			continue
		}
		metrics.SetGaugeWithLabels([]string{"agent", "state_disk", "free_bytes"}, float32(free),
			[]metrics.Label{{Name: "part", Value: part}})
		last, warned := f.warned[part]
		switch {
		case free < lowFreeSpace && (!warned || now.Sub(last) >= freeSpaceRepeat):
			f.warned[part] = now
			f.logger.Warn("the disk of the agent state is almost full; without space the agent can't store its state",
				"part", part, "path", dir, "free", humanize.IBytes(free))
		case free >= lowFreeSpace && warned:
			delete(f.warned, part)
			f.logger.Info("the disk of the agent state has space again", "part", part, "path", dir, "free", humanize.IBytes(free))
		}
	}
}
