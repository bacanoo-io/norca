// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package getter

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/allocdir"
	"github.com/bacanoo-io/norca/norca/client/config"
	"github.com/bacanoo-io/norca/norca/client/taskenv"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

// The tests here run the real download process, against a server of the test. On Linux
// that is the norca program on the PATH, unless the name of the test program does not
// end in ".test" (see helper/subproc); elsewhere it is the test program itself.

func artifactConfig(timeout time.Duration) *config.ArtifactConfig {
	return &config.ArtifactConfig{
		HTTPReadTimeout: timeout,
		HTTPMaxBytes:    1e6,
		GCSTimeout:      timeout,
		GitTimeout:      timeout,
		HgTimeout:       timeout,
		S3Timeout:       timeout,
	}
}

// bundle is what the archives and the repository hold. The files have no line ends, which
// git changes on Windows.
var bundle = map[string]string{
	"README.md":   "read me",
	"bin/run.sh":  "echo run",
	"etc/app.hcl": "port = 80",
}

// testAlloc has the directories of an allocation with one task.
type testAlloc struct {
	dir    string
	shared string
	task   string
}

func newTestAlloc(t *testing.T) testAlloc {
	t.Helper()
	dir := t.TempDir()
	alloc := testAlloc{
		dir:    dir,
		shared: filepath.Join(dir, allocdir.SharedAllocName),
		task:   filepath.Join(dir, "web"),
	}
	for _, d := range []string{
		filepath.Join(alloc.shared, allocdir.SharedDataDir),
		filepath.Join(alloc.task, allocdir.TaskLocal),
		filepath.Join(alloc.task, allocdir.TmpDirName),
	} {
		must.NoError(t, os.MkdirAll(d, 0o755))
	}
	return alloc
}

// env returns the environment of the task. With inContainer the paths in its variables
// are those of a driver that isolates the file system.
func (a testAlloc) env(inContainer bool) *taskenv.TaskEnv {
	b := taskenv.NewEmptyBuilder().
		SetClientTaskRoot(a.task).
		SetClientSharedAllocDir(a.shared).
		SetClientTaskLocalDir(filepath.Join(a.task, allocdir.TaskLocal)).
		SetAllocDir(a.shared)
	if inContainer {
		b.SetAllocDir(allocdir.SharedAllocContainerPath)
	}
	return b.Build()
}

// serveArtifacts serves the files, and a git repository with the bundle as /bundle.git
// when git is there.
func serveArtifacts(t *testing.T, files map[string][]byte) string {
	t.Helper()
	dir := t.TempDir()
	for name, content := range files {
		must.NoError(t, os.WriteFile(filepath.Join(dir, name), content, 0o644))
	}
	if _, err := exec.LookPath("git"); err == nil {
		makeRepository(t, filepath.Join(dir, "bundle.git"))
	}
	server := httptest.NewServer(http.FileServer(http.Dir(dir)))
	t.Cleanup(server.Close)
	return server.URL
}

// makeRepository makes a bare git repository that a plain file server can serve.
func makeRepository(t *testing.T, dir string) {
	t.Helper()
	work := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = work
		// not the settings of the machine, which could sign commits or run hooks
		cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull)
		output, err := cmd.CombinedOutput()
		must.NoError(t, err, must.Sprintf("git %v: %s", args, output))
	}
	git("init", "--quiet", "--initial-branch=main")
	for name, content := range bundle {
		file := filepath.Join(work, filepath.FromSlash(name))
		must.NoError(t, os.MkdirAll(filepath.Dir(file), 0o755))
		must.NoError(t, os.WriteFile(file, []byte(content), 0o644))
	}
	git("add", ".")
	git("-c", "user.name=test", "-c", "user.email=test@example.com", "commit", "--quiet", "-m", "bundle")
	git("clone", "--quiet", "--bare", work, dir)
	git("--git-dir", dir, "update-server-info")
}

func requireGit(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skipf("Test requires git: %v", err)
	}
}

func sortedNames(files map[string]string) []string {
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func zipOf(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	for _, name := range sortedNames(files) {
		f, err := w.Create(name)
		must.NoError(t, err)
		_, err = f.Write([]byte(files[name]))
		must.NoError(t, err)
	}
	must.NoError(t, w.Close())
	return buf.Bytes()
}

func tarGzOf(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	w := tar.NewWriter(gz)
	for _, name := range sortedNames(files) {
		must.NoError(t, w.WriteHeader(&tar.Header{
			Typeflag: tar.TypeReg,
			Name:     name,
			Mode:     0o644,
			Size:     int64(len(files[name])),
		}))
		_, err := w.Write([]byte(files[name]))
		must.NoError(t, err)
	}
	must.NoError(t, w.Close())
	must.NoError(t, gz.Close())
	return buf.Bytes()
}

// readTree returns the content of the files under dir by their name with slashes, and an
// entry with a slash at the end for each directory without files. The data of git is
// left out.
func readTree(t *testing.T, dir string) map[string]string {
	t.Helper()
	files := map[string]string{}
	must.NoError(t, filepath.WalkDir(dir, func(file string, entry fs.DirEntry, err error) error {
		if err != nil || file == dir {
			return err
		}
		rel, err := filepath.Rel(dir, file)
		if err != nil {
			return err
		}
		name := filepath.ToSlash(rel)
		if entry.IsDir() {
			if entry.Name() == ".git" {
				return filepath.SkipDir
			}
			delete(files, path.Dir(name)+"/")
			files[name+"/"] = ""
			return nil
		}
		content, err := os.ReadFile(file)
		delete(files, path.Dir(name)+"/")
		files[name] = string(content)
		return err
	}))
	return files
}

func TestSandbox_Get(t *testing.T) {
	ci.Parallel(t)

	url := serveArtifacts(t, map[string][]byte{
		"greeting.txt":  []byte("hello"),
		"bundle.zip":    zipOf(t, bundle),
		"bundle.tar.gz": tarGzOf(t, bundle),
	})

	sources := []struct {
		name   string
		source string
		git    bool
		expect map[string]string
		// inExisting are options for a destination that exists
		inExisting map[string]string
	}{
		{name: "file", source: url + "/greeting.txt", expect: map[string]string{"greeting.txt": "hello"}},
		{name: "zip", source: url + "/bundle.zip", expect: bundle},
		{name: "tar.gz", source: url + "/bundle.tar.gz", expect: bundle},
		{name: "git", source: "git::" + url + "/bundle.git", git: true, expect: bundle,
			// the update of an existing directory needs the name of the branch
			inExisting: map[string]string{"ref": "main"}},
	}

	destinations := []struct {
		name        string
		destination string
		inContainer bool
		exists      bool
		dir         func(testAlloc) string
	}{
		{
			name:        "new directory of the task",
			destination: "local/downloads",
			dir:         func(a testAlloc) string { return filepath.Join(a.task, "local", "downloads") },
		},
		{
			name:        "shared directory",
			destination: "../alloc/downloads",
			dir:         func(a testAlloc) string { return filepath.Join(a.shared, "downloads") },
		},
		{
			name:        "variable with a path of the client",
			destination: "${NORCA_ALLOC_DIR}/downloads",
			dir:         func(a testAlloc) string { return filepath.Join(a.shared, "downloads") },
		},
		{
			name:        "variable with a path of the task",
			destination: "${NORCA_ALLOC_DIR}/downloads",
			inContainer: true,
			dir:         func(a testAlloc) string { return filepath.Join(a.shared, "downloads") },
		},
		{
			// the default of a job
			name:        "existing directory of the task",
			destination: "local/",
			exists:      true,
			dir:         func(a testAlloc) string { return filepath.Join(a.task, "local") },
		},
	}

	for _, source := range sources {
		for _, destination := range destinations {
			t.Run(source.name+" to "+destination.name, func(t *testing.T) {
				if source.git {
					requireGit(t)
				}
				alloc := newTestAlloc(t)
				sbox := New(artifactConfig(30*time.Second), testlog.HCLogger(t))

				artifact := &structs.TaskArtifact{
					GetterSource: source.source,
					GetterMode:   structs.GetterModeAny,
					RelativeDest: destination.destination,
				}
				if destination.exists {
					artifact.GetterOptions = source.inExisting
				}
				must.NoError(t, sbox.Get(alloc.env(destination.inContainer), artifact))
				must.Eq(t, source.expect, readTree(t, destination.dir(alloc)))
			})
		}
	}
}

func TestSandbox_Get_checksum(t *testing.T) {
	ci.Parallel(t)

	archive := zipOf(t, bundle)
	url := serveArtifacts(t, map[string][]byte{
		"greeting.txt": []byte("hello"),
		"bundle.zip":   archive,
	})
	sum := func(content []byte) string { return fmt.Sprintf("sha256:%x", sha256.Sum256(content)) }

	get := func(t *testing.T, file, checksum string) (map[string]string, error) {
		alloc := newTestAlloc(t)
		sbox := New(artifactConfig(30*time.Second), testlog.HCLogger(t))
		err := sbox.Get(alloc.env(false), &structs.TaskArtifact{
			GetterSource:  url + "/" + file,
			GetterMode:    structs.GetterModeAny,
			GetterOptions: map[string]string{"checksum": checksum},
			RelativeDest:  "local/",
		})
		return readTree(t, filepath.Join(alloc.task, "local")), err
	}

	t.Run("right for a file", func(t *testing.T) {
		files, err := get(t, "greeting.txt", sum([]byte("hello")))
		must.NoError(t, err)
		must.Eq(t, map[string]string{"greeting.txt": "hello"}, files)
	})
	t.Run("right for an archive", func(t *testing.T) {
		files, err := get(t, "bundle.zip", sum(archive))
		must.NoError(t, err)
		must.Eq(t, bundle, files)
	})
	t.Run("wrong for a file", func(t *testing.T) {
		_, err := get(t, "greeting.txt", sum([]byte("another greeting")))
		must.ErrorContains(t, err, "Checksums did not match")
	})
	t.Run("wrong for an archive", func(t *testing.T) {
		files, err := get(t, "bundle.zip", sum([]byte("another archive")))
		must.ErrorContains(t, err, "Checksums did not match")
		must.MapEmpty(t, files, must.Sprint("the archive was unpacked"))
	})
}

func TestSandbox_Get_archiveLimits(t *testing.T) {
	ci.Parallel(t)

	const (
		maxFiles = 5
		maxBytes = 64 << 10
	)
	inside := map[string]string{
		"a": strings.Repeat("a", maxBytes/4),
		"b": strings.Repeat("b", maxBytes/4),
		"c": strings.Repeat("c", maxBytes/4),
	}
	many := map[string]string{}
	for i := range maxFiles + 2 {
		many[fmt.Sprintf("file%d", i)] = "x"
	}
	// Each file is below the limit, only the sum is not. Packed they are small, and
	// far below the limit of the download.
	large := map[string]string{
		"a": strings.Repeat("a", maxBytes/2),
		"b": strings.Repeat("b", maxBytes/2),
		"c": strings.Repeat("c", maxBytes/2),
	}

	contents := []struct {
		name    string
		files   map[string]string
		refused string
	}{
		{name: "inside", files: inside},
		{name: "many", files: many, refused: "archive contains too many files"},
		{name: "large", files: large, refused: "archive larger than limit"},
	}
	served := map[string][]byte{}
	for _, c := range contents {
		served[c.name+".zip"] = zipOf(t, c.files)
		served[c.name+".tar.gz"] = tarGzOf(t, c.files)
	}
	url := serveArtifacts(t, served)

	for _, kind := range []string{".zip", ".tar.gz"} {
		for _, c := range contents {
			t.Run(c.name+kind, func(t *testing.T) {
				alloc := newTestAlloc(t)
				ac := artifactConfig(30 * time.Second)
				ac.DecompressionLimitFileCount = maxFiles
				ac.DecompressionLimitSize = maxBytes

				err := New(ac, testlog.HCLogger(t)).Get(alloc.env(false), &structs.TaskArtifact{
					GetterSource: url + "/" + c.name + kind,
					GetterMode:   structs.GetterModeAny,
					RelativeDest: "local/",
				})
				files := readTree(t, filepath.Join(alloc.task, "local"))
				if c.refused == "" {
					must.NoError(t, err)
					must.Eq(t, c.files, files)
					return
				}

				must.ErrorContains(t, err, c.refused)
				// It stops before the limit and not when everything is on the disk.
				total := 0
				for _, content := range files {
					total += len(content)
				}
				must.LessEq(t, maxFiles, len(files))
				must.LessEq(t, maxBytes, total)
			})
		}
	}
}
