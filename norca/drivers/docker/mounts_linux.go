// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package docker

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	docker "github.com/fsouza/go-dockerclient"
	hclog "github.com/hashicorp/go-hclog"
	"golang.org/x/sys/unix"

	"github.com/bacanoo-io/norca/norca/helper/taskfs"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
)

// pinMounts puts a mount that the client makes in the place of each source in the
// directory of the allocation that the job named. Docker opens its sources by name
// long after they were checked, and until then a task could put a link there, which
// leads Docker to the host. release takes the mounts back once Docker has mounted
// them; the container keeps its own.
//
// The directories and files that the driver mounts itself need none: they lie in
// directories that no container gets as a whole.
//
// A client that is not root can't mount, so there only the check is left.
func (d *Driver) pinMounts(task *drivers.TaskConfig, hostConfig *docker.HostConfig) (release func(), err error) {
	if unix.Geteuid() != 0 {
		return func() {}, nil
	}
	releasePinned(d.logger, task.AllocDir, task.Name)
	dir := pinDir(task.AllocDir, task.Name)

	taskDir := task.TaskDir()
	own := map[string]bool{
		taskDir.SharedAllocDir:                    true,
		taskDir.LocalDir:                          true,
		taskDir.SecretsDir:                        true,
		filepath.Join(task.AllocDir, "hosts"):     true,
		filepath.Join(taskDir.Dir, "resolv.conf"): true,
	}
	count := 0
	pin := func(source string, create bool) (string, error) {
		if own[source] || !filepath.IsAbs(source) || !isParentPath(task.AllocDir, source) {
			return source, nil
		}
		// Docker with a user namespace for its containers goes through the directory
		// with another user.
		if err := os.Mkdir(dir, 0o711); err != nil && !errors.Is(err, os.ErrExist) {
			return "", err
		}
		target := filepath.Join(dir, strconv.Itoa(count))
		count++
		return target, taskfs.BindMountSource(task.AllocDir, source, target, create)
	}
	release = func() { releasePinned(d.logger, task.AllocDir, task.Name) }

	for i, bind := range hostConfig.Binds {
		source, rest, _ := strings.Cut(bind, ":")
		// Docker makes a missing source of a bind, but not one of a mount
		if source, err = pin(source, true); err != nil {
			release()
			return nil, err
		}
		hostConfig.Binds[i] = source + ":" + rest
	}
	for i := range hostConfig.Mounts {
		m := &hostConfig.Mounts[i]
		if m.Type != "bind" {
			continue
		}
		if m.Source, err = pin(m.Source, false); err != nil {
			release()
			return nil, err
		}
	}
	return release, nil
}

func pinDir(allocDir, task string) string {
	return filepath.Join(allocDir, ".docker-mounts-"+strings.ReplaceAll(task, "/", "_"))
}

// releasePinned unmounts what pinMounts has mounted, also when the client was killed
// in between.
func releasePinned(logger hclog.Logger, allocDir, task string) {
	dir := pinDir(allocDir, task)
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	for _, entry := range entries {
		path := filepath.Join(dir, entry.Name())
		// The mount shares its events with that of its source: without this the end of
		// one below it would reach the source.
		_ = unix.Mount("", path, "", unix.MS_PRIVATE|unix.MS_REC, "")
		// Not a mount any more is no error, and Remove fails while it is one: nothing
		// removes the files that were mounted.
		if umountErr := unix.Unmount(path, unix.MNT_DETACH|unix.UMOUNT_NOFOLLOW); umountErr != nil && umountErr != unix.EINVAL {
			err = errors.Join(err, umountErr)
		}
		err = errors.Join(err, os.Remove(path))
	}
	if err = errors.Join(err, os.Remove(dir)); err != nil {
		logger.Warn("failed to take back the prepared mounts of a container", "path", dir, "error", err)
	}
}
