// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build !windows

package template

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/config"
	"github.com/bacanoo-io/norca/norca/client/secrets"
	"github.com/bacanoo-io/norca/norca/client/taskenv"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
	"golang.org/x/sys/unix"
)

func within(t *testing.T, f func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		f()
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("blocked")
	}
}

// The environment of a task comes from a file in its own directories, not from
// one that a link leads to, and nothing waits for a fifo in place of the file.
func TestLoadTemplateEnv_Links(t *testing.T) {
	ci.Parallel(t)
	top := t.TempDir()
	host := filepath.Join(top, "host.env")
	must.NoError(t, os.WriteFile(host, []byte("SECRET=host\n"), 0o600))
	other := filepath.Join(top, "id", "db", "secrets")
	taskDir := filepath.Join(top, "id", "web")
	must.NoError(t, os.MkdirAll(other, 0o755))
	must.NoError(t, os.MkdirAll(filepath.Join(taskDir, "local"), 0o755))
	must.NoError(t, os.WriteFile(filepath.Join(other, "f.env"), []byte("SECRET=db\n"), 0o600))
	must.NoError(t, os.WriteFile(filepath.Join(taskDir, "local", "own"), []byte("OWN=1\n"), 0o600))

	path := func(name string) string { return filepath.Join(taskDir, "local", name) }
	must.NoError(t, os.Symlink(host, path("host")))
	must.NoError(t, os.Symlink("../../db/secrets", path("dir")))
	must.NoError(t, os.Symlink("own", path("inside")))
	must.NoError(t, unix.Mkfifo(path("fifo"), 0o600))

	env := taskenv.NewEmptyBuilder().SetClientTaskRoot(taskDir).Build()
	load := func(name string) (vars map[string]string, err error) {
		within(t, func() {
			vars, err = loadTemplateEnv([]*structs.Template{{DestPath: "local/" + name, Envvars: true}}, env)
		})
		return vars, err
	}
	for _, name := range []string{"host", "dir/f.env", "fifo"} {
		vars, err := load(name)
		must.Error(t, err, must.Sprint(name))
		must.MapEmpty(t, vars, must.Sprint(name))
	}
	for _, name := range []string{"own", "inside"} {
		vars, err := load(name)
		must.NoError(t, err, must.Sprint(name))
		must.Eq(t, "1", vars["OWN"], must.Sprint(name))
	}
}

// The trigger file is beside the directory of the task, where the task can't write.
func TestRenderTrigger(t *testing.T) {
	ci.Parallel(t)
	allocDir := t.TempDir()
	taskDir := filepath.Join(allocDir, "web")
	must.NoError(t, os.MkdirAll(taskDir, 0o755))
	cfg := &TaskTemplateManagerConfig{
		TaskDir:      taskDir,
		EnvBuilder:   taskenv.NewEmptyBuilder().SetClientTaskRoot(taskDir),
		ClientConfig: &config.Config{TemplateConfig: &config.ClientTemplateConfig{}},
		Templates:    []*structs.Template{{EmbeddedTmpl: "static", DestPath: "local/f"}},
	}
	tmpl, err := renderTriggerTemplate(cfg)
	must.NoError(t, err)
	must.Nil(t, tmpl)

	cfg.Templates[0].EmbeddedTmpl = `{{ file "f" }}`
	tmpl, err = renderTriggerTemplate(cfg)
	must.NoError(t, err)
	must.NotNil(t, tmpl)
	trigger := renderTriggerPath(taskDir)
	must.Eq(t, filepath.Join(allocDir, ".templates", "web", "trigger"), trigger)
	must.Error(t, structs.CheckTaskDirName(renderTriggerDir))
	fi, err := os.Lstat(filepath.Join(allocDir, ".templates"))
	must.NoError(t, err)
	must.Eq(t, os.ModeDir|0o700, fi.Mode())
	must.NoError(t, writeRenderTrigger(trigger, renderTriggerContent(1)))
	b, err := os.ReadFile(trigger)
	must.NoError(t, err)
	must.Eq(t, renderTriggerContent(1), b)
	entries, err := os.ReadDir(taskDir)
	must.NoError(t, err)
	must.Len(t, 0, entries)
}

// The search for the secret functions in a template source does not wait for a
// fifo, and takes a source that it can't read for one that uses them.
func TestUsesTriggeredFunc_Source(t *testing.T) {
	ci.Parallel(t)
	taskDir := filepath.Join(t.TempDir(), "id", "web")
	must.NoError(t, os.MkdirAll(taskDir, 0o755))
	must.NoError(t, unix.Mkfifo(filepath.Join(taskDir, "fifo"), 0o600))
	must.NoError(t, os.WriteFile(filepath.Join(taskDir, "plain"), []byte("text"), 0o600))
	must.NoError(t, os.WriteFile(filepath.Join(taskDir, "secret"), []byte(`{{ norcaSecret "a" }}`), 0o600))
	source := secrets.NewTemplateSource(&secrets.TemplateSourceConfig{})
	defer source.Stop()
	for name, uses := range map[string]bool{"fifo": true, "plain": false, "secret": true, "missing": false} {
		within(t, func() {
			must.Eq(t, uses, usesTriggeredFunc(&TaskTemplateManagerConfig{
				TaskDir: taskDir, Secrets: source,
				EnvBuilder:   taskenv.NewEmptyBuilder().SetClientTaskRoot(taskDir),
				ClientConfig: &config.Config{TemplateConfig: &config.ClientTemplateConfig{}},
				Templates:    []*structs.Template{{SourcePath: name, DestPath: "out"}},
			}), must.Sprint(name))
		})
	}
}
