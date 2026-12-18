// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package fetch

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/storage/memory"
)

const objectSizeTag = "v1.0.0"

// sizedBlob is the content of the file of the repositories of the tests
// of objectSize, and its blob.
var (
	sizedBlob     = "the content of a file\n"
	sizedBlobHash = plumbing.ComputeHash(plumbing.BlobObject, []byte(sizedBlob))
)

// openedByThisProcess reports whether this process still holds the file p
// open. On Windows a file held open cannot be removed, so p is removed; on
// Linux /proc/self/fd links to it. Elsewhere the test is skipped.
func openedByThisProcess(t *testing.T, p string) bool {
	t.Helper()

	switch runtime.GOOS {
	case "windows":
		if err := os.Chmod(p, 0o600); err != nil {
			t.Fatal(err)
		}

		err := os.Remove(p)

		return err != nil && !errors.Is(err, os.ErrNotExist)
	case "linux":
		fds, err := os.ReadDir("/proc/self/fd")
		if err != nil {
			t.Fatal(err)
		}

		for _, fd := range fds {
			if target, err := os.Readlink(filepath.Join("/proc/self/fd", fd.Name())); err == nil && target == p {
				return true
			}
		}

		return false
	default:
		t.Skipf("cannot tell the open files of a process on %s", runtime.GOOS)

		return false
	}
}

// The size of a loose object is read from its header, and its file is
// closed after: go-git's EncodedObjectSize leaves it open, which kept the
// temporary directory of TestCommitFS from being removed on Windows.
func TestObjectSize_LooseObjectClosed(t *testing.T) {
	t.Parallel()

	repo := repoOnDisk(t, map[string]string{"file.txt": sizedBlob}, objectSizeTag)

	r, err := git.PlainOpen(repo)
	if err != nil {
		t.Fatal(err)
	}

	hex := sizedBlobHash.String()

	loose, err := filepath.Abs(filepath.Join(repo, "objects", hex[:2], hex[2:]))
	if err != nil {
		t.Fatal(err)
	}

	if _, err := os.Stat(loose); err != nil {
		t.Fatalf("the blob is not a loose object: %v", err)
	}

	size, err := objectSize(r.Storer, sizedBlobHash)
	if err != nil {
		t.Fatalf("objectSize() error = %v", err)
	}

	if size != int64(len(sizedBlob)) {
		t.Errorf("objectSize() = %d, want %d", size, len(sizedBlob))
	}

	if openedByThisProcess(t, loose) {
		t.Errorf("the file of the loose object %s is still open", loose)
	}
}

// A packed object, and an object of a storage that is not on disk, have the
// size go-git reads; an object that is not there is ErrObjectNotFound.
func TestObjectSize_PackedAndInMemory(t *testing.T) {
	t.Parallel()

	repo := repoOnDisk(t, map[string]string{"file.txt": sizedBlob}, objectSizeTag)

	r, err := git.PlainOpen(repo)
	if err != nil {
		t.Fatal(err)
	}

	if err := r.RepackObjects(&git.RepackConfig{}); err != nil {
		t.Fatal(err)
	}

	hex := sizedBlobHash.String()
	if _, err := os.Stat(filepath.Join(repo, "objects", hex[:2], hex[2:])); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the blob is still a loose object after the repack: %v", err)
	}

	r, err = git.PlainOpen(repo)
	if err != nil {
		t.Fatal(err)
	}

	mem := memory.NewStorage()
	obj := mem.NewEncodedObject()
	obj.SetType(plumbing.BlobObject)

	w, err := obj.Writer()
	if err != nil {
		t.Fatal(err)
	}

	if _, err := w.Write([]byte(sizedBlob)); err != nil {
		t.Fatal(err)
	}

	if err := w.Close(); err != nil {
		t.Fatal(err)
	}

	if _, err := mem.SetEncodedObject(obj); err != nil {
		t.Fatal(err)
	}

	for name, st := range map[string]interface {
		EncodedObjectSize(plumbing.Hash) (int64, error)
	}{"packed": r.Storer, "in memory": mem} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			size, err := objectSize(st, sizedBlobHash)
			if err != nil || size != int64(len(sizedBlob)) {
				t.Errorf("objectSize() = %d, %v, want %d", size, err, len(sizedBlob))
			}

			missing := plumbing.ComputeHash(plumbing.BlobObject, []byte("not there"))
			if _, err := objectSize(st, missing); !errors.Is(err, plumbing.ErrObjectNotFound) {
				t.Errorf("objectSize() of a missing object error = %v, want %v", err, plumbing.ErrObjectNotFound)
			}
		})
	}
}
