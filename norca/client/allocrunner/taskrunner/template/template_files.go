// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package template

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/bacanoo-io/norca/norca/client/taskenv"
	"github.com/bacanoo-io/norca/norca/helper/taskfs"
	ctconf "github.com/hashicorp/consul-template/config"
	"github.com/hashicorp/consul-template/renderer"
)

// fileTemplateFunc is the template function that returns the contents of a file.
const fileTemplateFunc = "file"

// templateFiles reads and writes the files of the templates for consul-template
// (Norca). The library goes by path, as root, in directories that the task can write:
// there a link of the task would lead it to a file of the host. This does the same
// with taskfs, so a link is followed only while it stays in the directory of the task,
// or in the shared one.
type templateFiles struct {
	taskEnv *taskenv.TaskEnv
	taskDir string

	// sandbox is false when the operator allows templates to use any file.
	sandbox bool

	// lock guards read, the files that the function file returned, as they were
	// then. The runner calls the function, relayChanges looks for changes.
	lock sync.Mutex
	read map[string]os.FileInfo
}

func newTemplateFiles(config *TaskTemplateManagerConfig) *templateFiles {
	return &templateFiles{
		taskEnv: config.EnvBuilder.Build(),
		taskDir: config.TaskDir,
		sandbox: !config.ClientConfig.TemplateConfig.DisableSandbox,
		read:    map[string]os.FileInfo{},
	}
}

// configure makes the runner use f for the templates of the task.
func (f *templateFiles) configure(conf *ctconf.Config) {
	conf.ReaderFunc = f.readSource
	conf.RendererFunc = f.render
}

// readSource reads the source of a template.
func (f *templateFiles) readSource(path string) ([]byte, error) {
	src, err := f.taskEnv.OpenClientFile(path)
	if err != nil {
		return nil, err
	}
	defer src.Close()
	return io.ReadAll(src)
}

// render writes a rendered template like renderer.Render. That one still writes to a
// path outside of the directories of the task: the trigger, and what the operator
// allows without the sandbox.
func (f *templateFiles) render(in *renderer.RenderInput) (*renderer.RenderResult, error) {
	dir, ok := f.taskEnv.ClientDirOf(in.Path)
	if !ok {
		if f.sandbox && in.Path != renderTriggerPath(f.taskDir)+renderTriggerOut {
			return nil, fmt.Errorf("%s is outside of the directories of the task", in.Path)
		}
		return renderer.Render(in)
	}
	uid, err := ownerID(in.User)
	if err != nil {
		return nil, fmt.Errorf("invalid user: %w", err)
	}
	gid, err := ownerID(in.Group)
	if err != nil {
		return nil, fmt.Errorf("invalid group: %w", err)
	}

	parent, err := taskfs.MkdirAllInside(dir, filepath.Dir(in.Path), 0o755)
	if err != nil {
		return nil, err
	}
	defer parent.Close()
	name := filepath.Base(in.Path)
	perms, oldUID, oldGID := in.Perms, -1, -1
	fi, contents, err := readExisting(parent, name)
	if err != nil {
		return nil, fmt.Errorf("failed reading file: %w", err)
	}
	if fi != nil {
		oldUID, oldGID = taskfs.Owner(fi)
		ownerKept := (uid == -1 || uid == oldUID) && (gid == -1 || gid == oldGID)
		if ownerKept && bytes.Equal(contents, in.Contents) {
			return &renderer.RenderResult{WouldRender: true, Contents: contents}, nil
		}
		if perms == 0 {
			perms = fi.Mode().Perm()
		}
	}
	if perms == 0 {
		perms = renderer.DefaultFilePerms
	}

	err = parent.ReplaceFile(name, in.Contents, func(file *os.File) error {
		// The file keeps its owner if the client may give it to them.
		if oldUID != -1 || oldGID != -1 {
			_ = file.Chown(oldUID, oldGID)
		}
		if uid != -1 || gid != -1 {
			if err := file.Chown(uid, gid); err != nil {
				return err
			}
		}
		return file.Chmod(perms)
	})
	if err != nil {
		return nil, fmt.Errorf("failed writing file: %w", err)
	}
	return &renderer.RenderResult{DidRender: true, WouldRender: true, Contents: in.Contents}, nil
}

// readExisting returns the file name of dir, nil if there is none. Something else in
// its place, such as a link, is no file of the template, and will be replaced.
func readExisting(dir *taskfs.Dir, name string) (os.FileInfo, []byte, error) {
	file, err := dir.Open(name)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, taskfs.ErrWrongType) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	defer file.Close()
	fi, err := file.Stat()
	if err != nil {
		return nil, nil, err
	}
	contents, err := io.ReadAll(file)
	return fi, contents, err
}

// ownerID returns the ID in s, which comes from the uid or the gid of a template
// block, and -1 for "".
func ownerID(s string) (int, error) {
	if s == "" {
		return -1, nil
	}
	return strconv.Atoi(s)
}

// file is the template function: it returns the contents of a file in the directory of
// the task. That of consul-template checks the path once, and then reads it again and
// again, wherever it leads by then.
func (f *templateFiles) file(path string) (string, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return "", nil
	}
	file, err := f.open(path)
	if err != nil {
		return "", fmt.Errorf("file(%s): %w", path, err)
	}
	defer file.Close()
	fi, err := file.Stat()
	if err != nil {
		return "", err
	}
	contents, err := io.ReadAll(file)
	if err != nil {
		return "", err
	}

	f.lock.Lock()
	defer f.lock.Unlock()
	// Another template may have older contents: then the change is still to be found.
	if _, ok := f.read[path]; !ok {
		f.read[path] = fi
	}
	return string(contents), nil
}

func (f *templateFiles) open(path string) (*os.File, error) {
	if rel, err := filepath.Rel(f.taskDir, path); err != nil || !filepath.IsLocal(rel) {
		return nil, fmt.Errorf("'%s' is outside of sandbox", path)
	}
	return taskfs.OpenInside(f.taskDir, path)
}

// takeChanged returns the files that have changed since the function file read them,
// and forgets them: the templates read them again. A missing file is no change yet.
func (f *templateFiles) takeChanged() map[string]os.FileInfo {
	f.lock.Lock()
	defer f.lock.Unlock()
	changed := map[string]os.FileInfo{}
	for path, was := range f.read {
		if fi, err := f.stat(path); err == nil && (fi.Size() != was.Size() || !fi.ModTime().Equal(was.ModTime())) {
			changed[path] = was
			delete(f.read, path)
		}
	}
	return changed
}

func (f *templateFiles) stat(path string) (os.FileInfo, error) {
	file, err := f.open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	return file.Stat()
}

// putBack undoes takeChanged for templates that could not be made to render again.
func (f *templateFiles) putBack(changed map[string]os.FileInfo) {
	f.lock.Lock()
	defer f.lock.Unlock()
	for path, was := range changed {
		f.read[path] = was
	}
}
