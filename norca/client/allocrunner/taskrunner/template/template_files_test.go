// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build !windows

package template

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/config"
	"github.com/bacanoo-io/norca/norca/client/taskenv"
	"github.com/bacanoo-io/norca/norca/helper/taskfs"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/hashicorp/consul-template/renderer"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"
	"golang.org/x/sys/unix"
)

// filesLayout is an allocation with the task web, and a directory of the host.
type filesLayout struct {
	files              *templateFiles
	taskDir, sharedDir string
	host, hostFile     string
}

func newFilesLayout(t *testing.T, disableSandbox bool) *filesLayout {
	top := t.TempDir()
	l := &filesLayout{
		taskDir:   filepath.Join(top, "id", "web"),
		sharedDir: filepath.Join(top, "id", "alloc"),
		host:      filepath.Join(top, "host"),
	}
	l.hostFile = filepath.Join(l.host, "file")
	for _, dir := range []string{l.host, l.sharedDir, filepath.Join(l.taskDir, "local")} {
		must.NoError(t, os.MkdirAll(dir, 0o755))
	}
	must.NoError(t, os.WriteFile(l.hostFile, []byte("host"), 0o604))
	must.NoError(t, os.Chmod(l.hostFile, 0o604))
	l.files = newTemplateFiles(&TaskTemplateManagerConfig{
		TaskDir:      l.taskDir,
		EnvBuilder:   taskenv.NewEmptyBuilder().SetClientTaskRoot(l.taskDir).SetClientSharedAllocDir(l.sharedDir),
		ClientConfig: &config.Config{TemplateConfig: &config.ClientTemplateConfig{DisableSandbox: disableSandbox}},
	})
	return l
}

func (l *filesLayout) local(name string) string { return filepath.Join(l.taskDir, "local", name) }

func (l *filesLayout) render(path, contents string) (*renderer.RenderResult, error) {
	return l.files.render(&renderer.RenderInput{Path: path, Contents: []byte(contents), CreateDestDirs: true})
}

func mustReadFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	must.NoError(t, err)
	return string(b)
}

// hostIsUntouched checks that nothing was written through a link.
func (l *filesLayout) hostIsUntouched(t *testing.T) {
	t.Helper()
	must.Eq(t, "host", mustReadFile(t, l.hostFile))
	fi, err := os.Stat(l.hostFile)
	must.NoError(t, err)
	must.Eq(t, 0o604, fi.Mode())
	entries, err := os.ReadDir(l.host)
	must.NoError(t, err)
	must.Len(t, 1, entries)
}

func TestTemplateFiles_Render(t *testing.T) {
	ci.Parallel(t)
	l := newFilesLayout(t, false)

	for _, path := range []string{l.local("f"), l.local("new/dir/f"), filepath.Join(l.sharedDir, "f")} {
		res, err := l.render(path, "one")
		must.NoError(t, err)
		must.True(t, res.DidRender && res.WouldRender)
		must.Eq(t, "one", string(res.Contents))
		must.Eq(t, "one", mustReadFile(t, path))
		fi, err := os.Lstat(path)
		must.NoError(t, err)
		must.Eq(t, 0o644, fi.Mode())

		res, err = l.render(path, "one")
		must.NoError(t, err)
		must.True(t, !res.DidRender && res.WouldRender)
		must.Eq(t, "one", string(res.Contents))

		// a file keeps its mode, unless the template has one
		must.NoError(t, os.Chmod(path, 0o606))
		_, err = l.render(path, "two")
		must.NoError(t, err)
		fi, err = os.Lstat(path)
		must.NoError(t, err)
		must.Eq(t, 0o606, fi.Mode())
		_, err = l.files.render(&renderer.RenderInput{Path: path, Contents: []byte("three"), Perms: 0o622})
		must.NoError(t, err)
		must.Eq(t, "three", mustReadFile(t, path))
		fi, err = os.Lstat(path)
		must.NoError(t, err)
		must.Eq(t, 0o622, fi.Mode())
	}

	_, err := l.render(filepath.Join(l.host, "new"), "one")
	must.ErrorContains(t, err, "outside of the directories of the task")
	l.hostIsUntouched(t)
}

func TestTemplateFiles_Render_Owner(t *testing.T) {
	ci.Parallel(t)
	if os.Geteuid() != 0 {
		t.Skip("needs root")
	}
	l := newFilesLayout(t, false)
	path := l.local("f")
	owner := func() [2]int {
		fi, err := os.Lstat(path)
		must.NoError(t, err)
		uid, gid := taskfs.Owner(fi)
		return [2]int{uid, gid}
	}
	render := func(contents, user, group string) *renderer.RenderResult {
		res, err := l.files.render(&renderer.RenderInput{Path: path, Contents: []byte(contents), User: user, Group: group})
		must.NoError(t, err)
		return res
	}
	render("one", "", "")
	must.Eq(t, [2]int{0, 0}, owner())
	must.NoError(t, os.Chown(path, 1234, 1235))
	render("two", "", "")
	must.Eq(t, [2]int{1234, 1235}, owner())
	render("three", "42", "")
	must.Eq(t, [2]int{42, 1235}, owner())
	must.False(t, render("three", "42", "").DidRender)
	must.True(t, render("three", "42", "43").DidRender)
	must.Eq(t, [2]int{42, 43}, owner())
}

// A link of the task in place of a file or a directory leads nowhere.
func TestTemplateFiles_Render_Links(t *testing.T) {
	ci.Parallel(t)
	l := newFilesLayout(t, false)

	must.NoError(t, os.Symlink(l.hostFile, l.local("link")))
	must.NoError(t, os.Link(l.hostFile, l.local("hard")))
	must.NoError(t, unix.Mkfifo(l.local("fifo"), 0o600))
	for _, name := range []string{"link", "fifo"} {
		within(t, func() {
			res, err := l.render(l.local(name), "host")
			must.NoError(t, err)
			must.True(t, res.DidRender)
		})
		fi, err := os.Lstat(l.local(name))
		must.NoError(t, err)
		must.Eq(t, 0o644, fi.Mode(), must.Sprint("the mode of the host file is not taken"))
	}
	_, err := l.render(l.local("hard"), "new")
	must.NoError(t, err)
	must.Eq(t, "new", mustReadFile(t, l.local("hard")))

	must.NoError(t, os.Symlink(l.host, l.local("dir")))
	must.NoError(t, os.Symlink("../../../host", l.local("rel")))
	for _, name := range []string{"dir/new", "dir/file", "dir/sub/new", "rel/new"} {
		_, err := l.render(l.local(name), "new")
		must.Error(t, err, must.Sprint(name))
	}
	l.hostIsUntouched(t)

	// one that stays in the directory of the task is followed, as an artifact may have it
	must.NoError(t, os.MkdirAll(l.local("releases/1"), 0o755))
	must.NoError(t, os.Symlink("releases/1", l.local("current")))
	_, err = l.render(l.local("current/f"), "new")
	must.NoError(t, err)
	must.Eq(t, "new", mustReadFile(t, l.local("releases/1/f")))

	// a directory is not replaced, and no temporary file stays
	_, err = l.render(l.local("releases/1"), "new")
	must.Error(t, err)
	entries, err := os.ReadDir(l.local("releases"))
	must.NoError(t, err)
	must.Len(t, 1, entries)
}

// The operator allows files elsewhere, but the links of a task don't lead there.
func TestTemplateFiles_NoSandbox(t *testing.T) {
	ci.Parallel(t)
	l := newFilesLayout(t, true)
	path := filepath.Join(l.host, "new")
	_, err := l.render(path, "one")
	must.NoError(t, err)
	must.Eq(t, "one", mustReadFile(t, path))
	must.NoError(t, os.Remove(path))
	b, err := l.files.readSource(l.hostFile)
	must.NoError(t, err)
	must.Eq(t, "host", string(b))

	must.NoError(t, os.Symlink(l.host, l.local("dir")))
	_, err = l.render(l.local("dir/new"), "one")
	must.Error(t, err)
	_, err = l.files.readSource(l.local("dir/file"))
	must.Error(t, err)
	l.hostIsUntouched(t)
}

func TestTemplateFiles_File(t *testing.T) {
	ci.Parallel(t)
	l := newFilesLayout(t, false)
	path := l.local("f")
	must.NoError(t, os.WriteFile(path, []byte("one"), 0o600))
	must.NoError(t, os.Symlink("f", l.local("inside")))
	must.NoError(t, os.Symlink(l.hostFile, l.local("link")))

	for _, name := range []string{"f", "inside"} {
		s, err := l.files.file(" " + l.local(name))
		must.NoError(t, err)
		must.Eq(t, "one", s)
	}
	s, err := l.files.file("")
	must.NoError(t, err)
	must.Eq(t, "", s)
	for _, bad := range []string{l.local("link"), l.local("missing"), l.hostFile, "relative", l.local("../../../host/file")} {
		_, err := l.files.file(bad)
		must.Error(t, err, must.Sprint(bad))
	}

	// a change is found once, and again only after the next read
	must.MapEmpty(t, l.files.takeChanged())
	must.NoError(t, os.Remove(path))
	must.MapEmpty(t, l.files.takeChanged())
	must.NoError(t, os.Symlink(l.hostFile, path))
	must.MapEmpty(t, l.files.takeChanged())
	must.NoError(t, os.Remove(path))
	must.NoError(t, os.WriteFile(path, []byte("changed"), 0o600))
	// a read by another template in the meantime does not hide it
	_, err = l.files.file(path)
	must.NoError(t, err)
	changed := l.files.takeChanged()
	must.MapLen(t, 2, changed)
	must.MapEmpty(t, l.files.takeChanged())
	l.files.putBack(changed)
	must.MapLen(t, 2, l.files.takeChanged())
}

// A template gets a changed file, and never the file that a link leads to while the
// task exchanges it.
func TestTaskTemplateManager_File(t *testing.T) {
	ci.Parallel(t)
	h := newTestHarness(t, nil, false, false)
	src, dest := filepath.Join(h.taskDir, "src"), filepath.Join(h.taskDir, "out")
	host := filepath.Join(t.TempDir(), "host")
	must.NoError(t, os.WriteFile(host, []byte("secret of the host"), 0o600))
	must.NoError(t, os.WriteFile(src, []byte("one"), 0o600))
	h.templates = []*structs.Template{{
		EmbeddedTmpl: "{{ file " + strconv.Quote(src) + " }}",
		DestPath:     "out",
		ChangeMode:   structs.TemplateChangeModeRestart,
	}}
	h.start(t)
	defer h.stop()
	select {
	case <-h.mockHooks.UnblockCh:
	case <-time.After(10 * time.Second):
		t.Fatal("not rendered")
	}
	must.Eq(t, "one", mustReadFile(t, dest))

	replace := func(make func(tmp string) error) {
		must.NoError(t, make(src+".new"))
		must.NoError(t, os.Rename(src+".new", src))
	}
	for start := time.Now(); time.Since(start) < 5*time.Second; {
		replace(func(tmp string) error { return os.Symlink(host, tmp) })
		must.StrNotContains(t, mustReadFile(t, dest), "host")
	}
	replace(func(tmp string) error { return os.WriteFile(tmp, []byte("two"), 0o600) })
	must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool {
		b, _ := os.ReadFile(dest)
		return strings.TrimSpace(string(b)) == "two"
	}), wait.Timeout(20*time.Second), wait.Gap(100*time.Millisecond)))
	select {
	case <-h.mockHooks.RestartCh:
	case <-time.After(10 * time.Second):
		t.Fatal("the change mode was not applied")
	}
}
