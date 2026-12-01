// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package command

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/bacanoo-io/norca/rigger/oci"
	"github.com/bacanoo-io/norca/rigger/oci/ocitest"
)

// greeterModule is the metadata of the greeter 1.0.0.
const greeterModule = "module {\n  name    = \"greeter\"\n  version = \"1.0.0\"\n}\n"

// pushedFiles returns the files of the layer a tag of an OCI repository
// holds, by name.
func pushedFiles(t *testing.T, repository, tag string) map[string]string {
	t.Helper()

	c := oci.NewClient()

	m, _, err := c.Resolve(t.Context(), repository, tag)
	if err != nil {
		t.Fatal(err)
	}

	layer, err := c.Blob(t.Context(), repository, m.Layers[0].Digest)
	if err != nil {
		t.Fatal(err)
	}

	gz, err := gzip.NewReader(bytes.NewReader(layer))
	if err != nil {
		t.Fatal(err)
	}

	files := map[string]string{}
	tr := tar.NewReader(gz)

	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return files
		}

		if err != nil {
			t.Fatal(err)
		}

		data, err := io.ReadAll(tr)
		if err != nil {
			t.Fatal(err)
		}

		files[h.Name] = string(data)
	}
}

// A tag is never moved (design 7.2): a second publish of a version with
// other content is refused, the same content again changes nothing.
func TestRun_OCIPublishTagNeverMoved(t *testing.T) {
	registry := ocitest.New()
	defer registry.Close()

	t.Setenv("RIGGER_CACHE_DIR", t.TempDir())

	module := writeTree(t, map[string]string{metadataFile: greeterModule})
	to := "oci://" + registry.Host() + "/rigger/greeter"

	riggerRun(t, exitOK, []string{"published greeter 1.0.0"}, "module", "publish", module, "-to", to)
	riggerRun(t, exitOK, []string{"greeter 1.0.0 is published at " + to + ":1.0.0 already"}, "module", "publish", module, "-to", to)

	writeFile(t, filepath.Join(module, "README.md"), "changed\n")
	riggerRunErr(t, "a tag is never moved", "module", "publish", module, "-to", to)

	if _, ok := pushedFiles(t, registry.Host()+"/rigger/greeter", bundledVersion)["README.md"]; ok {
		t.Error("the tag 1.0.0 was moved to the changed module")
	}
}

// A module that does not validate is not published.
func TestRun_OCIPublishValidates(t *testing.T) {
	registry := ocitest.New()
	defer registry.Close()

	t.Setenv("RIGGER_CACHE_DIR", t.TempDir())

	module := writeTree(t, map[string]string{
		metadataFile:  greeterModule,
		"outputs.hcl": "output \"x\" {\n  value = var.missing\n}\n",
	})
	to := "oci://" + registry.Host() + "/rigger/greeter"

	riggerRunErr(t, "var.missing", "module", "publish", module, "-to", to)

	if _, _, err := oci.NewClient().Resolve(t.Context(), registry.Host()+"/rigger/greeter", bundledVersion); !errors.Is(err, oci.ErrNotFound) {
		t.Errorf("Resolve() = %v, want ErrNotFound: a module that does not validate was pushed", err)
	}
}

// A publish to OCI signs nothing: --key with --to is refused, not ignored.
func TestRun_OCIPublishKeyRefused(t *testing.T) {
	t.Parallel()

	module := writeTree(t, map[string]string{metadataFile: greeterModule})

	riggerRunErr(t, "--key", "module", "publish", module, "-to", "oci://localhost:1/rigger/greeter", "-key", "release.key")
}

// Inside a repository what is published is the commit of HEAD, as the git
// way publishes it: not the files on disk, which git may have otherwise
// (core.autocrlf), and not with changes that are not committed.
func TestRun_OCIPublishCommit(t *testing.T) {
	registry := ocitest.New()
	defer registry.Close()

	t.Setenv("RIGGER_CACHE_DIR", t.TempDir())

	repo := greeterRepo(t, bundledVersion)
	module := filepath.Join(repo, "modules", "greeter")
	to := "oci://" + registry.Host() + "/rigger/greeter"

	writeFile(t, filepath.Join(module, "variables.hcl"), "variable \"text\" {\n  default = \"changed\"\n}\n")
	riggerRunErr(t, notCommitted, "module", "publish", module, "-to", to)
	gitIn(t, repo, "checkout", "--", ".")

	checkedOutWithCRLF(t, repo, "modules/greeter")
	riggerRun(t, exitOK, []string{"published greeter 1.0.0 to " + to}, "module", "publish", module, "-to", to)

	files := pushedFiles(t, registry.Host()+"/rigger/greeter", bundledVersion)

	meta, ok := files["modules/greeter/"+metadataFile]
	if !ok || strings.Contains(meta, "\r") {
		t.Errorf("the layer holds %q of the metadata, want the committed file with LF (layer: %v)", meta, files)
	}
}

// A module in no git repository is published from its files on disk,
// whatever language git speaks and also without git; a module in a
// repository is published from them too when git is missing, with a
// warning that it is not the commit (review 2026-12-01 round 2 C1).
func TestRun_OCIPublishWithoutRepository(t *testing.T) {
	registry := ocitest.New()
	defer registry.Close()

	t.Setenv("RIGGER_CACHE_DIR", t.TempDir())

	outside := writeTree(t, map[string]string{metadataFile: greeterModule})
	inside := filepath.Join(greeterRepo(t, bundledVersion), "modules", "greeter")
	noGit := func(t *testing.T) {
		t.Helper()
		t.Setenv("PATH", t.TempDir())
	}

	tests := []struct {
		name   string
		module string
		path   func(t *testing.T)
		// warns is set when the publish says that the files on disk are
		// published, not the commit.
		warns bool
	}{
		{name: "git in another language", module: outside, path: fakeGit},
		{name: "no git", module: outside, path: noGit},
		{name: "no git in a repository", module: inside, path: noGit, warns: true},
	}

	//nolint:paralleltest // the subtests set the PATH (t.Setenv)
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.path(t)

			to := "oci://" + registry.Host() + "/rigger/greeter" + strconv.Itoa(i)

			code, stdout, stderr := riggerRunAll(t, "module", "publish", tt.module, "-to", to)
			if code != exitOK || !strings.Contains(stdout, "published greeter 1.0.0 to "+to) {
				t.Fatalf("publish = %d, want the module published\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
			}

			if warned := strings.Contains(stderr, "not the commit"); warned != tt.warns {
				t.Errorf("stderr %q: warned %v, want %v", stderr, warned, tt.warns)
			}
		})
	}
}

// A bundle carries the modules of git sources and the global registry; a
// module of an OCI registry it can't carry is not left out without a word:
// bundle create fails and names the release (an install from the bundle
// would fail at it).
func TestRun_BundleCreate_OCIRelease(t *testing.T) {
	registry := ocitest.New()
	defer registry.Close()

	t.Setenv("RIGGER_CACHE_DIR", t.TempDir())

	module := writeTree(t, map[string]string{metadataFile: greeterModule})
	to := "oci://" + registry.Host() + "/rigger/greeter"

	riggerRun(t, exitOK, []string{"published greeter 1.0.0"}, "module", "publish", module, "-to", to)

	dir := writeTree(t, map[string]string{stackFile: "rigger {\n  name = \"oci\"\n}\n\nmodule \"hello\" {\n  source = \"" + to + "\"\n}\n"})
	riggerRun(t, exitOK, []string{wroteLock}, "stack", "sync", dir)

	out := filepath.Join(t.TempDir(), "oci.riggerbundle")
	riggerRunErr(t, `"hello" (`+to+`)`, "bundle", "create", dir, "-o", out)

	if _, err := os.Stat(out); err == nil {
		t.Error("a bundle without the module of the release hello was written")
	}
}

// Some registries answer a read of a repository that is not there yet with
// 401 or 403 (denied), not 404: the first publish to it is pushed, and the
// push says whether it may be (review 2026-12-01 round 2 C7).
func TestRun_OCIPublishFirstWhereReadsAreDenied(t *testing.T) {
	registry := ocitest.New()
	defer registry.Close()

	t.Setenv("RIGGER_CACHE_DIR", t.TempDir())

	module := writeTree(t, map[string]string{metadataFile: greeterModule})

	//nolint:paralleltest // the subtests share the cache of the program (t.Setenv)
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var pushed atomic.Bool

			// A registry in front of the one of the test that denies the
			// read of a manifest with a token until one was pushed.
			front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				manifest := strings.Contains(r.URL.Path, "/manifests/")

				switch {
				case manifest && r.Method == http.MethodPut:
					pushed.Store(true)
				case manifest && r.Header.Get("Authorization") != "" && !pushed.Load():
					w.WriteHeader(status)
					_, _ = io.WriteString(w, `{"errors": [{"code": "DENIED", "message": "requested access to the resource is denied"}]}`)

					return
				}

				registry.Config.Handler.ServeHTTP(w, r)
			}))
			defer front.Close()

			to := "oci://" + strings.TrimPrefix(front.URL, "http://") + "/rigger/greeter"
			riggerRun(t, exitOK, []string{"published greeter 1.0.0 to " + to}, "module", "publish", module, "-to", to)
		})
	}
}
