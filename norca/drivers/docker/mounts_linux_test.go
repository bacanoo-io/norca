// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package docker

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/testutil"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
	docker "github.com/fsouza/go-dockerclient"
	"github.com/shoenig/test/must"
	"golang.org/x/sys/unix"
)

// requireMounts skips the test where the user may not mount.
func requireMounts(t *testing.T) {
	testutil.RequireRoot(t)
	dir := t.TempDir()
	if err := unix.Mount(dir, dir, "", unix.MS_BIND, ""); err != nil {
		t.Skipf("may not mount: %v", err)
	}
	must.NoError(t, unix.Unmount(dir, unix.MNT_DETACH))
}

func mountsBelow(t *testing.T, dir string) (n int) {
	b, err := os.ReadFile("/proc/self/mountinfo")
	must.NoError(t, err)
	return strings.Count(string(b), " "+dir)
}

// What Docker mounts is what was checked: a task that puts a link in the place of a
// directory after the check changes nothing.
func TestDriver_PinMounts(t *testing.T) {
	ci.Parallel(t)
	requireMounts(t)
	top, err := filepath.EvalSymlinks(t.TempDir())
	must.NoError(t, err)
	alloc, host := filepath.Join(top, "id"), filepath.Join(top, "host")
	shared, web := filepath.Join(alloc, "alloc"), filepath.Join(alloc, "web")
	for _, dir := range []string{filepath.Join(host, "sub"), filepath.Join(shared, "data", "sub"), filepath.Join(web, "local"), filepath.Join(web, "secrets")} {
		must.NoError(t, os.MkdirAll(dir, 0o755))
	}
	for _, dir := range []string{host, filepath.Join(shared, "data")} {
		must.NoError(t, os.WriteFile(filepath.Join(dir, "name"), []byte(filepath.Base(dir)), 0o600))
	}
	must.NoError(t, os.WriteFile(filepath.Join(web, "local", "conf"), []byte("conf"), 0o600))
	must.NoError(t, os.Symlink(filepath.Join(shared, "data"), filepath.Join(web, "local", "data")))

	d := &Driver{logger: testlog.HCLogger(t), config: &DriverConfig{}}
	task := &drivers.TaskConfig{Name: "web", AllocDir: alloc}
	own := []string{shared + ":/alloc", filepath.Join(web, "local") + ":/local", "volume:/v", host + ":/h"}
	hc := &docker.HostConfig{
		Binds: append([]string{
			filepath.Join(shared, "data") + ":/data:ro,z",
			filepath.Join(web, "local", "data", "made") + ":/made",
			filepath.Join(web, "local", "conf") + ":/conf",
		}, own...),
		Mounts: []docker.HostMount{
			{Type: "bind", Source: filepath.Join(shared, "data", "sub"), Target: "/sub"},
			{Type: "bind", Source: filepath.Join(alloc, "hosts"), Target: "/etc/hosts"},
			{Type: "volume", Source: "volume", Target: "/v2"},
		},
	}
	release, err := d.pinMounts(task, hc)
	must.NoError(t, err)

	must.NoError(t, os.Rename(filepath.Join(shared, "data"), filepath.Join(shared, "old")))
	must.NoError(t, os.Symlink(host, filepath.Join(shared, "data")))

	data, rest, _ := strings.Cut(hc.Binds[0], ":")
	must.Eq(t, "/data:ro,z", rest)
	b, err := os.ReadFile(filepath.Join(data, "name"))
	must.NoError(t, err)
	must.Eq(t, "data", string(b))
	made, _, _ := strings.Cut(hc.Binds[1], ":")
	must.NoError(t, os.WriteFile(filepath.Join(made, "file"), nil, 0o600))
	must.FileExists(t, filepath.Join(shared, "old", "made", "file"))
	conf, _, _ := strings.Cut(hc.Binds[2], ":")
	b, err = os.ReadFile(conf)
	must.NoError(t, err)
	must.Eq(t, "conf", string(b))
	must.Eq(t, own, hc.Binds[3:])
	must.NotEq(t, filepath.Join(shared, "data", "sub"), hc.Mounts[0].Source)
	must.Eq(t, filepath.Join(alloc, "hosts"), hc.Mounts[1].Source)
	must.Eq(t, "volume", hc.Mounts[2].Source)

	release()
	must.Eq(t, 0, mountsBelow(t, alloc))
	entries, err := os.ReadDir(alloc)
	must.NoError(t, err)
	must.Len(t, 2, entries)
	must.FileExists(t, filepath.Join(shared, "old", "made", "file"))
}

func TestDriver_PinMounts_Refused(t *testing.T) {
	ci.Parallel(t)
	requireMounts(t)
	top := t.TempDir()
	alloc, host := filepath.Join(top, "id"), filepath.Join(top, "host")
	shared := filepath.Join(alloc, "alloc")
	must.NoError(t, os.MkdirAll(shared, 0o755))
	must.NoError(t, os.MkdirAll(host, 0o755))
	must.NoError(t, os.Symlink(host, filepath.Join(shared, "data")))
	d := &Driver{logger: testlog.HCLogger(t), config: &DriverConfig{}}
	task := &drivers.TaskConfig{Name: "web", AllocDir: alloc}
	for _, hc := range []*docker.HostConfig{
		{Binds: []string{filepath.Join(shared, "data") + ":/x"}},
		{Binds: []string{filepath.Join(shared, "data", "new") + ":/x"}},
		{Mounts: []docker.HostMount{{Type: "bind", Source: filepath.Join(shared, "none")}}},
	} {
		_, err := d.pinMounts(task, hc)
		must.Error(t, err)
		must.Eq(t, 0, mountsBelow(t, alloc))
	}
	entries, err := os.ReadDir(host)
	must.NoError(t, err)
	must.Len(t, 0, entries)
}

// The next start removes what a client that was killed left behind, and none of the
// files that were mounted there.
func TestDriver_PinMounts_Leftover(t *testing.T) {
	ci.Parallel(t)
	requireMounts(t)
	alloc, err := filepath.EvalSymlinks(t.TempDir())
	must.NoError(t, err)
	file := filepath.Join(alloc, "alloc", "data", "file")
	must.NoError(t, os.MkdirAll(filepath.Dir(file), 0o755))
	must.NoError(t, os.WriteFile(file, nil, 0o600))
	d := &Driver{logger: testlog.HCLogger(t), config: &DriverConfig{}}
	task := &drivers.TaskConfig{Name: "web", AllocDir: alloc}
	hc := func() *docker.HostConfig {
		return &docker.HostConfig{Binds: []string{filepath.Dir(file) + ":/x"}}
	}
	_, err = d.pinMounts(task, hc())
	must.NoError(t, err)
	must.Positive(t, mountsBelow(t, alloc))
	release, err := d.pinMounts(task, hc())
	must.NoError(t, err)
	release()
	must.Eq(t, 0, mountsBelow(t, alloc))
	must.FileExists(t, file)

	_, err = d.pinMounts(task, hc())
	must.NoError(t, err)
	releasePinned(d.logger, alloc, "web")
	must.Eq(t, 0, mountsBelow(t, alloc))
	must.FileExists(t, file)
}

// Another task of the group exchanges a directory of the shared one for a link to the
// host while the task starts.
func TestDockerDriver_MountSource_Exchanged(t *testing.T) {
	ci.Parallel(t)
	testutil.DockerCompatible(t)
	requireMounts(t)

	host := t.TempDir()
	must.NoError(t, os.WriteFile(filepath.Join(host, "of-the-host"), nil, 0o600))
	cfg := newTaskConfig("", []string{"sh", "-c", "if [ -e /x/of-the-host ] || [ -e /y/of-the-host ]; then exit 3; fi; test -d /x"})
	cfg.Volumes = []string{"../alloc/dir:/x"}
	cfg.Mounts = []DockerMount{{Type: "bind", Source: "../alloc/dir", Target: "/y"}}
	task := &drivers.TaskConfig{ID: uuid.Generate(), Name: "web", AllocID: uuid.Generate(), Resources: basicResources}
	must.NoError(t, task.EncodeConcreteDriverConfig(&cfg))
	d := dockerDriverHarness(t, nil)
	defer d.MkAllocDir(task, true)()
	copyImage(t, task.TaskDir(), "busybox.tar")

	shared := task.TaskDir().SharedAllocDir
	dir, link := filepath.Join(shared, "dir"), filepath.Join(shared, "link")
	must.NoError(t, os.Mkdir(dir, 0o755))
	must.NoError(t, os.Symlink(host, link))
	stop := make(chan struct{})
	var wg sync.WaitGroup
	defer wg.Wait()
	defer close(stop)
	wg.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
				_ = unix.Renameat2(unix.AT_FDCWD, dir, unix.AT_FDCWD, link, unix.RENAME_EXCHANGE)
			}
		}
	})

	// A start fails in a few milliseconds when it meets the link, and which of them does
	// not is chance
	started := 0
	for begin := time.Now(); started < 8 && time.Since(begin) < 30*time.Second; {
		task.ID = uuid.Generate()
		if _, _, err := d.StartTask(task); err != nil {
			continue
		}
		started++
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		ch, err := d.WaitTask(ctx, task.ID)
		must.NoError(t, err)
		result := <-ch
		cancel()
		must.NoError(t, d.DestroyTask(task.ID, true))
		must.Zero(t, result.ExitCode, must.Sprint("the task saw the directory of the host"))
	}
	must.Positive(t, started)
}
