// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package getter

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/allocdir"
	"github.com/bacanoo-io/norca/norca/client/taskenv"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

// The tests run the real download process. On Linux that is the norca program on the PATH
// (see helper/subproc), elsewhere the test program itself.

// stagingEnv has a task directory and a server for its artifacts, a directory whose files
// a test can change between two downloads.
type stagingEnv struct {
	sbox   *Sandbox
	task   string // the directory of the task
	served string
	url    string

	lock     sync.Mutex
	requests []string
	// credentials counts the requests with an Authorization header.
	credentials int
	// onRequest is called for each request, while the download runs.
	onRequest func()
}

func newStagingEnv(t *testing.T) *stagingEnv {
	t.Helper()
	allocDir := t.TempDir()
	e := &stagingEnv{
		sbox:      New(artifactConfig(30*time.Second), testlog.HCLogger(t)),
		task:      filepath.Join(allocDir, "web"),
		served:    t.TempDir(),
		onRequest: func() {},
	}
	for _, dir := range []string{
		filepath.Join(allocDir, allocdir.SharedAllocName),
		filepath.Join(e.task, allocdir.TaskLocal),
		filepath.Join(e.task, allocdir.TmpDirName),
	} {
		must.NoError(t, os.MkdirAll(dir, 0o755))
	}
	files := http.FileServer(http.Dir(e.served))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		e.lock.Lock()
		e.requests = append(e.requests, r.URL.Path)
		if r.Header.Get("Authorization") != "" {
			e.credentials++
		}
		e.lock.Unlock()
		e.onRequest()
		files.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	e.url = server.URL
	return e
}

func (e *stagingEnv) get(artifact *structs.TaskArtifact) error {
	if artifact.GetterMode == "" {
		artifact.GetterMode = structs.GetterModeAny
	}
	if artifact.RelativeDest == "" {
		artifact.RelativeDest = "local/"
	}
	env := taskenv.NewEmptyBuilder().
		SetClientTaskRoot(e.task).
		SetClientSharedAllocDir(filepath.Join(filepath.Dir(e.task), allocdir.SharedAllocName)).
		Build()
	return e.sbox.Get(env, artifact)
}

func (e *stagingEnv) path(name string) string {
	return filepath.Join(e.task, filepath.FromSlash(name))
}

// serve gives the server a file.
func (e *stagingEnv) serve(t *testing.T, name, content string) {
	t.Helper()
	must.NoError(t, os.WriteFile(filepath.Join(e.served, name), []byte(content), 0o644))
}

// write makes a file in the directory of the task.
func (e *stagingEnv) write(t *testing.T, name, content string) {
	t.Helper()
	must.NoError(t, os.MkdirAll(filepath.Dir(e.path(name)), 0o755))
	must.NoError(t, os.WriteFile(e.path(name), []byte(content), 0o644))
}

// files returns the files and the empty directories in the directory of the task, without
// those of git and the directories that are always there.
func (e *stagingEnv) files(t *testing.T) map[string]string {
	t.Helper()
	files := map[string]string{}
	must.NoError(t, filepath.WalkDir(e.task, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			if entry.Name() == ".git" {
				return filepath.SkipDir
			}
			entries, err := os.ReadDir(path)
			if len(entries) > 0 || err != nil || filepath.Dir(path) == e.task {
				return err
			}
		}
		rel, err := filepath.Rel(e.task, path)
		if err != nil {
			return err
		}
		if !entry.Type().IsRegular() {
			files[filepath.ToSlash(rel)] = entry.Type().String()
			return nil
		}
		content, err := os.ReadFile(path)
		files[filepath.ToSlash(rel)] = string(content)
		return err
	}))
	return files
}

// repository is a git repository that the server serves, as repository.git.
type repository struct {
	t      *testing.T
	work   string
	served string
}

func newRepository(t *testing.T, e *stagingEnv) *repository {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skipf("Test requires git: %v", err)
	}
	r := &repository{t: t, work: t.TempDir(), served: filepath.Join(e.served, "repository.git")}
	r.git("init", "--quiet", "--initial-branch=trunk")
	return r
}

func (r *repository) git(args ...string) string {
	r.t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = r.work
	// not the settings of the machine, which could sign commits or run hooks
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull)
	output, err := cmd.CombinedOutput()
	must.NoError(r.t, err, must.Sprintf("git %v: %s", args, output))
	return strings.TrimSpace(string(output))
}

// commit makes a commit with these files, and no others, and serves it.
func (r *repository) commit(files map[string]string) {
	r.t.Helper()
	entries, err := os.ReadDir(r.work)
	must.NoError(r.t, err)
	for _, entry := range entries {
		if entry.Name() != ".git" {
			must.NoError(r.t, os.RemoveAll(filepath.Join(r.work, entry.Name())))
		}
	}
	for name, content := range files {
		path := filepath.Join(r.work, filepath.FromSlash(name))
		must.NoError(r.t, os.MkdirAll(filepath.Dir(path), 0o755))
		if target, ok := strings.CutPrefix(content, "-> "); ok {
			must.NoError(r.t, os.Symlink(target, path))
			continue
		}
		must.NoError(r.t, os.WriteFile(path, []byte(content), 0o644))
	}
	r.git("add", "--all", ".")
	r.git("-c", "user.name=test", "-c", "user.email=test@example.com", "commit", "--quiet", "--message=test")
	must.NoError(r.t, os.RemoveAll(r.served))
	r.git("clone", "--quiet", "--bare", r.work, r.served)
	r.git("--git-dir", r.served, "update-server-info")
}

func zipWith(t *testing.T, files ...string) string {
	t.Helper()
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	for _, name := range files {
		f, err := w.Create(name)
		must.NoError(t, err)
		_, err = f.Write([]byte("zip"))
		must.NoError(t, err)
	}
	must.NoError(t, w.Close())
	return buf.String()
}

func checksumOf(content string) map[string]string {
	return map[string]string{"checksum": fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(content)))}
}

// TestSandbox_Get_gitIntoExistingDirectory gets a repository without a ref into the default
// destination of a job, which every task has, and once more after it has changed.
func TestSandbox_Get_gitIntoExistingDirectory(t *testing.T) {
	ci.Parallel(t)

	e := newStagingEnv(t)
	repo := newRepository(t, e)
	artifact := &structs.TaskArtifact{GetterSource: "git::" + e.url + "/repository.git"}

	repo.commit(map[string]string{"README.md": "one", "bin/run.sh": "one", "bin/old.sh": "one"})
	repo.git("tag", "one")
	e.write(t, "local/other.txt", "another artifact")
	e.write(t, "local/bin/own.sh", "the task")
	must.NoError(t, e.get(artifact))
	must.Eq(t, map[string]string{
		"local/README.md":  "one",
		"local/bin/run.sh": "one",
		"local/bin/old.sh": "one",
		"local/bin/own.sh": "the task",
		"local/other.txt":  "another artifact",
	}, e.files(t))

	repo.commit(map[string]string{"README.md": "2", "bin/run.sh": "2"})
	must.NoError(t, e.get(artifact))
	must.Eq(t, map[string]string{
		"local/README.md":  "2",
		"local/bin/run.sh": "2",
		"local/bin/old.sh": "one",
		"local/bin/own.sh": "the task",
		"local/other.txt":  "another artifact",
	}, e.files(t))

	// The data of git is that of the second repository, and in order.
	git := []string{"-c", "safe.directory=*", "-C", e.path("local")}
	must.Eq(t, repo.git("rev-parse", "HEAD"), repo.git(append(git, "rev-parse", "HEAD")...))
	repo.git(append(git, "fsck", "--strict")...)
	must.Eq(t, "", repo.git(append(git, "status", "--porcelain", "--untracked-files=no")...))
}

// TestSandbox_Get_failedDownload checks that a failed download leaves nothing behind, and
// touches nothing else, so that the next one works.
func TestSandbox_Get_failedDownload(t *testing.T) {
	ci.Parallel(t)

	const right = "hello"
	for _, first := range []string{"jello", "hi", "a longer wrong text"} {
		t.Run("wrong checksum of "+first, func(t *testing.T) {
			e := newStagingEnv(t)
			e.write(t, "local/other.txt", "other")
			artifact := &structs.TaskArtifact{
				GetterSource:  e.url + "/greeting.txt",
				GetterOptions: checksumOf(right),
			}

			e.serve(t, "greeting.txt", first)
			err := e.get(artifact)
			must.ErrorContains(t, err, "Checksums did not match for "+e.path("local/greeting.txt"))
			must.Eq(t, map[string]string{"local/other.txt": "other"}, e.files(t))

			e.serve(t, "greeting.txt", right)
			must.NoError(t, e.get(artifact))
			must.Eq(t, map[string]string{"local/other.txt": "other", "local/greeting.txt": right}, e.files(t))
		})
	}

	t.Run("wrong checksum of a file that is there", func(t *testing.T) {
		e := newStagingEnv(t)
		e.write(t, "local/greeting.txt", "of the task")
		e.serve(t, "greeting.txt", "wrong")
		must.Error(t, e.get(&structs.TaskArtifact{
			GetterSource:  e.url + "/greeting.txt",
			GetterOptions: checksumOf(right),
		}))
		must.Eq(t, map[string]string{"local/greeting.txt": "of the task"}, e.files(t))
	})

	t.Run("archive with too many files", func(t *testing.T) {
		e := newStagingEnv(t)
		e.sbox.ac.DecompressionLimitFileCount = 2
		e.write(t, "local/a", "other")
		// The tar archive is unpacked up to the limit, so use one.
		tar, err := exec.LookPath("tar")
		if err != nil {
			t.Skipf("Test requires tar: %v", err)
		}
		dir := t.TempDir()
		for _, name := range []string{"a", "b", "c", "d"} {
			must.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte("tar"), 0o644))
		}
		cmd := exec.Command(tar, "-cf", "many.tar", "a", "b", "c", "d")
		cmd.Dir = dir
		must.NoError(t, cmd.Run())
		content, err := os.ReadFile(filepath.Join(dir, "many.tar"))
		must.NoError(t, err)
		e.serve(t, "many.tar", string(content))

		must.ErrorContains(t, e.get(&structs.TaskArtifact{GetterSource: e.url + "/many.tar"}), "too many files")
		must.Eq(t, map[string]string{"local/a": "other"}, e.files(t))
	})

	t.Run("git repository that is not there", func(t *testing.T) {
		e := newStagingEnv(t)
		repo := newRepository(t, e)
		artifact := &structs.TaskArtifact{GetterSource: "git::" + e.url + "/repository.git", RelativeDest: "local/repository"}
		must.Error(t, e.get(artifact))
		must.MapEmpty(t, e.files(t))
		repo.commit(map[string]string{"README.md": "one"})
		must.NoError(t, e.get(artifact))
		must.Eq(t, map[string]string{"local/repository/README.md": "one"}, e.files(t))
	})
}

// TestSandbox_Get_replacesFile checks that a new version of a file replaces the old one,
// also when it is shorter.
func TestSandbox_Get_replacesFile(t *testing.T) {
	ci.Parallel(t)

	for _, tc := range []struct {
		name, mode, destination string
	}{
		{name: "in a directory", mode: structs.GetterModeAny, destination: "local/"},
		{name: "by its name", mode: structs.GetterModeFile, destination: "local/greeting.txt"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newStagingEnv(t)
			e.serve(t, "greeting.txt", "hello")
			e.write(t, "local/greeting.txt", "a longer old greeting")
			must.NoError(t, e.get(&structs.TaskArtifact{
				GetterSource: e.url + "/greeting.txt",
				GetterMode:   tc.mode,
				RelativeDest: tc.destination,
			}))
			must.Eq(t, map[string]string{"local/greeting.txt": "hello"}, e.files(t))
		})
	}
}

// TestSandbox_Get_subdirectory checks that a part of an archive goes beside the files that
// are in the destination.
func TestSandbox_Get_subdirectory(t *testing.T) {
	ci.Parallel(t)

	e := newStagingEnv(t)
	e.serve(t, "bundle.zip", zipWith(t, "README.md", "etc/app.hcl"))
	e.write(t, "local/other.txt", "other")
	must.NoError(t, e.get(&structs.TaskArtifact{GetterSource: e.url + "/bundle.zip//etc"}))
	must.Eq(t, map[string]string{"local/other.txt": "other", "local/app.hcl": "zip"}, e.files(t))
}

// TestSandbox_Get_present checks that a file with the right checksum is not downloaded
// again, as for an allocation that has the data of the one before it.
func TestSandbox_Get_present(t *testing.T) {
	ci.Parallel(t)

	const greeting = "hello"
	sum := checksumOf(greeting)["checksum"]
	archive := zipWith(t, "README.md")

	for _, tc := range []struct {
		name     string
		artifact structs.TaskArtifact
		before   map[string]string
		requests []string
		after    map[string]string
	}{
		{
			name:     "right checksum",
			artifact: structs.TaskArtifact{GetterSource: "/greeting.txt", GetterOptions: map[string]string{"checksum": sum}},
			before:   map[string]string{"local/greeting.txt": greeting},
			after:    map[string]string{"local/greeting.txt": greeting},
		},
		{
			name: "right checksum from a file",
			artifact: structs.TaskArtifact{
				GetterSource:  "/greeting.txt",
				GetterOptions: map[string]string{"checksum": "file:URL/greeting.txt.sha256"},
			},
			before:   map[string]string{"local/greeting.txt": greeting},
			requests: []string{"/greeting.txt.sha256"},
			after:    map[string]string{"local/greeting.txt": greeting},
		},
		{
			name: "right checksum at a name of its own",
			artifact: structs.TaskArtifact{
				GetterSource:  "/greeting.txt",
				GetterOptions: map[string]string{"checksum": sum},
				GetterMode:    structs.GetterModeFile,
				RelativeDest:  "local/salute",
			},
			before: map[string]string{"local/salute": greeting},
			after:  map[string]string{"local/salute": greeting},
		},
		{
			name:     "wrong checksum",
			artifact: structs.TaskArtifact{GetterSource: "/greeting.txt", GetterOptions: map[string]string{"checksum": sum}},
			before:   map[string]string{"local/greeting.txt": "jello"},
			requests: []string{"/greeting.txt"},
			after:    map[string]string{"local/greeting.txt": greeting},
		},
		{
			name:     "no checksum",
			artifact: structs.TaskArtifact{GetterSource: "/greeting.txt"},
			before:   map[string]string{"local/greeting.txt": greeting},
			requests: []string{"/greeting.txt"},
			after:    map[string]string{"local/greeting.txt": greeting},
		},
		{
			// The archive itself is there, but not what is in it.
			name:     "archive",
			artifact: structs.TaskArtifact{GetterSource: "/bundle.zip", GetterOptions: checksumOf(archive)},
			before:   map[string]string{"local/bundle.zip": archive},
			requests: []string{"/bundle.zip"},
			after:    map[string]string{"local/bundle.zip": archive, "local/README.md": "zip"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newStagingEnv(t)
			e.serve(t, "greeting.txt", greeting)
			e.serve(t, "greeting.txt.sha256", strings.TrimPrefix(sum, "sha256:")+"  greeting.txt\n")
			e.serve(t, "bundle.zip", archive)
			for name, content := range tc.before {
				e.write(t, name, content)
			}
			artifact := tc.artifact
			artifact.GetterSource = e.url + artifact.GetterSource
			if checksum, ok := artifact.GetterOptions["checksum"]; ok {
				artifact.GetterOptions = map[string]string{"checksum": strings.ReplaceAll(checksum, "URL", e.url)}
			}
			must.NoError(t, e.get(&artifact))
			must.Eq(t, tc.after, e.files(t))
			must.Eq(t, tc.requests, e.requests)
		})
	}
}

// TestSandbox_Get_leftovers checks that what a killed client has left of a download is
// removed, and what belongs to a download that runs is not.
func TestSandbox_Get_leftovers(t *testing.T) {
	ci.Parallel(t)

	e := newStagingEnv(t)
	e.serve(t, "greeting.txt", "hello")
	for _, name := range []string{
		stagingPrefix + "old/new/greeting.txt",
		"local/" + stagingPrefix + "old/new/greeting.txt",
		stagingPrefix + "running/new/greeting.txt",
	} {
		e.write(t, name, "he")
	}
	e.sbox.staging.Store(stagingPrefix+"running", nil)

	must.NoError(t, e.get(&structs.TaskArtifact{GetterSource: e.url + "/greeting.txt"}))
	must.Eq(t, map[string]string{
		"local/greeting.txt":                       "hello",
		stagingPrefix + "running/new/greeting.txt": "he",
	}, e.files(t))
}

// TestSandbox_Get_stagingPlace checks where the files of a download are while it runs: not
// in the destination, unless that is the directory of the task itself.
func TestSandbox_Get_stagingPlace(t *testing.T) {
	ci.Parallel(t)

	for _, tc := range []struct{ destination, place string }{
		{destination: "local/", place: "."},
		{destination: "local/new/directory", place: "local/new"},
		{destination: ".", place: "."},
	} {
		t.Run(tc.destination, func(t *testing.T) {
			e := newStagingEnv(t)
			e.serve(t, "greeting.txt", "hello")
			var found []string
			e.onRequest = func() {
				found, _ = filepath.Glob(filepath.Join(e.path(tc.place), stagingPrefix+"*"))
			}
			must.NoError(t, e.get(&structs.TaskArtifact{
				GetterSource: e.url + "/greeting.txt",
				RelativeDest: tc.destination,
			}))
			must.Len(t, 1, found)
			must.FileExists(t, filepath.Join(e.path(tc.destination), "greeting.txt"))
		})
	}
}
