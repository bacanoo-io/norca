// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package allocdir

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/bacanoo-io/norca/norca/helper/taskfs"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	hclog "github.com/hashicorp/go-hclog"
)

// TaskDir contains all of the paths relevant to a task. All paths are on the
// host system so drivers should mount/link into task containers as necessary.
type TaskDir struct {
	// AllocDir is the path to the alloc directory on the host
	AllocDir string

	// Dir is the path to Task directory on the host
	Dir string

	// SharedAllocDir is the path to shared alloc directory on the host
	// <alloc_dir>/alloc/
	SharedAllocDir string

	// SharedTaskDir is the path to the shared alloc directory linked into
	// the task directory on the host.
	// <task_dir>/alloc/
	SharedTaskDir string

	// LocalDir is the path to the task's local directory on the host
	// <task_dir>/local/
	LocalDir string

	// LogDir is the path to the task's log directory on the host
	// <alloc_dir>/alloc/logs/
	LogDir string

	// SecretsDir is the path to secrets/ directory on the host
	// <task_dir>/secrets/
	SecretsDir string

	// PrivateDir is the path to private/ directory on the host
	// <task_dir>/private/
	PrivateDir string

	// skip embedding these paths in chroots. Used for avoiding embedding
	// client.alloc_dir recursively.
	skip map[string]struct{}

	logger hclog.Logger

	// name of the task
	name string
}

// newTaskDir creates a TaskDir struct with paths set. Call Build() to
// create paths on disk.
//
// Call AllocDir.NewTaskDir to create new TaskDirs
func newTaskDir(logger hclog.Logger, clientAllocDir, allocDir, taskName string) *TaskDir {
	taskDir := filepath.Join(allocDir, taskName)

	logger = logger.Named("task_dir").With("task", taskName)

	// skip embedding client.alloc_dir in chroots
	skip := map[string]struct{}{clientAllocDir: {}}

	return &TaskDir{
		AllocDir:       allocDir,
		Dir:            taskDir,
		SharedAllocDir: filepath.Join(allocDir, SharedAllocName),
		LogDir:         filepath.Join(allocDir, SharedAllocName, LogDirName),
		SharedTaskDir:  filepath.Join(taskDir, SharedAllocName),
		LocalDir:       filepath.Join(taskDir, TaskLocal),
		SecretsDir:     filepath.Join(taskDir, TaskSecrets),
		PrivateDir:     filepath.Join(taskDir, TaskPrivate),
		skip:           skip,
		logger:         logger,
		name:           taskName,
	}
}

// Build default directories and permissions in a task directory. chrootCreated
// allows skipping chroot creation if the caller knows it has already been
// done. client.alloc_dir will be skipped.
func (t *TaskDir) Build(createChroot bool, chroot map[string]string) error {
	if err := structs.CheckTaskDirName(t.name); err != nil {
		return err
	}

	if err := os.MkdirAll(t.AllocDir, 0755); err != nil {
		return err
	}

	// Make the task directory have non-root permissions.
	if err := t.makeDir(t.Dir, os.ModePerm); err != nil {
		return err
	}

	// Create a local directory that each task can use.
	if err := t.makeDir(t.LocalDir, os.ModePerm); err != nil {
		return err
	}

	// Create the directories that should be in every task.
	for dir, perms := range TaskDirs {
		if err := t.makeDir(filepath.Join(t.Dir, dir), perms); err != nil {
			return err
		}
	}

	// Only link alloc dir into task dir for chroot fs isolation.
	// Image based isolation will bind the shared alloc dir in the driver.
	// If there's no isolation the task will use the host path to the
	// shared alloc dir.
	if createChroot {
		if err := t.linkSharedDir(); err != nil {
			return err
		}
	}

	// Create the secret directory
	if err := createSecretDir(t.SecretsDir); err != nil {
		return err
	}

	if err := t.makeDir(t.SecretsDir, os.ModePerm); err != nil {
		return err
	}

	// Create the private directory
	if err := createSecretDir(t.PrivateDir); err != nil {
		return err
	}

	if err := t.makeDir(t.PrivateDir, os.ModePerm); err != nil {
		return err
	}

	// Build chroot if chroot filesystem isolation is going to be used
	if createChroot {
		if err := t.buildChroot(chroot); err != nil {
			return err
		}
	}

	return nil
}

// makeDir makes the directory path if it is missing, and gives it the permissions
// of dropDirPermissions. The directory of the task may hold what a task has put
// there, as with a data directory moved from an earlier allocation: a link there is
// not followed (Norca).
func (t *TaskDir) makeDir(path string, perm os.FileMode) error {
	return makeDir(t.AllocDir, path, perm)
}

func makeDir(allocDir, path string, perm os.FileMode) error {
	dir, err := taskfs.MkdirAll(allocDir, path, perm)
	if err != nil {
		return err
	}
	defer dir.Close()
	return dropDirPermissions(dir, perm)
}

// linkSharedDir links the shared directory of the allocation into the directory of
// the task, if it isn't yet.
func (t *TaskDir) linkSharedDir() error {
	linked, err := t.sharedDirLinked()
	if err == nil && !linked {
		err = linkDir(t.SharedAllocDir, t.SharedTaskDir)
	}
	if err != nil {
		return fmt.Errorf("Failed to mount shared directory for task: %w", err)
	}
	return nil
}

// sharedDirLinked returns whether the shared directory in the directory of the task is the
// one of the allocation. What is in it says nothing: the tasks write there.
func (t *TaskDir) sharedDirLinked() (bool, error) {
	var infos [2]os.FileInfo
	for i, path := range []string{t.SharedAllocDir, t.SharedTaskDir} {
		dir, err := taskfs.OpenDir(t.AllocDir, path)
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		infos[i], err = dir.Stat()
		_ = dir.Close()
		if err != nil {
			return false, err
		}
	}
	return os.SameFile(infos[0], infos[1]), nil
}

// Remount mounts again what Build mounted in the task directory and is gone,
// as after a restart of the host: the link of the shared alloc directory
// for chroot isolation, and the tmpfs of the secrets and private
// directories. It reports whether the secrets or private directory was
// mounted anew: what was written to it before is lost.
func (t *TaskDir) Remount(createChroot bool) (secretsLost bool, err error) {
	if createChroot {
		if err := t.linkSharedDir(); err != nil {
			return false, err
		}
	}

	return mountLostSecretDirs(t.SecretsDir, t.PrivateDir)
}

// mountLostSecretDirs mounts a new tmpfs on each of dirs, secrets or private
// directories, whose tmpfs is gone, with the permissions Build gives it. It
// reports whether any was gone; a directory still mounted is left as it is,
// with what it holds.
func mountLostSecretDirs(dirs ...string) (lost bool, err error) {
	for _, dir := range dirs {
		if secretDirMounted(dir) {
			continue
		}
		lost = true
		if err := createSecretDir(dir); err != nil {
			return true, err
		}
		if err := makeDir(taskfs.AllocDirOf(dir), dir, os.ModePerm); err != nil {
			return true, err
		}
	}
	return lost, nil
}

// buildChroot takes a mapping of absolute directory or file paths on the host
// to their intended, relative location within the task directory. This
// attempts hardlink and then defaults to copying. If the path exists on the
// host and can't be embedded an error is returned.
func (t *TaskDir) buildChroot(entries map[string]string) error {
	return t.embedDirs(entries)
}

func (t *TaskDir) embedDirs(entries map[string]string) error {
	subdirs := make(map[string]string)
	for source, dest := range entries {
		if _, ok := t.skip[source]; ok {
			// source in skip list
			continue
		}

		// Check to see if directory exists on host.
		s, err := os.Stat(source)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return fmt.Errorf("Couldn't read %v for the chroot: %w", source, err)
		}

		// Embedding a single file
		if !s.IsDir() {
			if err := createDir(t.Dir, filepath.Dir(dest)); err != nil {
				return fmt.Errorf("Couldn't create destination directory %v: %v", dest, err)
			}

			// Copy the file.
			taskEntry := filepath.Join(t.Dir, dest)
			uid, gid := getOwner(s)
			if err := linkOrCopy(source, taskEntry, uid, gid, s.Mode().Perm()); err != nil {
				return err
			}

			continue
		}

		// Create destination directory.
		destDir := filepath.Join(t.Dir, dest)

		if err := createDir(t.Dir, dest); err != nil {
			return fmt.Errorf("Couldn't create destination directory %v: %v", destDir, err)
		}

		// Enumerate the files in source.
		dirEntries, err := os.ReadDir(source)
		if err != nil {
			return fmt.Errorf("Couldn't read directory %v: %v", source, err)
		}

		for _, fileEntry := range dirEntries {
			entry, err := fileEntry.Info()
			if err != nil {
				return fmt.Errorf("Couldn't read the file information %v: %v", entry, err)
			}
			hostEntry := filepath.Join(source, entry.Name())
			taskEntry := filepath.Join(destDir, filepath.Base(hostEntry))
			if entry.IsDir() {
				subdirs[hostEntry] = filepath.Join(dest, filepath.Base(hostEntry))
				continue
			}

			// Check if entry exists. This can happen if restarting a failed
			// task.
			if _, err := os.Lstat(taskEntry); err == nil {
				continue
			}

			if !entry.Mode().IsRegular() {
				// If it is a symlink we can create it, otherwise we skip it.
				if entry.Mode()&os.ModeSymlink == 0 {
					continue
				}

				link, err := os.Readlink(hostEntry)
				if err != nil {
					return fmt.Errorf("Couldn't resolve symlink for %v: %v", source, err)
				}

				if err := os.Symlink(link, taskEntry); err != nil {
					// Symlinking twice
					if err.(*os.LinkError).Err.Error() != "file exists" {
						return fmt.Errorf("Couldn't create symlink: %v", err)
					}
				}
				continue
			}

			uid, gid := getOwner(entry)
			if err := linkOrCopy(hostEntry, taskEntry, uid, gid, entry.Mode().Perm()); err != nil {
				return err
			}
		}
	}

	// Recurse on self to copy subdirectories.
	if len(subdirs) != 0 {
		return t.embedDirs(subdirs)
	}

	return nil
}
