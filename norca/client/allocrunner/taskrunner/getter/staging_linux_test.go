// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package getter

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/testutil"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/mitchellh/go-homedir"
	"github.com/shoenig/go-landlock"
	"github.com/shoenig/test/must"
)

// TestSandbox_Get_repositoryLinks checks that a link in a repository does not lead a
// later download out of the directory of the task.
func TestSandbox_Get_repositoryLinks(t *testing.T) {
	ci.Parallel(t)

	host := t.TempDir()
	hostFile := filepath.Join(host, "file")
	must.NoError(t, os.WriteFile(hostFile, []byte("host"), 0o644))

	for _, isolated := range []bool{true, false} {
		e := newStagingEnv(t)
		e.sbox.ac.DisableFilesystemIsolation = !isolated
		repo := newRepository(t, e)
		artifact := &structs.TaskArtifact{GetterSource: "git::" + e.url + "/repository.git"}

		repo.commit(map[string]string{"data": "-> " + host, "file": "-> " + hostFile})
		must.NoError(t, e.get(artifact))
		target, err := os.Readlink(e.path("local/data"))
		must.NoError(t, err)
		must.Eq(t, host, target)

		// The file takes the place of the link.
		repo.commit(map[string]string{"file": "repository"})
		must.NoError(t, e.get(artifact))
		must.Eq(t, "repository", e.files(t)["local/file"])

		// The directory cannot be in the place of the link.
		repo.commit(map[string]string{"data/file": "repository"})
		must.Error(t, e.get(artifact))

		entries, err := os.ReadDir(host)
		must.NoError(t, err)
		must.Len(t, 1, entries)
		content, err := os.ReadFile(hostFile)
		must.NoError(t, err)
		must.Eq(t, "host", string(content))
	}
}

// TestSandbox_Get_linksOfTask checks that a link that the task has left does not lead a
// download out of its directory, where the kernel does not isolate the download process.
func TestSandbox_Get_linksOfTask(t *testing.T) {
	ci.Parallel(t)

	host := t.TempDir()
	hostFile := filepath.Join(host, "greeting.txt")
	must.NoError(t, os.WriteFile(hostFile, []byte("host"), 0o644))

	e := newStagingEnv(t)
	e.sbox.ac.DisableFilesystemIsolation = true
	e.serve(t, "greeting.txt", "hello")
	must.NoError(t, os.Symlink(hostFile, e.path("local/greeting.txt")))
	must.NoError(t, os.Symlink(host, e.path("local/directory")))

	must.NoError(t, e.get(&structs.TaskArtifact{GetterSource: e.url + "/greeting.txt"}))
	must.Eq(t, "hello", e.files(t)["local/greeting.txt"])
	for _, destination := range []string{"local/directory", "local/directory/new"} {
		must.Error(t, e.get(&structs.TaskArtifact{GetterSource: e.url + "/greeting.txt", RelativeDest: destination}))
	}

	entries, err := os.ReadDir(host)
	must.NoError(t, err)
	must.Len(t, 1, entries)
	content, err := os.ReadFile(hostFile)
	must.NoError(t, err)
	must.Eq(t, "host", string(content))
}

// TestSandbox_Get_otherFileSystem gets an artifact into a mount, as the secrets directory
// is one. Its files must not be on another file system, not even while they are downloaded.
func TestSandbox_Get_otherFileSystem(t *testing.T) {
	ci.Parallel(t)
	testutil.RequireRoot(t)

	e := newStagingEnv(t)
	secrets := e.path("secrets")
	must.NoError(t, os.Mkdir(secrets, 0o755))
	if err := syscall.Mount("tmpfs", secrets, "tmpfs", 0, "size=1m"); err != nil {
		t.Skipf("Test requires the right to mount: %v", err)
	}
	t.Cleanup(func() { must.NoError(t, syscall.Unmount(secrets, 0)) })

	e.serve(t, "token.txt", "secret")
	var inside, beside []string
	e.onRequest = func() {
		inside, _ = filepath.Glob(filepath.Join(secrets, stagingPrefix+"*"))
		beside, _ = filepath.Glob(filepath.Join(e.task, stagingPrefix+"*"))
	}
	must.NoError(t, e.get(&structs.TaskArtifact{GetterSource: e.url + "/token.txt", RelativeDest: "secrets/"}))
	must.Eq(t, map[string]string{"secrets/token.txt": "secret"}, e.files(t))
	must.Len(t, 1, inside)
	must.SliceEmpty(t, beside)
}

// TestSandbox_Get_netrcOfUser checks that the credentials of the user who runs the client
// are neither read nor sent: the isolation would let the download fail.
func TestSandbox_Get_netrcOfUser(t *testing.T) {
	// not parallel, for the environment
	homedir.DisableCache = true
	t.Cleanup(func() { homedir.DisableCache = false })
	home := t.TempDir()
	t.Setenv("HOME", home)
	must.NoError(t, os.WriteFile(filepath.Join(home, ".netrc"), []byte("default login user password secret\n"), 0o600))

	for _, isolated := range []bool{true, false} {
		if isolated && !landlock.Available() {
			t.Log("not tested with isolation: no landlock in the kernel")
			continue
		}
		e := newStagingEnv(t)
		e.sbox.ac.DisableFilesystemIsolation = !isolated
		e.serve(t, "file.txt", "one")
		must.NoError(t, e.get(&structs.TaskArtifact{GetterSource: e.url + "/file.txt", RelativeDest: "local/"}),
			must.Sprintf("isolated: %t", isolated))
		must.Eq(t, map[string]string{"local/file.txt": "one"}, e.files(t))
		must.Zero(t, e.credentials)
	}
}

// TestSandbox_Get_gitSettingsOfUser checks that git does not read the settings of the user
// who runs the client: the isolation would let it stop with an error.
func TestSandbox_Get_gitSettingsOfUser(t *testing.T) {
	// not parallel, for the environment
	homedir.DisableCache = true
	t.Cleanup(func() { homedir.DisableCache = false })
	home := t.TempDir()
	t.Setenv("HOME", home)

	// With these settings no download works.
	settings := []byte("[url \"http://127.0.0.1:1/\"]\n\tinsteadOf = http://\n")
	for _, name := range []string{".gitconfig", ".config/git/config"} {
		file := filepath.Join(home, name)
		must.NoError(t, os.MkdirAll(filepath.Dir(file), 0o755))
		must.NoError(t, os.WriteFile(file, settings, 0o644))

		for _, isolated := range []bool{true, false} {
			if isolated && !landlock.Available() {
				t.Log("not tested with isolation: no landlock in the kernel")
				continue
			}
			e := newStagingEnv(t)
			e.sbox.ac.DisableFilesystemIsolation = !isolated
			newRepository(t, e).commit(map[string]string{"README.md": "one"})
			err := e.get(&structs.TaskArtifact{
				GetterSource: "git::" + e.url + "/repository.git",
				RelativeDest: "local/repository",
			})
			must.NoError(t, err, must.Sprintf("%s, isolated: %t", name, isolated))
			must.Eq(t, map[string]string{"local/repository/README.md": "one"}, e.files(t))
		}
		must.NoError(t, os.Remove(file))
	}
}
