// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package getter

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/bacanoo-io/norca/norca/helper/taskfs"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
)

const (
	// stagingPrefix starts the name of a staging directory. The random end keeps the
	// artifacts apart that are downloaded at the same time.
	stagingPrefix = ".norca-artifact-"

	// stagedName is the name of the artifact in its staging directory: go-getter wants
	// a path that does not exist yet.
	stagedName = "new"
)

// download gets the artifact into a new directory, the staging directory, and moves it
// to its destination when it is complete.
//
// go-getter would leave in the destination what a failed download has written, which can
// spoil the next one, and it puts a git repository into a directory that exists only
// when it gets the name of a branch.
//
// The client moves the files, not the download process: before Linux 5.19 landlock
// allows no rename from one directory to another. The move follows no link out of the
// directory of the task, or out of the shared one.
func (s *Sandbox) download(params *parameters) error {
	failed := func(err error) error {
		return &Error{URL: params.Source, Err: err, Recoverable: true}
	}

	area, err := areaOf(params.AllocDir, params.Destination)
	if err != nil {
		return failed(err)
	}

	name := stagingPrefix + uuid.Short()
	s.staging.Store(name, nil)
	defer s.staging.Delete(name)

	parent, err := s.stagingParent(area, params.Destination, name)
	if err != nil {
		return failed(fmt.Errorf("failed to prepare the destination of the artifact: %w", err))
	}
	defer parent.Close()
	dir, err := parent.Mkdir(name, 0o700)
	if err != nil {
		return failed(fmt.Errorf("failed to prepare the destination of the artifact: %w", err))
	}
	_ = dir.Close()
	defer s.removeStaging(parent, name)

	staged := *params
	staged.Present = params.Destination
	staged.Destination = filepath.Join(parent.Path(name), stagedName)
	if err := s.runCmd(&staged); err != nil {
		return err
	}

	if _, err := os.Lstat(staged.Destination); errors.Is(err, os.ErrNotExist) {
		return nil // the destination has the file already
	}
	if err := taskfs.MoveInside(area, staged.Destination, params.Destination); err != nil {
		return failed(fmt.Errorf("failed to move the artifact to its destination: %w", err))
	}
	return nil
}

// areaOf returns the directory of the task when the destination is in it, or else the
// shared one.
func areaOf(allocDir, destination string) (string, error) {
	rel, err := filepath.Rel(allocDir, destination)
	if err != nil {
		return "", err
	}
	if rel == "." || !filepath.IsLocal(rel) {
		return "", fmt.Errorf("artifact destination %s is in no directory of the task", destination)
	}
	name, _, _ := strings.Cut(rel, string(filepath.Separator))
	return filepath.Join(allocDir, name), nil
}

// stagingParent opens the directory for the staging directory: the one that the
// destination is in, or the destination itself when it is a directory that files cannot
// be renamed to from there. That is so for a mount, as the secrets directory is one,
// whose files must not be on the disk either. What a client that was killed has left in
// both is removed.
func (s *Sandbox) stagingParent(area, destination, name string) (*taskfs.Dir, error) {
	open := func(path string) (*taskfs.Dir, error) {
		dir, err := taskfs.MkdirAllInside(area, path, 0o755)
		if err == nil {
			s.removeLeftovers(dir)
		}
		return dir, err
	}

	if destination == area {
		return open(destination)
	}
	beside, err := open(filepath.Dir(destination))
	if err != nil {
		return nil, err
	}
	if fi, err := os.Stat(destination); err != nil || !fi.IsDir() {
		return beside, nil
	}
	inside, err := open(destination)
	if err != nil {
		_ = beside.Close()
		return nil, err
	}
	if canRename(area, beside, inside, name) {
		_ = inside.Close()
		return beside, nil
	}
	_ = beside.Close()
	return inside, nil
}

// canRename tries whether an entry can be renamed from one directory to the other. The
// numbers of the file systems do not tell: a bind mount has that of its source.
func canRename(area string, from, to *taskfs.Dir, name string) bool {
	dir, err := from.Mkdir(name, 0o700)
	if err != nil {
		return false
	}
	_ = dir.Close()
	moveErr := taskfs.MoveInside(area, from.Path(name), to.Path(name))
	_, statErr := from.Lstat(name)
	renamed := errors.Is(statErr, os.ErrNotExist) // and not copied
	return errors.Join(moveErr, from.RemoveAll(name), to.RemoveAll(name)) == nil && renamed
}

// removeLeftovers removes the staging directories in dir that belong to no running
// download.
func (s *Sandbox) removeLeftovers(dir *taskfs.Dir) {
	entries, err := dir.ReadDir()
	if err != nil {
		s.logger.Warn("failed to look for the remains of artifact downloads", "path", dir.Path(""), "error", err)
	}
	for _, entry := range entries {
		if _, running := s.staging.Load(entry.Name()); !running && strings.HasPrefix(entry.Name(), stagingPrefix) {
			s.removeStaging(dir, entry.Name())
		}
	}
}

func (s *Sandbox) removeStaging(parent *taskfs.Dir, name string) {
	if err := parent.RemoveAll(name); err != nil {
		s.logger.Warn("failed to remove the directory of an artifact download", "path", parent.Path(name), "error", err)
	}
}
