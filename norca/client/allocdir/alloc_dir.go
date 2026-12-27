// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package allocdir

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	iofs "io/fs"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	cstructs "github.com/bacanoo-io/norca/norca/client/structs"
	"github.com/bacanoo-io/norca/norca/helper/escapingfs"
	"github.com/bacanoo-io/norca/norca/helper/taskfs"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	hclog "github.com/hashicorp/go-hclog"
	multierror "github.com/hashicorp/go-multierror"
)

const (
	// idUnsupported is what the uid/gid will be set to on platforms (eg
	// Windows) that don't support integer ownership identifiers.
	idUnsupported = -1
)

var (
	// SnapshotErrorTime is the sentinel time that will be used on the
	// error file written by Snapshot when it encounters as error.
	SnapshotErrorTime = time.Date(2000, 0, 0, 0, 0, 0, 0, time.UTC)

	// The name of the directory that is shared across tasks in a task group.
	SharedAllocName = "alloc"

	// Name of the directory where logs of Tasks are written
	LogDirName = "logs"

	// SharedDataDir is one of the shared allocation directories. It is
	// included in snapshots.
	SharedDataDir = "data"

	// TmpDirName is the name of the temporary directory in each alloc and
	// task.
	TmpDirName = "tmp"

	// The set of directories that exist inside each shared alloc directory.
	SharedAllocDirs = []string{LogDirName, TmpDirName, SharedDataDir}

	// The name of the directory that exists inside each task directory
	// regardless of driver.
	TaskLocal = "local"

	// TaskSecrets is the name of the secret directory inside each task
	// directory
	TaskSecrets = "secrets"

	// TaskPrivate is the name of the private directory inside each task
	// directory
	TaskPrivate = "private"

	// TaskDirs is the set of directories created in each tasks directory.
	TaskDirs = map[string]os.FileMode{TmpDirName: os.ModeSticky | 0777}

	// AllocGRPCSocket is the path relative to the task dir root for the
	// unix socket connected to Consul's gRPC endpoint.
	AllocGRPCSocket = filepath.Join(SharedAllocName, TmpDirName, "consul_grpc.sock")

	// AllocHTTPSocket is the path relative to the task dir root for the unix
	// socket connected to Consul's HTTP endpoint.
	AllocHTTPSocket = filepath.Join(SharedAllocName, TmpDirName, "consul_http.sock")
)

// AllocDir allows creating, destroying, and accessing an allocation's
// directory. All methods are safe for concurrent use.
type AllocDir struct {
	// AllocDir is the directory used for storing any state
	// of this allocation. It will be purged on alloc destroy.
	AllocDir string

	// The shared directory is available to all tasks within the same task
	// group.
	SharedDir string

	// TaskDirs is a mapping of task names to their non-shared directory.
	TaskDirs map[string]*TaskDir

	// clientAllocDir is the client agent's root alloc directory. It must
	// be excluded from chroots and is configured via client.alloc_dir.
	clientAllocDir string

	// built is true if Build has successfully run
	built bool

	mu sync.RWMutex

	logger hclog.Logger
}

// AllocDirFS exposes file operations on the alloc dir
type AllocDirFS interface {
	List(path string) ([]*cstructs.AllocFileInfo, error)
	Stat(path string) (*cstructs.AllocFileInfo, error)
	ReadAt(path string, offset int64) (io.ReadCloser, error)
	Snapshot(w io.Writer) error
	BlockUntilExists(ctx context.Context, path string) (chan error, error)
	ChangeEvents(ctx context.Context, path string, curOffset int64) (*FileChanges, error)
}

// NewAllocDir initializes the AllocDir struct with allocDir as base path for
// the allocation directory.
func NewAllocDir(logger hclog.Logger, clientAllocDir, allocID string) *AllocDir {
	logger = logger.Named("alloc_dir")
	allocDir := filepath.Join(clientAllocDir, allocID)
	return &AllocDir{
		clientAllocDir: clientAllocDir,
		AllocDir:       allocDir,
		SharedDir:      filepath.Join(allocDir, SharedAllocName),
		TaskDirs:       make(map[string]*TaskDir),
		logger:         logger,
	}
}

// NewTaskDir creates a new TaskDir and adds it to the AllocDirs TaskDirs map.
func (d *AllocDir) NewTaskDir(name string) *TaskDir {
	d.mu.Lock()
	defer d.mu.Unlock()

	td := newTaskDir(d.logger, d.clientAllocDir, d.AllocDir, name)
	d.TaskDirs[name] = td
	return td
}

// Snapshot creates an archive of the files and directories in the data dir of
// the allocation and the task local directories. As for Move, a directory that is not
// there is left out, such as that of a task that never started.
//
// Since a valid tar may have been written even when an error occurs, a special
// file "NOMAD-${ALLOC_ID}-ERROR.log" will be appended to the tar with the
// error message as the contents.
func (d *AllocDir) Snapshot(w io.Writer) error {
	d.mu.RLock()
	defer d.mu.RUnlock()

	allocDataDir := filepath.Join(d.SharedDir, SharedDataDir)
	rootPaths := []string{allocDataDir}
	for _, taskdir := range d.TaskDirs {
		rootPaths = append(rootPaths, taskdir.LocalDir)
	}

	tw := tar.NewWriter(w)
	defer tw.Close()

	// Walk through all the top level directories and add the files and
	// directories in the archive
	for _, path := range rootPaths {
		if err := d.snapshotPath(tw, path); err != nil {
			allocID := filepath.Base(d.AllocDir)
			if writeErr := writeError(tw, allocID, err); writeErr != nil {
				// This could be bad; other side won't know
				// snapshotting failed. It could also just mean
				// the snapshotting side closed the connect
				// prematurely and won't try to use the tar
				// anyway.
				d.logger.Warn("snapshotting failed and unable to write error marker", "error", writeErr)
			}
			return fmt.Errorf("failed to snapshot %s: %w", path, err)
		}
	}

	return nil
}

// snapshotPath writes the directory path of the allocation, and what is below it,
// into the archive. The tasks may still write there: a link is archived as a link,
// and nothing that takes the place of a file or a directory in the meantime is
// followed (Norca).
func (d *AllocDir) snapshotPath(tw *tar.Writer, path string) error {
	// Without its own directory the allocation is gone, with all its data.
	if _, err := os.Stat(d.AllocDir); err != nil {
		return err
	}
	if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
		d.logger.Debug("a missing directory is not in the snapshot", "path", path)
		return nil
	}
	parent, err := taskfs.OpenDir(d.AllocDir, filepath.Dir(path))
	if err != nil {
		return err
	}
	defer parent.Close()
	// Include the path of the file name relative to the alloc dir
	// so that we can put the files in the right directories
	relPath, err := filepath.Rel(d.AllocDir, path)
	if err != nil {
		return err
	}
	return d.snapshotEntry(tw, parent, filepath.Base(path), relPath)
}

func (d *AllocDir) snapshotEntry(tw *tar.Writer, parent *taskfs.Dir, name, relPath string) error {
	fileInfo, err := parent.Lstat(name)
	if err != nil {
		return err
	}
	if mode := fileInfo.Mode(); !mode.IsRegular() && !mode.IsDir() && mode&os.ModeSymlink == 0 {
		// a socket, a fifo or a device has no content that could be moved
		d.logger.Info("a special file is not in the snapshot", "path", relPath, "mode", mode)
		return nil
	}
	link := ""
	if fileInfo.Mode()&os.ModeSymlink != 0 {
		target, err := parent.Readlink(name)
		if err != nil {
			return fmt.Errorf("error reading symlink: %v", err)
		}
		link = target
	}
	hdr, err := tar.FileInfoHeader(fileInfo, link)
	if err != nil {
		return fmt.Errorf("error creating file header: %v", err)
	}
	hdr.Name = relPath
	if err := tw.WriteHeader(hdr); err != nil {
		return err
	}

	switch {
	case fileInfo.Mode()&os.ModeSymlink != 0:
		// The header has the target
		return nil
	case fileInfo.IsDir():
		dir, err := parent.OpenDir(name)
		if err != nil {
			return err
		}
		defer dir.Close()
		entries, err := dir.ReadDir()
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if err := d.snapshotEntry(tw, dir, entry.Name(), filepath.Join(relPath, entry.Name())); err != nil {
				return err
			}
		}
		return nil
	}

	// Write the file into the archive
	file, err := parent.Open(name)
	if err != nil {
		return err
	}
	defer file.Close()

	_, err = io.Copy(tw, file)
	return err
}

// Move other alloc directory's shared path and local dir to this alloc dir.
func (d *AllocDir) Move(other *AllocDir, tasks []*structs.Task) error {
	d.mu.RLock()
	if !d.built {
		// Enforce the invariant that Build is called before Move
		d.mu.RUnlock()
		return fmt.Errorf("unable to move to %q - alloc dir is not built", d.AllocDir)
	}

	// Moving is slow and only reads immutable fields, so unlock during heavy IO
	d.mu.RUnlock()

	// Move the data directory. Lstat, not Stat: a symlink in place of the
	// directory is refused, so the new alloc dir never gets a data or local
	// dir that points somewhere else on this node.
	otherDataDir := filepath.Join(other.SharedDir, SharedDataDir)
	dataDir := filepath.Join(d.SharedDir, SharedDataDir)
	if fileInfo, err := os.Lstat(otherDataDir); fileInfo != nil && err == nil {
		if !fileInfo.IsDir() {
			return fmt.Errorf("error moving data dir: %q is not a directory", otherDataDir)
		}
		os.Remove(dataDir) // remove an empty data dir if it exists
		if err := moveDir(otherDataDir, dataDir); err != nil {
			return fmt.Errorf("error moving data dir: %v", err)
		}
	}

	// Move the task directories
	for _, task := range tasks {
		otherTaskDir := filepath.Join(other.AllocDir, task.Name)
		otherTaskLocal := filepath.Join(otherTaskDir, TaskLocal)

		fileInfo, err := os.Lstat(otherTaskLocal)
		if fileInfo != nil && err == nil {
			if !fileInfo.IsDir() {
				return fmt.Errorf("error moving task %q local dir: %q is not a directory", task.Name, otherTaskLocal)
			}
			// TaskDirs haven't been built yet, so create it
			newTaskDir := filepath.Join(d.AllocDir, task.Name)
			if err := os.MkdirAll(newTaskDir, 0777); err != nil {
				return fmt.Errorf("error creating task %q dir: %v", task.Name, err)
			}
			localDir := filepath.Join(newTaskDir, TaskLocal)
			os.Remove(localDir) // remove an empty local dir if it exists
			if err := moveDir(otherTaskLocal, localDir); err != nil {
				return fmt.Errorf("error moving task %q local dir: %v", task.Name, err)
			}
		}
	}

	return nil
}

// moveDir renames the directory from, and checks that it was one: the task that
// can write its parent may have replaced it since it was checked (Norca).
func moveDir(from, to string) error {
	if err := os.Rename(from, to); err != nil {
		return err
	}
	if fi, err := os.Lstat(to); err != nil {
		return err
	} else if !fi.IsDir() {
		_ = os.Remove(to)
		return fmt.Errorf("%q is not a directory", from)
	}
	return nil
}

// Destroy tears down previously build directory structure.
func (d *AllocDir) Destroy() error {
	// Unmount all mounted shared alloc dirs.
	var mErr multierror.Error
	if err := d.UnmountAll(); err != nil {
		mErr.Errors = append(mErr.Errors, err)
	}

	if err := os.RemoveAll(d.AllocDir); err != nil {
		mErr.Errors = append(mErr.Errors, fmt.Errorf("failed to remove alloc dir %q: %v", d.AllocDir, err))
	}

	// Unset built since the alloc dir has been destroyed.
	d.mu.Lock()
	d.built = false
	d.mu.Unlock()
	return mErr.ErrorOrNil()
}

// UnmountAll linked/mounted directories in task dirs.
func (d *AllocDir) UnmountAll() error {
	d.mu.RLock()
	defer d.mu.RUnlock()

	var mErr multierror.Error
	for _, dir := range d.TaskDirs {
		// Check if the directory has the shared alloc mounted.
		if pathExists(dir.SharedTaskDir) {
			if err := unlinkDir(dir.SharedTaskDir); err != nil {
				mErr.Errors = append(mErr.Errors,
					fmt.Errorf("failed to unmount shared alloc dir %q: %v", dir.SharedTaskDir, err))
			} else if err := os.RemoveAll(dir.SharedTaskDir); err != nil {
				mErr.Errors = append(mErr.Errors,
					fmt.Errorf("failed to delete shared alloc dir %q: %v", dir.SharedTaskDir, err))
			}
		}

		if pathExists(dir.SecretsDir) {
			if err := removeSecretDir(dir.SecretsDir); err != nil {
				mErr.Errors = append(mErr.Errors,
					fmt.Errorf("failed to remove the secret dir %q: %v", dir.SecretsDir, err))
			}
		}

		if pathExists(dir.PrivateDir) {
			if err := removeSecretDir(dir.PrivateDir); err != nil {
				mErr.Errors = append(mErr.Errors,
					fmt.Errorf("failed to remove the private dir %q: %v", dir.PrivateDir, err))
			}
		}

		// Unmount dev/ and proc/ have been mounted.
		if err := dir.unmountSpecialDirs(); err != nil {
			mErr.Errors = append(mErr.Errors, err)
		}
	}

	return mErr.ErrorOrNil()
}

// Build the directory tree for an allocation.
func (d *AllocDir) Build() error {
	// Make the alloc directory, owned by the nomad process.
	if err := os.MkdirAll(d.AllocDir, 0755); err != nil {
		return fmt.Errorf("Failed to make the alloc directory %v: %v", d.AllocDir, err)
	}

	// Make the shared directory and make it available to all user/groups.
	shared, err := taskfs.MkdirAll(d.AllocDir, d.SharedDir, 0777)
	if err != nil {
		return err
	}
	defer shared.Close()

	// Make the shared directory have non-root permissions.
	if err := dropDirPermissions(shared, os.ModePerm); err != nil {
		return err
	}

	// Create shared subdirs
	for _, name := range SharedAllocDirs {
		dir, err := shared.Mkdir(name, 0777)
		if errors.Is(err, taskfs.ErrWrongType) {
			// Build runs again after a restart of the client, and a task may have
			// replaced the directory. That is no reason to stop the other tasks: what
			// is there stays as it is, and what needs the directory fails (Norca).
			d.logger.Error("found something else in place of a shared directory", "error", err)
			continue
		}
		if err != nil {
			return err
		}
		err = dropDirPermissions(dir, os.ModePerm)
		_ = dir.Close()
		if err != nil {
			return err
		}
	}

	// Mark as built
	d.mu.Lock()
	d.built = true
	d.mu.Unlock()
	return nil
}

// List returns the list of files at a path relative to the alloc dir
func (d *AllocDir) List(path string) ([]*cstructs.AllocFileInfo, error) {
	if escapes, err := escapingfs.PathEscapesAllocDir(d.AllocDir, "", path); err != nil {
		return nil, fmt.Errorf("Failed to check if path escapes alloc directory: %v", err)
	} else if escapes {
		return nil, fmt.Errorf("Path escapes the alloc directory")
	}

	p := filepath.Join(d.AllocDir, path)
	dir, err := d.openReadable(path, p)
	if err != nil {
		return []*cstructs.AllocFileInfo{}, err
	}
	finfos, err := dir.ReadDir(-1)
	_ = dir.Close()
	if err != nil {
		return []*cstructs.AllocFileInfo{}, err
	}
	slices.SortFunc(finfos, func(a, b os.DirEntry) int { return strings.Compare(a.Name(), b.Name()) })
	files := make([]*cstructs.AllocFileInfo, len(finfos))
	for idx, file := range finfos {
		info, err := file.Info()
		if err != nil {
			return []*cstructs.AllocFileInfo{}, err
		}
		files[idx] = &cstructs.AllocFileInfo{
			Name:     info.Name(),
			IsDir:    info.IsDir(),
			Size:     info.Size(),
			FileMode: info.Mode().String(),
			ModTime:  info.ModTime(),
		}
	}
	return files, err
}

// Stat returns information about the file at a path relative to the alloc dir
func (d *AllocDir) Stat(path string) (*cstructs.AllocFileInfo, error) {
	if escapes, err := escapingfs.PathEscapesAllocDir(d.AllocDir, "", path); err != nil {
		return nil, fmt.Errorf("Failed to check if path escapes alloc directory: %v", err)
	} else if escapes {
		return nil, fmt.Errorf("Path escapes the alloc directory")
	}

	p := filepath.Join(d.AllocDir, path)
	info, err := d.statReadable(path, p)
	if err != nil {
		return nil, err
	}

	contentType := detectContentType(info, p, func() (*os.File, error) { return d.openReadable(path, p) })

	return &cstructs.AllocFileInfo{
		Size:        info.Size(),
		Name:        filepath.Base(p),
		IsDir:       info.IsDir(),
		FileMode:    info.Mode().String(),
		ModTime:     info.ModTime(),
		ContentType: contentType,
	}, nil
}

// detectContentType tries to infer the file type by reading the first
// 512 bytes of the file, which open opens. Json file extensions are special
// cased.
func detectContentType(fileInfo os.FileInfo, path string, open func() (*os.File, error)) string {
	contentType := "application/octet-stream"
	if !fileInfo.IsDir() {
		f, err := open()
		// Best effort content type detection
		// We ignore errors because this is optional information
		if err == nil {
			fileBytes := make([]byte, 512)
			n, err := f.Read(fileBytes)
			if err == nil {
				contentType = http.DetectContentType(fileBytes[:n])
			}
			f.Close()
		}
	}
	// Special case json files
	if strings.HasSuffix(path, ".json") {
		contentType = "application/json"
	}
	return contentType
}

// ReadAt returns a reader for a file at the path relative to the alloc dir
func (d *AllocDir) ReadAt(path string, offset int64) (io.ReadCloser, error) {
	if escapes, err := escapingfs.PathEscapesAllocDir(d.AllocDir, "", path); err != nil {
		return nil, fmt.Errorf("Failed to check if path escapes alloc directory: %v", err)
	} else if escapes {
		return nil, fmt.Errorf("Path escapes the alloc directory")
	}

	p := filepath.Join(d.AllocDir, path)
	f, err := d.openReadable(path, p)
	if err != nil {
		return nil, err
	}
	if _, err := f.Seek(offset, 0); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("can't seek to offset %d: %v", offset, err)
	}
	return f, nil
}

// protectedDir is a directory of a task the file system API never reads.
type protectedDir struct {
	path string
	kind string // "secret" or "private", for the error
}

// protectedDirs returns the secrets and private directories of the tasks,
// each as given and, when that differs, with its symbolic links resolved.
func (d *AllocDir) protectedDirs() []protectedDir {
	d.mu.RLock()
	dirs := make([]protectedDir, 0, 4*len(d.TaskDirs))
	for _, td := range d.TaskDirs {
		dirs = append(dirs,
			protectedDir{path: td.SecretsDir, kind: "secret"},
			protectedDir{path: td.PrivateDir, kind: "private"})
	}
	d.mu.RUnlock()

	for i, n := 0, len(dirs); i < n; i++ {
		if resolved, err := filepath.EvalSymlinks(dirs[i].path); err == nil && resolved != dirs[i].path {
			dirs = append(dirs, protectedDir{path: resolved, kind: dirs[i].kind})
		}
	}
	return dirs
}

// refuseProtected returns an error when one of paths is or is within one of
// dirs; path is the path the caller asked for.
func refuseProtected(path string, dirs []protectedDir, paths ...string) error {
	for _, dir := range dirs {
		for _, p := range paths {
			if withinDir(dir.path, p) {
				return fmt.Errorf("Reading %s file prohibited: %s", dir.kind, path)
			}
		}
	}
	return nil
}

// checkProtected refuses p, the path asked for (path) joined to the
// allocation directory, when it is or is within the secrets or private
// directory of a task, as given or with its symbolic links resolved: a link
// elsewhere in the allocation directory that points into a secrets directory
// is refused as well as the secrets directory itself. Only the task can make
// such a link, but a sidecar that makes one in the shared alloc directory
// would otherwise hand the secrets of the other tasks, their workload
// identity tokens included, to any token with read-fs or read-logs.
//
// It returns p with its links resolved, or the error for a missing p.
func (d *AllocDir) checkProtected(path, p string) (string, error) {
	resolved, err := filepath.EvalSymlinks(p)
	if err != nil {
		if refused := refuseProtected(path, d.protectedDirs(), p); refused != nil {
			return "", refused
		}
		if errors.Is(err, iofs.ErrNotExist) {
			return "", err
		}
		return "", fmt.Errorf("Failed to resolve path %s: %v", path, err)
	}
	return resolved, refuseProtected(path, d.protectedDirs(), p, resolved)
}

// readableDir checks p as checkProtected and opens the directory of the file that it
// leads to, which is returned with the name of the file there. No link is followed
// after the check, so a link that the task makes in the meantime leads nowhere
// (taskfs). The name is empty for the allocation directory itself.
func (d *AllocDir) readableDir(path, p string) (dir *taskfs.Dir, name string, err error) {
	resolved, err := d.checkProtected(path, p)
	if err != nil {
		return nil, "", err
	}
	base, err := filepath.EvalSymlinks(d.AllocDir)
	if err != nil {
		return nil, "", err
	}
	if resolved == base {
		dir, err = taskfs.OpenDir(base, base)
		return dir, "", err
	}
	dir, err = taskfs.OpenDir(base, filepath.Dir(resolved))
	return dir, filepath.Base(resolved), err
}

// statReadable returns what p is, for the file system API.
func (d *AllocDir) statReadable(path, p string) (os.FileInfo, error) {
	dir, name, err := d.readableDir(path, p)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	if name == "" {
		return dir.Stat()
	}
	return dir.Lstat(name)
}

// openReadable opens the regular file or the directory p for the file system API
// (path as in checkProtected). The file it opened is checked again where the platform
// names the file of a descriptor (Linux): it must be within the allocation directory
// and outside the secrets and private directories, whatever led to it.
func (d *AllocDir) openReadable(path, p string) (*os.File, error) {
	dir, name, err := d.readableDir(path, p)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	f, err := openEntry(dir, name)
	if err != nil {
		return nil, err
	}
	if err := d.checkOpened(path, f); err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

func openEntry(dir *taskfs.Dir, name string) (*os.File, error) {
	if name == "" {
		return dir.File()
	}
	if fi, err := dir.Lstat(name); err != nil {
		return nil, err
	} else if !fi.IsDir() {
		return dir.Open(name)
	}
	sub, err := dir.OpenDir(name)
	if err != nil {
		return nil, err
	}
	defer sub.Close()
	return sub.File()
}

// checkOpened checks the file f, opened for path, by the name the kernel
// gives its descriptor. Without such a name (see openedPath) it checks
// nothing: checkProtected has checked the path before the open.
func (d *AllocDir) checkOpened(path string, f *os.File) error {
	opened, ok, err := openedPath(f)
	if err != nil {
		return fmt.Errorf("Failed to check the opened file %s: %v", path, err)
	}
	if !ok {
		return nil
	}

	inside := withinDir(d.AllocDir, opened)
	if !inside {
		if resolved, err := filepath.EvalSymlinks(d.AllocDir); err == nil {
			inside = withinDir(resolved, opened)
		}
	}
	if !inside {
		return fmt.Errorf("Path escapes the alloc directory")
	}
	return refuseProtected(path, d.protectedDirs(), opened)
}

// withinDir reports whether path is dir or below it. It compares whole path
// elements, and ignores case on the platforms whose file systems usually do
// (Windows, macOS), where web/SECRETS opens web/secrets.
func withinDir(dir, path string) bool {
	dir, path = filepath.Clean(dir), filepath.Clean(path)
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		dir, path = strings.ToLower(dir), strings.ToLower(path)
	}
	return path == dir || strings.HasPrefix(path, dir+string(filepath.Separator))
}

// BlockUntilExists blocks until the passed file relative the allocation
// directory exists. The block can be cancelled with the passed context.
func (d *AllocDir) BlockUntilExists(ctx context.Context, path string) (chan error, error) {
	if escapes, err := escapingfs.PathEscapesAllocDir(d.AllocDir, "", path); err != nil {
		return nil, fmt.Errorf("Failed to check if path escapes alloc directory: %v", err)
	} else if escapes {
		return nil, fmt.Errorf("Path escapes the alloc directory")
	}

	returnCh := make(chan error, 1)
	go func() {
		returnCh <- d.waitForFile(ctx, path)
		close(returnCh)
	}()
	return returnCh, nil
}

// ChangeEvents watches for changes to the passed path relative to the
// allocation directory. The offset should be the last read offset. The context is
// used to clean up the watch.
func (d *AllocDir) ChangeEvents(ctx context.Context, path string, curOffset int64) (*FileChanges, error) {
	if escapes, err := escapingfs.PathEscapesAllocDir(d.AllocDir, "", path); err != nil {
		return nil, fmt.Errorf("Failed to check if path escapes alloc directory: %v", err)
	} else if escapes {
		return nil, fmt.Errorf("Path escapes the alloc directory")
	}

	return d.watchFile(ctx, path, curOffset)
}

// copySuffix is the end of the name of a file that is being copied.
const copySuffix = ".norca-copy"

// fileCopy from src to dst setting the permissions and owner (if uid & gid are
// both greater than 0). dst is there only when it is complete: a copy that ends in the
// middle, for a full disk or the end of the client, leaves a file of another name, which
// the next copy replaces (Norca).
func fileCopy(src, dst string, uid, gid int, perm os.FileMode) error {
	srcFile, err := os.Open(src)
	if err != nil {
		return fmt.Errorf("Couldn't open src file %v: %v", src, err)
	}
	defer srcFile.Close()

	tmp := dst + copySuffix
	if err := os.Remove(tmp); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("Couldn't remove an earlier copy %v: %v", tmp, err)
	}
	dstFile, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return fmt.Errorf("Couldn't create destination file %v: %v", dst, err)
	}
	_, err = io.Copy(dstFile, srcFile)
	if err == nil && uid != idUnsupported && gid != idUnsupported {
		err = dstFile.Chown(uid, gid)
	}
	// a file system may tell only now that it has no room for the content
	err = errors.Join(err, dstFile.Close())
	if err == nil {
		err = os.Rename(tmp, dst)
	}
	if err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("Couldn't copy %q to %q: %w", src, dst, err)
	}
	return nil
}

// pathExists is a helper function to check if the path exists.
func pathExists(path string) bool {
	// A link in place of the path exists, wherever it leads (Norca).
	if _, err := os.Lstat(path); err != nil {
		if os.IsNotExist(err) {
			return false
		}
	}
	return true
}

// createDir creates a directory structure inside the basepath. This functions
// preserves the permissions of each of the subdirectories in the relative path
// by looking up the permissions in the host.
func createDir(basePath, relPath string) error {
	filePerms, err := splitPath(relPath)
	if err != nil {
		return err
	}

	// We are going backwards since we create the root of the directory first
	// and then create the entire nested structure.
	for i := len(filePerms) - 1; i >= 0; i-- {
		fi := filePerms[i]
		destDir := filepath.Join(basePath, fi.Name)
		if err := os.MkdirAll(destDir, fi.Perm); err != nil {
			return err
		}

		if fi.Uid != idUnsupported && fi.Gid != idUnsupported {
			if err := os.Chown(destDir, fi.Uid, fi.Gid); err != nil {
				return err
			}
		}
	}
	return nil
}

// fileInfo holds the path and the permissions of a file
type fileInfo struct {
	Name string
	Perm os.FileMode

	// Uid and Gid are unsupported on Windows
	Uid int
	Gid int
}

// splitPath stats each subdirectory of a path. The first element of the array
// is the file passed to this function, and the last element is the root of the
// path.
func splitPath(path string) ([]fileInfo, error) {
	var mode os.FileMode
	fi, err := os.Stat(path)

	// If the path is not present in the host then we respond with the most
	// flexible permission.
	uid, gid := idUnsupported, idUnsupported
	if err != nil {
		mode = os.ModePerm
	} else {
		uid, gid = getOwner(fi)
		mode = fi.Mode()
	}
	var dirs []fileInfo
	dirs = append(dirs, fileInfo{Name: path, Perm: mode, Uid: uid, Gid: gid})
	currentDir := path
	for {
		dir := filepath.Dir(filepath.Clean(currentDir))
		if dir == currentDir {
			break
		}

		// We try to find the permission of the file in the host. If the path is not
		// present in the host then we respond with the most flexible permission.
		uid, gid := idUnsupported, idUnsupported
		fi, err := os.Stat(dir)
		if err != nil {
			mode = os.ModePerm
		} else {
			uid, gid = getOwner(fi)
			mode = fi.Mode()
		}
		dirs = append(dirs, fileInfo{Name: dir, Perm: mode, Uid: uid, Gid: gid})
		currentDir = dir
	}
	return dirs, nil
}

// SnapshotErrorFilename returns the filename which will exist if there was an
// error snapshotting a tar.
func SnapshotErrorFilename(allocID string) string {
	return fmt.Sprintf("NOMAD-%s-ERROR.log", allocID)
}

// writeError writes a special file to a tar archive with the error encountered
// during snapshotting. See Snapshot().
func writeError(tw *tar.Writer, allocID string, err error) error {
	contents := []byte(fmt.Sprintf("Error snapshotting: %v", err))
	hdr := tar.Header{
		Name:       SnapshotErrorFilename(allocID),
		Mode:       0666,
		Size:       int64(len(contents)),
		AccessTime: SnapshotErrorTime,
		ChangeTime: SnapshotErrorTime,
		ModTime:    SnapshotErrorTime,
		Typeflag:   tar.TypeReg,
	}

	if err := tw.WriteHeader(&hdr); err != nil {
		return err
	}

	_, err = tw.Write(contents)
	return err
}
