// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build unix

package docker

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
	"github.com/shoenig/test/must"
)

// A mount from the directory of the allocation does not follow a link of a task to
// the host or to another task, whether host paths can be mounted by the job or not.
func TestDriver_MountSource_Links(t *testing.T) {
	ci.Parallel(t)
	top := t.TempDir()
	alloc, host := filepath.Join(top, "id"), filepath.Join(top, "host")
	local := filepath.Join(alloc, "web", "local")
	for _, dir := range []string{host, filepath.Join(local, "v1"), filepath.Join(alloc, "alloc", "data"), filepath.Join(alloc, "db", "secrets")} {
		must.NoError(t, os.MkdirAll(dir, 0o755))
	}
	for name, target := range map[string]string{
		"host": host, "db": "../../db/secrets", "gone": filepath.Join(host, "gone"),
		"current": "v1", "up": "..", "data": filepath.Join(alloc, "alloc", "data"),
	} {
		must.NoError(t, os.Symlink(target, filepath.Join(local, name)))
	}
	task := &drivers.TaskConfig{Name: "web", AllocDir: alloc}

	for _, enabled := range []bool{false, true} {
		d := &Driver{logger: testlog.HCLogger(t), config: &DriverConfig{}}
		d.config.Volumes.Enabled = enabled
		mount := func(src string) (string, string, error) {
			binds, err := d.containerBinds(task, &TaskConfig{Volumes: []string{src + ":/x"}})
			hm, err2 := d.toDockerMount(&DockerMount{Type: "bind", Source: src, Target: "/x"}, task)
			must.Eq(t, err == nil, err2 == nil)
			if err != nil {
				return "", "", err
			}
			return binds[len(binds)-1], hm.Source, nil
		}
		for _, src := range []string{"local/host", "local/host/sub", "local/db", "local/gone", filepath.Join(local, "host")} {
			_, _, err := mount(src)
			must.ErrorContains(t, err, "invalid", must.Sprintf("%s, volumes %v", src, enabled))
		}
		for _, src := range []string{"local", "local/current", "local/current/new", "local/data", "../db/secrets", "../alloc/data"} {
			bind, source, err := mount(src)
			must.NoError(t, err, must.Sprintf("%s, volumes %v", src, enabled))
			must.Eq(t, filepath.Join(alloc, "web", src)+":/x", bind)
			must.Eq(t, filepath.Join(alloc, "web", src), source)
		}
		// The allocation, a whole directory of a task and what is above them hold the
		// directories that the driver mounts itself: a task could put a link there.
		for _, src := range []string{".", "local/..", "local/up", "..", "../", "../.", "../db", "../db/", "../new", "../..", "../../..", alloc, filepath.Join(alloc, "db"), alloc + "/./db/../"} {
			_, _, err := mount(src)
			must.Error(t, err, must.Sprintf("%s, volumes %v", src, enabled))
		}
		_, _, err := mount(host)
		must.Eq(t, enabled, err == nil)
		_, _, err = mount("/")
		must.Eq(t, enabled, err == nil)

		// The local driver of Docker mounts a host path as well.
		for _, src := range []string{alloc, filepath.Join(alloc, "db"), filepath.Join(local, "host")} {
			_, err := d.containerBinds(task, &TaskConfig{VolumeDriver: "local", Volumes: []string{src + ":/x"}})
			must.Error(t, err)
		}
	}
}

// The directories that every container gets are not mounted through a link that took
// the place of one.
func TestDriver_OwnMounts_Links(t *testing.T) {
	ci.Parallel(t)
	for _, name := range []string{"alloc", "web/local", "web/secrets"} {
		top := t.TempDir()
		alloc, host := filepath.Join(top, "id"), filepath.Join(top, "host")
		for _, dir := range []string{host, filepath.Join(alloc, "alloc"), filepath.Join(alloc, "web", "local"), filepath.Join(alloc, "web", "secrets")} {
			must.NoError(t, os.MkdirAll(dir, 0o755))
		}
		task := &drivers.TaskConfig{Name: "web", AllocDir: alloc}
		d := &Driver{logger: testlog.HCLogger(t), config: &DriverConfig{}}
		_, err := d.containerBinds(task, &TaskConfig{})
		must.NoError(t, err)

		must.NoError(t, os.Remove(filepath.Join(alloc, name)))
		must.NoError(t, os.Symlink(host, filepath.Join(alloc, name)))
		_, err = d.containerBinds(task, &TaskConfig{})
		must.ErrorContains(t, err, "symbolic link", must.Sprint(name))
	}
}

func TestDriver_OpenArchive_Links(t *testing.T) {
	ci.Parallel(t)
	top := t.TempDir()
	alloc, local := filepath.Join(top, "id"), filepath.Join(top, "id", "web", "local")
	must.NoError(t, os.MkdirAll(local, 0o755))
	must.NoError(t, os.MkdirAll(filepath.Join(alloc, "alloc"), 0o755))
	hostFile := filepath.Join(top, "file")
	for _, path := range []string{hostFile, filepath.Join(local, "image-1.tar"), filepath.Join(alloc, "alloc", "image.tar")} {
		must.NoError(t, os.WriteFile(path, nil, 0o600))
	}
	must.NoError(t, os.Symlink(hostFile, filepath.Join(local, "host.tar")))
	must.NoError(t, os.Symlink("image-1.tar", filepath.Join(local, "image.tar")))
	task := &drivers.TaskConfig{Name: "web", AllocDir: alloc}

	for _, name := range []string{"image-1.tar", "image.tar", "../../alloc/image.tar"} {
		f, err := openArchive(task, name)
		must.NoError(t, err)
		must.NoError(t, f.Close())
	}
	must.NoError(t, os.MkdirAll(filepath.Join(alloc, "db", "local"), 0o755))
	must.NoError(t, os.WriteFile(filepath.Join(alloc, "db", "local", "image.tar"), nil, 0o600))
	for _, name := range []string{"host.tar", "../../../file", "../../db/local/image.tar", ".", "none.tar"} {
		_, err := openArchive(task, name)
		must.Error(t, err, must.Sprint(name))
	}
}
