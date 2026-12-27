// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package backup

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"

	"github.com/bacanoo-io/norca/norca/helper/consulkv"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/version"
	goversion "github.com/hashicorp/go-version"
)

// CheckRestorable returns an error if the Raft state of a backup must not
// be restored into a region: the backup belongs to another region (unless
// allowRegionChange is set; the region references of the jobs are not
// rewritten), or it was taken by a newer Norca version than this one.
func CheckRestorable(record *structs.BackupRecord, region string, allowRegionChange bool) error {
	if record.Region == "" {
		return fmt.Errorf("backup %s does not say of which region it is", record.ID)
	}
	if record.Region != region && !allowRegionChange {
		return fmt.Errorf("backup %s is of region %q, not %q; the region references of its jobs are not rewritten",
			record.ID, record.Region, region)
	}
	return checkBackupVersion(record, version.NorcaVersion)
}

// ErrOtherManifest is returned for a backup with a record whose manifest in the store says
// something else than the record.
var ErrOtherManifest = errors.New("the manifest in the store is not the one of its record")

// ManifestChecksum returns the SHA-256 of the manifest of the backup that is restored from st,
// a destination of record. The labels and the pin are not in it: they change afterwards and say
// nothing about the content. The manifest of a backup that has a record in the region is read
// from dest for it, and must say the same as the record; the record of any other one was made
// from its manifest.
func ManifestChecksum(ctx context.Context, dest Destination, record *structs.BackupRecord, st *structs.BackupDestinationStatus) (string, error) {
	content, err := NewManifest(record, st).signedPart()
	if err != nil {
		return "", err
	}
	if record.ModifyIndex != 0 {
		// The record tells its origin, so no signature is needed.
		found, err := ReadRecord(ctx, dest, record.ID, nil)
		if err != nil {
			return "", fmt.Errorf("failed to read the manifest of backup %s from destination %q: %w", record.ID, dest.Name(), err)
		}
		inStore, err := NewManifest(found, found.Destinations[0]).signedPart()
		if err != nil {
			return "", err
		}
		if !bytes.Equal(inStore, content) {
			return "", fmt.Errorf("backup %s, destination %q: %w", record.ID, dest.Name(), ErrOtherManifest)
		}
	}
	sum := sha256.Sum256(content)
	return hex.EncodeToString(sum[:]), nil
}

// checkBackupVersion returns an error if a backup was taken by a newer Norca
// than server. A pre-release is older than its version.
func checkBackupVersion(record *structs.BackupRecord, server string) error {
	if record.NorcaVersion == "" {
		return fmt.Errorf("backup %s does not say which Norca version took it", record.ID)
	}
	backupVersion, err := goversion.NewVersion(record.NorcaVersion)
	if err != nil {
		return fmt.Errorf("backup %s has an invalid Norca version %q", record.ID, record.NorcaVersion)
	}
	current, err := goversion.NewVersion(server)
	if err != nil {
		return fmt.Errorf("invalid Norca version %q of this server", server)
	}
	if backupVersion.GreaterThan(current) {
		return fmt.Errorf("backup %s was taken by Norca %s and can't be restored by the older Norca %s",
			record.ID, record.NorcaVersion, server)
	}
	return nil
}

// DownloadState decrypts the state object (the Raft snapshot archive) of a
// backup into w. The checksum of the stored object is verified before it
// returns, so a modified or truncated backup is an error, not a partial
// archive. So is an archive of another state than the record says.
func DownloadState(ctx context.Context, dest Destination, record *structs.BackupRecord,
	st *structs.BackupDestinationStatus, ids Identities, w io.Writer) (int64, error) {

	rc, err := OpenObject(ctx, dest, record, st, structs.BackupObjectState, ids)
	if err != nil {
		return 0, err
	}
	defer rc.Close()
	check := newArchiveCheck(record, rc)
	n, err := io.Copy(w, check)
	if cerr := check.finish(); err == nil {
		err = cerr
	}
	if err != nil {
		return n, fmt.Errorf("failed to download the state of backup %s: %w", record.ID, err)
	}
	return n, nil
}

// openOptional opens an object that not every backup has. It returns nil and no error only
// when the backup was taken without it: one that its record names, and that is not in the
// store, is an error, because a restore without it would lose what the backup had.
func openOptional(ctx context.Context, dest Destination, record *structs.BackupRecord,
	st *structs.BackupDestinationStatus, object string, ids Identities) (io.ReadCloser, error) {

	if st.Objects[object] == nil {
		return nil, nil
	}
	rc, err := OpenObject(ctx, dest, record, st, object, ids)
	if err != nil {
		return nil, fmt.Errorf("failed to read the %s object of backup %s: %w", object, record.ID, err)
	}
	return rc, nil
}

// ReadKeys decrypts the keyring object of a backup. It returns nil keys
// and no error if the backup has no keyring.
func ReadKeys(ctx context.Context, dest Destination, record *structs.BackupRecord,
	st *structs.BackupDestinationStatus, ids Identities) ([]*structs.RootKey, error) {

	rc, err := openOptional(ctx, dest, record, st, structs.BackupObjectKeyring, ids)
	if rc == nil || err != nil {
		return nil, err
	}
	defer rc.Close()
	keys, err := DecodeKeyring(rc)
	if err == nil {
		// Read to the end, so the checksum of the object is verified.
		_, err = io.Copy(io.Discard, rc)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to read the keyring of backup %s: %w", record.ID, err)
	}
	return keys, nil
}

// ReadSecretStoreKey decrypts the secret store key object of a backup (the
// key of its secret store core). It returns nil and no error if the backup
// has none: backups taken before Norca wrote it, or without the keyring.
func ReadSecretStoreKey(ctx context.Context, dest Destination, record *structs.BackupRecord,
	st *structs.BackupDestinationStatus, ids Identities) ([]byte, error) {

	rc, err := openOptional(ctx, dest, record, st, structs.BackupObjectSecretStoreKey, ids)
	if rc == nil || err != nil {
		return nil, err
	}
	defer rc.Close()
	key, err := DecodeSecretStoreKey(rc)
	if err != nil {
		return nil, fmt.Errorf("failed to read the secret store key of backup %s: %w", record.ID, err)
	}
	return key, nil
}

// ReadConsulKV reads the export of the Consul KV bucket of a backup; nil
// when the backup has none.
func ReadConsulKV(ctx context.Context, dest Destination, record *structs.BackupRecord,
	st *structs.BackupDestinationStatus, ids Identities) (*consulkv.Export, error) {

	rc, err := openOptional(ctx, dest, record, st, structs.BackupObjectConsulKV, ids)
	if rc == nil || err != nil {
		return nil, err
	}
	defer rc.Close()
	export, err := consulkv.Decode(rc)
	if err == nil {
		// Read to the end, so the checksum of the object is verified: the
		// decoder stops after the JSON value.
		_, err = io.Copy(io.Discard, rc)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to read the Consul KV of backup %s: %w", record.ID, err)
	}
	return export, nil
}

// CheckIdentity verifies that the identities can decrypt a backup on a
// destination, by reading the header of its state object only.
func CheckIdentity(ctx context.Context, dest Destination, record *structs.BackupRecord,
	st *structs.BackupDestinationStatus, ids Identities) error {

	rc, err := OpenObject(ctx, dest, record, st, structs.BackupObjectState, ids)
	if err != nil {
		return err
	}
	return rc.Close()
}
