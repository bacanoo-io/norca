// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package fetch

import (
	"errors"
	"io/fs"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/format/objfile"
	"github.com/go-git/go-git/v5/storage/filesystem"
)

// objectSizer is a storage of git objects that reads the size of one.
type objectSizer interface {
	EncodedObjectSize(h plumbing.Hash) (int64, error)
}

// objectSize is the size of the object h of st, as EncodedObjectSize reads
// it, without the content.
//
// go-git (v5.19.2, still in v5.19.5) leaves the file of a loose object open
// in EncodedObjectSize of a repository on disk: it closes the zlib reader of
// the header, not the file. The descriptor stays open until the garbage
// collector finalizes the file, and on Windows the file cannot be removed
// until then. The header of a loose object of such a repository is read
// here, and its file closed; a packed object, or one of another storage,
// is left to go-git, which closes what it opens for them.
func objectSize(st objectSizer, h plumbing.Hash) (size int64, err error) {
	disk, ok := st.(*filesystem.Storage)
	if !ok {
		return st.EncodedObjectSize(h)
	}

	hex := h.String()
	dir := disk.Filesystem()

	f, err := dir.Open(dir.Join("objects", hex[:2], hex[2:]))
	if errors.Is(err, fs.ErrNotExist) {
		return st.EncodedObjectSize(h)
	}

	if err != nil {
		return 0, err
	}

	defer func() { err = errors.Join(err, f.Close()) }()

	r, err := objfile.NewReader(f)
	if err != nil {
		return 0, err
	}

	defer func() { err = errors.Join(err, r.Close()) }()

	_, size, err = r.Header()
	if err != nil {
		return 0, err
	}

	return size, nil
}
