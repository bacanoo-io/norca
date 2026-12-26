// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build !windows

package taskrunner

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/allocdir"
	"github.com/bacanoo-io/norca/norca/client/allocrunner/interfaces"
	"github.com/bacanoo-io/norca/norca/client/taskenv"
	"github.com/bacanoo-io/norca/norca/client/vaultclient"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/helper/users"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/norca/structs/config"
	"github.com/golang/snappy"
	"github.com/shoenig/test/must"
)

const hostContent = "host content"

// plantedFiles are the things a task can put at the name of a file that a hook
// writes when the task or the client starts again.
var plantedFiles = map[string]func(host, dbSecrets, path string) error{
	"link to a host file":     func(host, _, path string) error { return os.Symlink(filepath.Join(host, "file"), path) },
	"link to a new host file": func(host, _, path string) error { return os.Symlink(filepath.Join(host, "new"), path) },
	"hard link":               func(host, _, path string) error { return os.Link(filepath.Join(host, "file"), path) },
	"link to another task": func(_, _, path string) error {
		return os.Symlink(filepath.Join("..", "..", "db", "secrets", "file"), path)
	},
}

// taskFilesDirs returns a host directory with a file, the directory of the task
// web in an allocation, and the secrets of the task db next to it.
func taskFilesDirs(t *testing.T) (host, dbSecrets string, web *allocdir.TaskDir) {
	t.Helper()
	top := t.TempDir()
	host = filepath.Join(top, "host")
	alloc := filepath.Join(top, "id")
	dbSecrets = filepath.Join(alloc, "db", "secrets")
	task := filepath.Join(alloc, "web")
	web = &allocdir.TaskDir{
		AllocDir:   alloc,
		Dir:        task,
		LogDir:     filepath.Join(alloc, "alloc", "logs"),
		LocalDir:   filepath.Join(task, "local"),
		SecretsDir: filepath.Join(task, "secrets"),
		PrivateDir: filepath.Join(task, "private"),
	}
	for _, dir := range []string{host, dbSecrets, web.LogDir, web.LocalDir, web.SecretsDir, web.PrivateDir} {
		must.NoError(t, os.MkdirAll(dir, 0o777))
	}
	must.NoError(t, os.WriteFile(filepath.Join(host, "file"), []byte(hostContent), 0o600))
	must.NoError(t, os.WriteFile(filepath.Join(dbSecrets, "file"), []byte(hostContent), 0o600))
	return host, dbSecrets, web
}

func assertUnchanged(t *testing.T, dirs ...string) {
	t.Helper()
	for _, dir := range dirs {
		must.Eq(t, []string{"file"}, dirEntries(t, dir))
		b, err := os.ReadFile(filepath.Join(dir, "file"))
		must.NoError(t, err)
		must.Eq(t, hostContent, string(b))
	}
}

// Every hook that writes a file into a directory of the task replaces what the
// task put there, and writes to nothing outside.
func TestTaskFiles_PlantedFiles(t *testing.T) {
	// consul as the envoy hook calls it
	bin := t.TempDir()
	must.NoError(t, os.WriteFile(filepath.Join(bin, "consul"), []byte("#!/bin/sh\necho contents\necho contents >&2\n"), 0o755))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	vault := func(compat bool) func(t *testing.T, web *allocdir.TaskDir) error {
		return func(t *testing.T, web *allocdir.TaskDir) error {
			h := &vaultHook{
				vaultBlock:          &structs.Vault{},
				compat:              compat,
				privateDirTokenPath: filepath.Join(web.PrivateDir, vaultTokenFile),
				secretsDirTokenPath: filepath.Join(web.SecretsDir, vaultTokenFile),
			}
			return h.writeToken("contents")
		}
	}
	envoy := func(t *testing.T, web *allocdir.TaskDir) error {
		alloc := mock.ConnectAlloc()
		alloc.AllocatedResources.Shared.Networks = []*structs.NetworkResource{{Mode: "bridge", IP: "10.0.0.1"}}
		task := &structs.Task{Name: "sidecar", Kind: "connect-proxy:testconnect"}
		tg := alloc.Job.TaskGroups[0]
		tg.Services = []*structs.Service{{
			Name: "testconnect", PortLabel: "9999",
			Connect: &structs.ConsulConnect{SidecarService: &structs.ConsulSidecarService{}},
		}}
		tg.Tasks = append(tg.Tasks, task)
		h := newEnvoyBootstrapHook(newEnvoyBootstrapHookConfig(alloc, &config.ConsulConfig{Addr: "127.0.0.1:1"}, "", testlog.HCLogger(t)))
		resp := &interfaces.TaskPrestartResponse{}
		return h.Prestart(context.Background(), &interfaces.TaskPrestartRequest{
			Task: task, TaskDir: web, TaskEnv: taskenv.NewEmptyTaskEnv(),
		}, resp)
	}

	for _, tc := range []struct {
		name  string
		file  func(web *allocdir.TaskDir) string
		write func(t *testing.T, web *allocdir.TaskDir) error
		mode  os.FileMode // with the usual umask
	}{
		{
			"vault token",
			func(web *allocdir.TaskDir) string { return filepath.Join(web.SecretsDir, vaultTokenFile) },
			vault(false), 0o644,
		},
		{
			"vault token of the client",
			func(web *allocdir.TaskDir) string { return filepath.Join(web.PrivateDir, vaultTokenFile) },
			vault(false), 0o600,
		},
		{
			"vault token of the built-in store",
			func(web *allocdir.TaskDir) string { return filepath.Join(web.SecretsDir, vaultTokenFile) },
			vault(true), 0o644,
		},
		{
			"service identity token",
			func(web *allocdir.TaskDir) string { return filepath.Join(web.SecretsDir, sidsTokenFile) },
			func(t *testing.T, web *allocdir.TaskDir) error {
				return new(sidsHook).writeToken(web.SecretsDir, "contents")
			}, 0o440,
		},
		{
			"consul certificate",
			func(web *allocdir.TaskDir) string { return filepath.Join(web.SecretsDir, secretKeyfileFilename) },
			func(t *testing.T, web *allocdir.TaskDir) error {
				source := filepath.Join(t.TempDir(), "key.pem")
				must.NoError(t, os.WriteFile(source, []byte("contents"), 0o600))
				return connectNativeHook{}.copyCertificate(source, web.SecretsDir, secretKeyfileFilename)
			}, 0o644,
		},
		{
			"dispatch payload",
			func(web *allocdir.TaskDir) string { return filepath.Join(web.LocalDir, "in", "payload") },
			func(t *testing.T, web *allocdir.TaskDir) error {
				return writeDispatchPayload(web.LocalDir, "in/payload", snappy.Encode(nil, []byte("contents")))
			}, 0o755,
		},
		{
			"envoy bootstrap",
			func(web *allocdir.TaskDir) string { return filepath.Join(web.SecretsDir, "envoy_bootstrap.json") },
			envoy, 0o644,
		},
		{
			"envoy bootstrap errors",
			func(web *allocdir.TaskDir) string { return filepath.Join(web.LogDir, "envoy_bootstrap.stderr.0") },
			envoy, 0o644,
		},
		{
			"envoy bootstrap command",
			func(web *allocdir.TaskDir) string { return filepath.Join(web.SecretsDir, ".envoy_bootstrap.cmd") },
			envoy, 0o644,
		},
		{
			"envoy bootstrap environment",
			func(web *allocdir.TaskDir) string { return filepath.Join(web.SecretsDir, ".envoy_bootstrap.env") },
			envoy, 0o644,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for name, plant := range plantedFiles {
				t.Run(name, func(t *testing.T) {
					host, dbSecrets, web := taskFilesDirs(t)
					path := tc.file(web)
					must.NoError(t, os.MkdirAll(filepath.Dir(path), 0o777))
					must.NoError(t, plant(host, dbSecrets, path))

					must.NoError(t, tc.write(t, web))

					assertUnchanged(t, host, dbSecrets)
					fi, err := os.Lstat(path)
					must.NoError(t, err)
					must.Eq(t, tc.mode, fi.Mode()) // and a regular file
					b, err := os.ReadFile(path)
					must.NoError(t, err)
					if strings.HasPrefix(tc.name, "envoy bootstrap ") {
						must.StrNotContains(t, string(b), hostContent)
					} else {
						must.Eq(t, "contents", strings.TrimSpace(string(b)))
					}
					for _, name := range dirEntries(t, filepath.Dir(path)) {
						must.False(t, strings.Contains(name, "tmp"), must.Sprint(name))
					}
				})
			}
			t.Run("link in place of the directory", func(t *testing.T) {
				host, dbSecrets, web := taskFilesDirs(t)
				dir := filepath.Dir(tc.file(web))
				must.NoError(t, os.RemoveAll(dir))
				must.NoError(t, os.Symlink(dbSecrets, dir))
				must.Error(t, tc.write(t, web))
				assertUnchanged(t, host, dbSecrets)
			})
		})
	}
}

// A hook that looks for a token of an earlier run does not take the contents of
// a file elsewhere for it, and gets a new token.
func TestTaskFiles_RecoverToken(t *testing.T) {
	ci.Parallel(t)
	for name, plant := range plantedFiles {
		if name == "hard link" {
			continue // the task can read what it can link to
		}
		t.Run(name, func(t *testing.T) {
			host, dbSecrets, web := taskFilesDirs(t)
			must.NoError(t, plant(host, dbSecrets, filepath.Join(web.SecretsDir, sidsTokenFile)))
			must.NoError(t, plant(host, dbSecrets, filepath.Join(web.SecretsDir, vaultTokenFile)))

			sids := &sidsHook{task: &structs.Task{Name: "web"}, logger: testlog.HCLogger(t)}
			token, err := sids.recoverToken(web.SecretsDir)
			must.NoError(t, err)
			must.Eq(t, "", token)

			envoy := &envoyBootstrapHook{logger: testlog.HCLogger(t)}
			token, err = envoy.maybeLoadSIToken("web", web.SecretsDir)
			must.Error(t, err)
			must.Eq(t, "", token)

			native := &connectNativeHook{logger: testlog.HCLogger(t)}
			env := map[string]string{}
			must.Error(t, native.maybeSetSITokenEnv(web.SecretsDir, "web", env))
			must.MapEmpty(t, env)

			client := vaultclient.NewMockVaultClient()
			updater := &vaultTokenUpdater{}
			vault := newVaultHook(&vaultHookConfig{
				vaultBlock: &structs.Vault{}, client: client, updater: updater,
				alloc: mock.Alloc(), task: "web", logger: testlog.HCLogger(t),
			})
			defer vault.Shutdown()
			must.NoError(t, vault.Prestart(context.Background(),
				&interfaces.TaskPrestartRequest{Task: &structs.Task{Name: "web"}, TaskDir: web},
				&interfaces.TaskPrestartResponse{}))
			must.NotEq(t, "", updater.currentToken)
			must.NotEq(t, hostContent, updater.currentToken)
			b, err := os.ReadFile(filepath.Join(web.SecretsDir, vaultTokenFile))
			must.NoError(t, err)
			must.Eq(t, updater.currentToken, string(b))
			assertUnchanged(t, host, dbSecrets)
		})
	}
}

type vaultTokenUpdater struct{ currentToken string }

func (u *vaultTokenUpdater) updatedVaultToken(token string) { u.currentToken = token }

// The files keep the modes and owners that a task under another user reads them
// with.
func TestTaskFiles_ReadableForUser(t *testing.T) {
	ci.Parallel(t)
	if os.Geteuid() != 0 {
		t.Skip("giving a file to a user needs root")
	}
	uid, err := users.UIDforUser("nobody")
	must.NoError(t, err)
	_, _, web := taskFilesDirs(t)
	path := filepath.Join(web.SecretsDir, wiTokenFile)
	alloc := mock.Alloc()
	alloc.SignedIdentities = map[string]string{"web": "token"}
	must.NoError(t, os.Symlink("/nonexistent/file", path))
	tr := &TaskRunner{
		taskName: "web", alloc: alloc, task: &structs.Task{Name: "web", User: "nobody"},
	}
	h := &identityHook{tr: tr, taskName: "web", tokenPath: path}
	must.NoError(t, h.writeToken("token"))
	fi, err := os.Lstat(path)
	must.NoError(t, err)
	must.Eq(t, 0o600, fi.Mode())
	must.Eq(t, uid, int(fi.Sys().(*syscall.Stat_t).Uid))
}
