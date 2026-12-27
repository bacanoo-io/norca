// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package allocdir

import (
	"context"
	"errors"
	iofs "io/fs"
	"os"
	"path/filepath"
	"time"
)

// filePollInterval is how often a watched file is looked at. Polling sees a change on every
// file system, also on those of the network.
const filePollInterval = 250 * time.Millisecond

// FileChanges tells the follower of a file what happened to it since it last read.
type FileChanges struct {
	Modified  <-chan struct{} // the file is longer
	Truncated <-chan struct{} // the file is shorter
	Deleted   <-chan struct{} // closed when the file is gone; the watch has ended then
}

// watchFile watches the file path of the allocation, of which offset bytes were read, until ctx
// ends. It looks at the file as the reads do (statReadable). The directories of the path belong
// to the task, so any error may come up at any time: the file that was followed can't be
// reached any more then, which is the same to the follower as a file that was removed.
func (d *AllocDir) watchFile(ctx context.Context, path string, offset int64) (*FileChanges, error) {
	p := filepath.Join(d.AllocDir, path)
	file, err := d.statReadable(path, p)
	if err != nil {
		return nil, err
	}

	modified, truncated := make(chan struct{}, 1), make(chan struct{}, 1)
	deleted := make(chan struct{})
	go func() {
		ticker := time.NewTicker(filePollInterval)
		defer ticker.Stop()
		size := offset
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
			now, err := d.statReadable(path, p)
			if err != nil || !os.SameFile(file, now) {
				close(deleted)
				return
			}
			switch {
			case now.Size() > size:
				notify(modified)
			case now.Size() < size:
				notify(truncated)
			}
			size = now.Size()
		}
	}()
	return &FileChanges{Modified: modified, Truncated: truncated, Deleted: deleted}, nil
}

// notify leaves one message for the reader, who then reads all that is there.
func notify(ch chan<- struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// waitForFile returns nil once the file path of the allocation exists, and an error when ctx ends
// or the file can't be looked at.
func (d *AllocDir) waitForFile(ctx context.Context, path string) error {
	p := filepath.Join(d.AllocDir, path)
	ticker := time.NewTicker(filePollInterval)
	defer ticker.Stop()
	for {
		if _, err := d.statReadable(path, p); !errors.Is(err, iofs.ErrNotExist) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}
