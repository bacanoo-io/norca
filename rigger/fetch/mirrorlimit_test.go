// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package fetch

import (
	"context"
	"crypto/rand"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-git/go-billy/v5/osfs"
	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/cache"
	"github.com/go-git/go-git/v5/plumbing/format/pktline"
	"github.com/go-git/go-git/v5/plumbing/protocol/packp"
	"github.com/go-git/go-git/v5/plumbing/transport"
	"github.com/go-git/go-git/v5/plumbing/transport/server"
	"github.com/go-git/go-git/v5/storage/filesystem"
)

// The history of a repository is what its mirror holds, and it was written
// without a bound: a repository made to fill a disk filled it in the clone,
// before any tree was extracted. What one clone or one fetch writes into a
// mirror is bounded by MirrorBytes; a clone past it leaves no mirror, a
// fetch past it leaves the mirror as it was, and the error names the
// setting of the host.
func TestFetcher_MirrorBytes(t *testing.T) {
	t.Parallel()

	const (
		kib     = 1 << 10
		setting = "rigger.fetch_mirror_max_bytes"
		remote  = "registry.invalid/acme/big"
	)

	// Random bytes do not pack smaller than they are.
	src, first := repoOf(t, map[string][]byte{"metadata.hcl": []byte("module {}\n"), "history.bin": randomBytes(t, 256*kib)})

	// Over HTTP, as a mirror is made: the file transport of go-git waits
	// for its git-upload-pack when the client stops reading, and a mirror
	// is never made of a local repository (localPath).
	url := servedOverHTTP(t, src)

	ctx := context.Background()
	f := New(t.TempDir())
	f.SetLimits(Limits{MirrorBytes: 64 * kib, Settings: LimitSettings{MirrorBytes: setting}})

	dir := f.mirrorDir(remote)

	_, err := f.updateMirror(ctx, url, dir, nil)
	if !errors.Is(err, ErrMirrorTooLarge) || !strings.Contains(err.Error(), "(the setting "+setting+")") {
		t.Fatalf("a clone past the bound = %v, want ErrMirrorTooLarge naming %s", err, setting)
	}

	if _, statErr := os.Stat(dir); !errors.Is(statErr, os.ErrNotExist) {
		t.Errorf("a clone past the bound left the mirror %s: %v", dir, statErr)
	}

	if left, _ := filepath.Glob(dir + ".tmp-*"); len(left) > 0 {
		t.Errorf("a clone past the bound left %v", left)
	}

	// Within the bound, the clone is the mirror.
	f.SetLimits(Limits{MirrorBytes: 1 << 20, Settings: LimitSettings{MirrorBytes: setting}})

	r, err := f.updateMirror(ctx, url, dir, nil)
	if err != nil {
		t.Fatalf("a clone within the bound: %v", err)
	}

	if _, err := r.CommitObject(hashOf(t, first)); err != nil {
		t.Errorf("the mirror lacks the commit: %v", err)
	}

	// A fetch counts what it writes, not the mirror: one past the bound
	// leaves the mirror as it was, without a pack written half.
	second := commitFile(t, src, "history2.bin", randomBytes(t, 256*kib))

	f.SetLimits(Limits{MirrorBytes: 64 * kib, Settings: LimitSettings{MirrorBytes: setting}})

	if _, err := f.updateMirror(ctx, url, dir, nil); !errors.Is(err, ErrMirrorTooLarge) {
		t.Fatalf("a fetch past the bound = %v, want ErrMirrorTooLarge", err)
	}

	if left, _ := filepath.Glob(filepath.Join(dir, "objects", "pack", "tmp_pack_*")); len(left) > 0 {
		t.Errorf("a fetch past the bound left %v", left)
	}

	m, err := git.PlainOpen(dir)
	if err != nil {
		t.Fatalf("the mirror after a fetch past the bound: %v", err)
	}

	if _, err := m.CommitObject(hashOf(t, second)); err == nil {
		t.Error("a fetch past the bound wrote its commit")
	}

	// A fetch within the bound takes the new commit.
	f.SetLimits(Limits{MirrorBytes: 1 << 20})

	r, err = f.updateMirror(ctx, url, dir, nil)
	if err != nil {
		t.Fatalf("a fetch within the bound: %v", err)
	}

	if _, err := r.CommitObject(hashOf(t, second)); err != nil {
		t.Errorf("a fetch within the bound lacks the commit: %v", err)
	}
}

// An error of a limit passed names the setting of the host that raises it,
// when the host named one; the rigger program names none.
func TestTreeBudget_NamesTheSetting(t *testing.T) {
	t.Parallel()

	settings := LimitSettings{TreeBytes: "tree_setting", FileBytes: "file_setting", TreeFiles: "files_setting"}

	tests := []struct {
		name     string
		limits   Limits
		size     int64
		expected string
	}{
		{
			name: "a file", limits: Limits{TreeBytes: 100, FileBytes: 10, TreeFiles: 10, Settings: settings}, size: 11,
			expected: "more than 10 (the setting file_setting)",
		},
		{
			name: "the tree", limits: Limits{TreeBytes: 10, FileBytes: 100, TreeFiles: 10, Settings: settings}, size: 11,
			expected: "more than 10 bytes (the setting tree_setting)",
		},
		{
			name: "the files", limits: Limits{TreeBytes: 100, FileBytes: 100, TreeFiles: 0, Settings: settings}, size: 1,
			expected: "more than 0 files (the setting files_setting)",
		},
		{
			name: "no setting", limits: Limits{TreeBytes: 10, FileBytes: 100, TreeFiles: 10}, size: 11,
			expected: "more than 10 bytes",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			b := &treeBudget{limits: tt.limits}

			err := b.file("file.bin", tt.size)
			if !errors.Is(err, ErrTreeTooLarge) || !strings.HasSuffix(err.Error(), tt.expected) {
				t.Errorf("file() = %v, want ErrTreeTooLarge ending in %q", err, tt.expected)
			}
		})
	}
}

// commitFile commits the file name with data to the repository in dir and
// returns the commit.
func commitFile(t *testing.T, dir, name string, data []byte) string {
	t.Helper()

	r, err := git.PlainOpen(dir)
	if err != nil {
		t.Fatal(err)
	}

	wt, err := r.Worktree()
	if err != nil {
		t.Fatal(err)
	}

	write(t, filepath.Join(dir, name), string(data))

	if _, err := wt.Add(name); err != nil {
		t.Fatal(err)
	}

	h, err := wt.Commit("add "+name, &git.CommitOptions{Author: testAuthor()})
	if err != nil {
		t.Fatal(err)
	}

	return h.String()
}

func hashOf(t *testing.T, commit string) plumbing.Hash {
	t.Helper()

	if !plumbing.IsHash(commit) {
		t.Fatalf("%s is no hash", commit)
	}

	return plumbing.NewHash(commit)
}

// servedOverHTTP serves the repository in dir over the smart HTTP protocol
// of git (upload-pack only) and returns its URL.
func servedOverHTTP(t *testing.T, dir string) string {
	t.Helper()

	ep, err := transport.NewEndpoint("http://test.invalid/repo")
	if err != nil {
		t.Fatal(err)
	}

	storage := filesystem.NewStorage(osfs.New(filepath.Join(dir, ".git")), cache.NewObjectLRUDefault())
	srv := server.NewServer(server.MapLoader{ep.String(): storage})

	h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s, err := srv.NewUploadPackSession(ep, nil)
		if err != nil {
			t.Logf("test server: %v", err)
			http.Error(w, err.Error(), http.StatusInternalServerError)

			return
		}
		defer s.Close() //nolint:errcheck // a test server

		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/info/refs"):
			refs, err := s.AdvertisedReferencesContext(r.Context())
			if err != nil {
				t.Logf("test server: %v", err)
				http.Error(w, err.Error(), http.StatusInternalServerError)

				return
			}

			refs.Prefix = [][]byte{[]byte("# service=git-upload-pack"), pktline.Flush}

			w.Header().Set("Content-Type", "application/x-git-upload-pack-advertisement")
			_ = refs.Encode(w)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/git-upload-pack"):
			req := packp.NewUploadPackRequest()
			if err := req.Decode(r.Body); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)

				return
			}

			resp, err := s.UploadPack(r.Context(), req)
			if err != nil {
				t.Logf("test server: %v", err)
				http.Error(w, err.Error(), http.StatusInternalServerError)

				return
			}
			defer resp.Close() //nolint:errcheck // a test server

			w.Header().Set("Content-Type", "application/x-git-upload-pack-result")
			_ = resp.Encode(w)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(h.Close)

	return h.URL + "/repo"
}

func randomBytes(t *testing.T, n int) []byte {
	t.Helper()

	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}

	return b
}
