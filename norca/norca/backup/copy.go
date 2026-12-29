// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package backup

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/bacanoo-io/norca/norca/norca/admission"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// maxHeldSize is the largest manifest, and the largest signature, that is read.
const maxHeldSize = 2 << 20

// CopyOptions says which backup CopyToDirectory copies, where to, and what it checks.
type CopyOptions struct {
	// ID of the backup; empty copies the latest one.
	ID string

	// Dir gets the copy: a directory that is empty, or one that is not there yet.
	Dir string

	// Region is the one that the backup must be of.
	Region string

	// Trusted are the keys of which one must have signed the backup; without any its origin
	// is not checked.
	Trusted []*admission.TrustedKey

	// Identities open the backup.
	Identities Identities

	// ReadState reads the decrypted snapshot archive of the state. An error refuses the backup.
	ReadState func(archive io.Reader) error
}

// Copied is a backup that CopyToDirectory copied.
type Copied struct {
	Record *structs.BackupRecord

	// SignatureErr says why the copy has no signature although the store may have one. It is nil
	// when the signature is in the copy, or when the store says that there is none.
	SignatureErr error
}

// CopyToDirectory copies a whole backup into a directory, encrypted as it is, and checks it. The
// directory has the layout of a destination without a prefix, with this backup as its latest one.
// The objects are checked as they are in the copy, so what a restore reads from there is what was
// checked. No server is needed, and nothing decrypted is written.
//
// The manifest is the last file: without it there is no backup, so a copy that is not complete,
// or not checked, is none. After an error the directory is as it was before, or the error says
// that something is left.
func CopyToDirectory(ctx context.Context, from Destination, opts *CopyOptions) (*Copied, error) {
	dir, err := filepath.Abs(opts.Dir)
	if err == nil {
		err = checkEmpty(dir)
	}
	if err != nil {
		return nil, fmt.Errorf("can't copy a backup into %s: %w", opts.Dir, err)
	}
	to, err := newDirDestination(&DestinationConfig{Name: "copy", Path: dir, Prefix: "/"}, "")
	if err != nil {
		return nil, err
	}

	id := opts.ID
	if id == "" {
		if id, err = ReadLatest(ctx, from); err != nil {
			return nil, fmt.Errorf("failed to read which backup is the latest: %w", err)
		}
	}
	store := &heldDestination{Destination: from, held: make(map[string][]byte)}
	record, err := ReadRecord(ctx, store, id, opts.Trusted)
	if errors.Is(err, ErrNotFound) {
		return nil, fmt.Errorf("backup %s not found: %w", id, err)
	}
	if err != nil {
		return nil, err
	}
	if err := CheckRestorable(record, opts.Region, false); err != nil {
		return nil, err
	}
	for name, obj := range record.Destinations[0].Objects {
		if obj.SHA256 == "" || obj.Size <= 0 {
			return nil, fmt.Errorf("the manifest of backup %s does not say the checksum and the size of its %s object", id, name)
		}
	}
	// Before the download, which can take long.
	copied := &Copied{Record: record}
	if _, err := store.Get(ctx, path.Join(record.Path, SignatureKey)); err != nil && !errors.Is(err, ErrNotFound) {
		// No trusted keys, or ReadRecord had failed: nobody asks who signed the backup. S3 does
		// not say that a file is missing to a login that can't list the bucket, but refuses it.
		if ctx.Err() != nil {
			return nil, err
		}
		copied.SignatureErr = err
	}
	if err := CheckIdentity(ctx, store, record, record.Destinations[0], opts.Identities); err != nil {
		return nil, err
	}
	if err := writeCopy(ctx, store, to, record, opts); err != nil {
		return nil, err
	}
	return copied, nil
}

// checkEmpty returns an error unless there is an empty directory that others can't change, or none
// yet in a directory that exists.
func checkEmpty(dir string) error {
	info, err := os.Stat(dir)
	isNew := errors.Is(err, fs.ErrNotExist)
	if isNew {
		dir = filepath.Dir(dir)
		info, err = os.Stat(dir)
	}
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("%s is not a directory", dir)
	}
	if isNew {
		return nil
	}
	if err := checkOnlyOurs(dir, info, os.Geteuid()); err != nil {
		return err
	}
	return checkNothingBut(dir, "")
}

// checkNothingBut returns an error if there is something in a directory besides one name.
func checkNothingBut(dir, name string) error {
	entries, err := os.ReadDir(dir)
	for _, e := range entries {
		if e.Name() != name {
			return fmt.Errorf("it must be new or empty, but it has %q", e.Name())
		}
	}
	return err
}

// writeCopy writes the files of a backup and checks them. It removes what it made if there is an
// error.
func writeCopy(ctx context.Context, from *heldDestination, to *dirDestination, record *structs.BackupRecord, opts *CopyOptions) (err error) {
	var undo []func() error
	defer func() {
		if err == nil {
			return
		}
		if uerr := undoCopy(ctx, to, undo); uerr != nil {
			err = fmt.Errorf("%w; delete %s before the next run, as not everything in it could be removed: %w", err, to.root, uerr)
		}
	}()

	// The first two directories are made here and not by the first file, so they are private. And
	// of two runs with the same directory one ends here, before it writes anything: the one that
	// can't make the directory of the year, or that finds another year beside its own.
	year, _, _ := strings.Cut(record.Path, "/")
	yearDir := filepath.Join(to.root, year)
	err = mkdirPrivate(to.root)
	if err == nil {
		undo = append(undo, func() error {
			err := os.Remove(to.root)
			if entries, _ := os.ReadDir(to.root); len(entries) > 0 {
				return nil // of somebody else: what is left of this run has an error of its own
			}
			return err
		})
	}
	if err == nil || errors.Is(err, fs.ErrExist) {
		err = mkdirPrivate(yearDir)
	}
	if err != nil {
		return fmt.Errorf("can't copy a backup into %s: %w", to.root, err)
	}
	undo = append(undo, func() error { return os.RemoveAll(yearDir) })
	if err := checkNothingBut(to.root, year); err != nil {
		return fmt.Errorf("can't copy a backup into %s: %w", to.root, err)
	}

	st := record.Destinations[0]
	for _, name := range slices.Sorted(maps.Keys(st.Objects)) {
		if err := copyObject(ctx, from, to, path.Join(record.Path, st.Objects[name].Key), st.Objects[name].Size); err != nil {
			return err
		}
	}
	if err := checkCopy(ctx, to, record, opts); err != nil {
		return fmt.Errorf("failed to check the copy: %w", err)
	}

	if sig, ok := from.held[SignatureKey]; ok {
		if err := to.Put(ctx, path.Join(record.Path, SignatureKey), bytes.NewReader(sig), int64(len(sig)), ""); err != nil {
			return err
		}
	}
	undo = append(undo, func() error { return os.RemoveAll(filepath.Join(to.root, LatestKey)) })
	if err := putLatest(ctx, to, record); err != nil {
		return err
	}
	manifest := from.held[ManifestKey]
	return to.Put(ctx, path.Join(record.Path, ManifestKey), bytes.NewReader(manifest), int64(len(manifest)), "")
}

// removeTime is how long the removal of a copy is tried on Windows.
const removeTime = 3 * time.Second

// undoCopy calls the functions that remove what a copy has made, the last one first. It returns
// the first error.
func undoCopy(ctx context.Context, to *dirDestination, undo []func() error) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer cancel()
	to.settle(ctx)
	return to.do(ctx, func() error {
		var first error
		start := time.Now()
		for _, f := range slices.Backward(undo) {
			err := f()
			// Windows refuses it while another program reads a file, as a virus scanner does
			// with new ones.
			for err != nil && runtime.GOOS == "windows" && time.Since(start) < removeTime {
				time.Sleep(50 * time.Millisecond)
				err = f()
			}
			if first == nil {
				first = err
			}
		}
		return first
	})
}

// copyObject copies an object as it is. An error of the store is returned as one, and not as one of
// the copy that could not be written.
func copyObject(ctx context.Context, from, to Destination, key string, size int64) error {
	rc, err := from.Get(ctx, key)
	if err != nil {
		return err
	}
	defer rc.Close()
	r := &objectReader{r: rc, size: size, left: size, failed: make(chan error, 1)}
	err = to.Put(ctx, key, r, size, "")
	select {
	case rerr := <-r.failed:
		return fmt.Errorf("failed to read %s: %w", from.Location(key), rerr)
	default:
		return err
	}
}

// objectReader reads an object from a store. It fails when that does not have the size that the
// manifest says, so the store can't write more than that to the disk.
type objectReader struct {
	r          io.Reader
	size, left int64

	// failed gets the first error. A channel, because a write that hangs goes on reading after
	// Put has returned.
	failed chan error
}

func (r *objectReader) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	r.left -= int64(n)
	if r.left < 0 {
		err = fmt.Errorf("it is larger than the %d bytes that the manifest says", r.size)
	} else if err == io.EOF && r.left > 0 {
		err = fmt.Errorf("it ends before the %d bytes that the manifest says", r.size)
	}
	if err != nil && err != io.EOF {
		select {
		case r.failed <- err:
		default:
		}
	}
	return n, err
}

// checkCopy reads every object of a copy as a restore does, which also compares its checksum. The
// four objects are all that a manifest can name.
func checkCopy(ctx context.Context, copied Destination, record *structs.BackupRecord, opts *CopyOptions) error {
	st := record.Destinations[0]
	if _, err := ReadKeys(ctx, copied, record, st, opts.Identities); err != nil {
		return err
	}
	key, err := ReadSecretStoreKey(ctx, copied, record, st, opts.Identities)
	if err != nil {
		return err
	}
	clear(key)
	if _, err := ReadConsulKV(ctx, copied, record, st, opts.Identities); err != nil {
		return err
	}

	r, w := io.Pipe()
	downloaded := make(chan error, 1)
	go func() {
		_, err := DownloadState(ctx, copied, record, st, opts.Identities, w)
		w.CloseWithError(err)
		downloaded <- err
	}()
	err = opts.ReadState(r)
	// To the end, whatever was read: only then the checksum is compared. An error of the state
	// comes first, as the reader fails after it too.
	_, _ = io.Copy(io.Discard, r)
	if derr := <-downloaded; derr != nil {
		return derr
	}
	if err != nil {
		return fmt.Errorf("failed to read the state of backup %s: %w", record.ID, err)
	}
	return nil
}

// heldDestination keeps the manifest and the signature of a backup from the first read on, by
// their names. So the ones that were checked are the ones that are copied.
type heldDestination struct {
	Destination
	held map[string][]byte
}

func (d *heldDestination) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	name := path.Base(key)
	if name != ManifestKey && name != SignatureKey {
		return d.Destination.Get(ctx, key)
	}
	content, ok := d.held[name]
	if !ok {
		rc, err := d.Destination.Get(ctx, key)
		if err != nil {
			return nil, err
		}
		defer rc.Close()
		if content, err = io.ReadAll(io.LimitReader(rc, maxHeldSize+1)); err != nil {
			return nil, fmt.Errorf("failed to read %s: %w", d.Location(key), err)
		}
		if len(content) > maxHeldSize {
			return nil, fmt.Errorf("%s is too large", d.Location(key))
		}
		d.held[name] = content
	}
	return io.NopCloser(bytes.NewReader(content)), nil
}
