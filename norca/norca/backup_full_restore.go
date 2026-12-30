// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/backup"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/hashicorp/go-memdb"
	metrics "github.com/hashicorp/go-metrics"
)

// maxStoredPreviewObjects bounds the changed objects kept in the restore
// record of a full restore; the response of the request has them all.
const maxStoredPreviewObjects = 250

// Changes of an object in the preview of a full restore.
const (
	fullRestoreRemoved  = "removed"
	fullRestoreRestored = "restored"
	fullRestoreReverted = "reverted"
)

// fullRestoreIdentity checks that the caller may request, approve or reject
// a full restore, and returns its identity and token name. A full restore
// needs a management token, and ACLs must be enabled: the two people of the
// two-person approval are told apart by their tokens.
func (b *Backup) fullRestoreIdentity(args structs.RequestWithIdentity) (string, string, error) {
	if !b.srv.config.ACLEnabled {
		return "", "", structs.NewErrRPCCodedf(http.StatusBadRequest,
			"a full restore needs ACLs enabled: two different management tokens request and approve it")
	}
	aclObj, err := b.srv.ResolveACL(args)
	if err != nil {
		return "", "", err
	}
	if aclObj == nil || !aclObj.IsManagement() {
		return "", "", structs.ErrPermissionDenied
	}
	identity := args.GetIdentity()
	token := identity.GetACLToken()
	if token == nil || token == structs.LeaderACLToken || token.AccessorID == "" {
		return "", "", structs.ErrPermissionDenied
	}
	return identity.String(), token.Name, nil
}

// checkFullRestore returns an error if the backup can't replace the state
// of this region.
func (b *Backup) checkFullRestore(record *structs.BackupRecord) error {
	if err := backup.CheckRestorable(record, b.srv.Region(), false); err != nil {
		return structs.NewErrRPCCodedf(http.StatusBadRequest, "%v", err)
	}
	return nil
}

// manifestError returns the coded error of a manifest that can't be compared.
func manifestError(err error) error {
	code := http.StatusBadRequest
	switch {
	case errors.Is(err, backup.ErrOtherManifest):
		code = http.StatusConflict
	case errors.Is(err, backup.ErrNotFound):
		code = http.StatusNotFound
	}
	return structs.NewErrRPCCodedf(code, "%v", err)
}

// requestFullRestore previews a full restore, or with a confirmation creates
// the pending request that a second administrator approves.
func (b *Backup) requestFullRestore(args *structs.BackupRestoreRequest, reply *structs.BackupRestoreResponse) error {
	identity, tokenName, err := b.fullRestoreIdentity(args)
	if err != nil {
		return err
	}
	if len(args.Items) > 0 {
		return structs.NewErrRPCCodedf(http.StatusBadRequest, "a full restore takes no items")
	}

	ctx, cancel := b.backupContext()
	defer cancel()
	loaded, err := b.load(ctx, args.ID, args.Destination, args.AgeIdentity)
	if err != nil {
		return err
	}
	if err := b.checkFullRestore(loaded.Record); err != nil {
		return err
	}
	dest, st, err := b.srv.backup.ReadDestination(loaded.Record, loaded.Destination)
	if err != nil {
		return structs.NewErrRPCCodedf(http.StatusBadRequest, "%v", err)
	}
	checksum, err := backup.ManifestChecksum(ctx, dest, loaded.Record, st)
	if err != nil {
		return manifestError(err)
	}
	preview, err := b.fullRestorePreview(loaded)
	if err != nil {
		return err
	}
	if args.DryRun {
		reply.Preview = preview
		return nil
	}
	if args.Confirm != b.srv.Region() {
		return structs.NewErrRPCCodedf(http.StatusBadRequest,
			"confirm a full restore with the name of the region (%q)", b.srv.Region())
	}

	if !b.srv.backup.TryLockRestore() {
		return structs.NewErrRPCCodedf(http.StatusConflict, "a full restore is in progress")
	}
	defer b.srv.backup.UnlockRestore()

	// Only one full restore request can wait for approval.
	now := time.Now().UTC()
	restores, err := b.srv.State().BackupRestoresList(nil)
	if err != nil {
		return err
	}
	for _, r := range restores {
		if r.Mode != structs.BackupRestoreModeFull || r.Status != structs.BackupRestoreStatusPending {
			continue
		}
		if r.Expired(now) {
			if _, err := b.expireRestore(r); err != nil {
				return err
			}
			continue
		}
		return structs.NewErrRPCCodedf(http.StatusConflict,
			"full restore %s is waiting for approval; reject it first", r.ID)
	}

	stored := *preview
	if len(stored.Objects) > maxStoredPreviewObjects {
		stored.Objects = stored.Objects[:maxStoredPreviewObjects]
		stored.Truncated = true
	}
	record := &structs.BackupRestore{
		ID:               uuid.Generate(),
		BackupID:         loaded.Record.ID,
		Mode:             structs.BackupRestoreModeFull,
		Status:           structs.BackupRestoreStatusPending,
		RequestedBy:      identity,
		RequestedByName:  tokenName,
		Destination:      loaded.Destination,
		ManifestChecksum: checksum,
		ExpiresAt:        now.Add(b.srv.backup.Config().ApprovalTTL),
		Preview:          &stored,
		CreateTime:       now,
		ModifyTime:       now,
	}
	index, err := b.srv.backup.UseForRestore(loaded.Record, func() (uint64, error) { return b.writeRestoreRecord(record) })
	if err != nil {
		return err
	}
	record.CreateIndex, record.ModifyIndex = index, index
	b.logger.Info("full restore requested", "restore_id", record.ID, "backup_id", record.BackupID,
		"requested_by", identity, "expires_at", record.ExpiresAt)

	reply.Restore = record
	reply.Preview = preview
	reply.Index = index
	return nil
}

// fullRestorePreview compares a backup with the current state.
func (b *Backup) fullRestorePreview(loaded *backup.Loaded) (*structs.BackupRestorePreview, error) {
	current := b.srv.fsm.State()
	preview := &structs.BackupRestorePreview{
		BackupID:    loaded.Record.ID,
		Region:      b.srv.Region(),
		BackupIndex: loaded.Record.RaftIndex,
		Counts:      map[string]int{},
	}
	preview.CurrentIndex, _ = current.LatestIndex()

	currentKV, err := b.srv.exportConsulKV(b.srv.shutdownCtx)
	if err != nil {
		return nil, fmt.Errorf("failed to read the current Consul KV: %w", err)
	}
	diffs, err := backupDiff(
		backupSide{state: loaded.State, consulKV: loaded.ConsulKV, keyrings: backupKeyrings(loaded, b.srv.encrypter)},
		backupSide{state: current, consulKV: currentKV, keyrings: []*Encrypter{b.srv.encrypter}},
		"", &backupContentsFilter{namespace: "*"})
	if err != nil {
		return nil, err
	}
	for _, d := range diffs {
		change := fullRestoreReverted
		switch d.Change {
		case structs.BackupDiffAdded:
			change = fullRestoreRemoved
		case structs.BackupDiffDeleted:
			change = fullRestoreRestored
		}
		preview.Counts[d.Type+"/"+change]++
	}
	preview.Objects = diffs

	ws := memdb.NewWatchSet()
	allocs, err := current.Allocs(ws, state.SortDefault)
	if err != nil {
		return nil, err
	}
	for raw := allocs.Next(); raw != nil; raw = allocs.Next() {
		alloc := raw.(*structs.Allocation)
		if alloc.TerminalStatus() {
			continue
		}
		if old, err := loaded.State.AllocByID(nil, alloc.ID); err != nil {
			return nil, err
		} else if old == nil {
			preview.AllocationsStopped++
		}
	}

	tokens, err := current.ACLTokens(ws, state.SortDefault)
	if err != nil {
		return nil, err
	}
	for raw := tokens.Next(); raw != nil; raw = tokens.Next() {
		token := raw.(*structs.ACLToken)
		if old, err := loaded.State.ACLTokenByAccessorID(nil, token.AccessorID); err != nil {
			return nil, err
		} else if old == nil {
			preview.ACLTokensRemoved++
		}
	}

	var leasesExpire time.Time
	preview.SecretLeasesLost, leasesExpire, err = secretLeasesLost(current, loaded.State, time.Now())
	if err != nil {
		return nil, err
	}

	for _, key := range loaded.Keys {
		if _, err := b.srv.encrypter.GetKey(key.Meta.KeyID); err != nil {
			preview.KeysAdded = append(preview.KeysAdded, key.Meta.KeyID)
		}
	}

	preview.Warnings = append(preview.Warnings, backup.RestoreWarnings(loaded.Record)...)
	if preview.AllocationsStopped > 0 {
		preview.Warnings = append(preview.Warnings, fmt.Sprintf(
			"%d running allocations are not in the backup; their clients stop them", preview.AllocationsStopped))
	}
	if preview.ACLTokensRemoved > 0 {
		preview.Warnings = append(preview.Warnings, fmt.Sprintf(
			"%d ACL tokens were created after the backup and are deleted", preview.ACLTokensRemoved))
	}
	if preview.SecretLeasesLost > 0 {
		preview.Warnings = append(preview.Warnings, fmt.Sprintf(
			"%d dynamic secret credentials were issued after the backup: their leases are lost, so they can't be revoked and stay valid until %s at the latest",
			preview.SecretLeasesLost, leasesExpire.UTC().Format(time.RFC3339)))
	}
	if w := secretStoreSealWarning(storedCoreEnvelope(loaded.State), backup.SealsOf(current), loaded.SecretStoreKey != nil); w != "" {
		preview.Warnings = append(preview.Warnings, w)
	}
	if loaded.Keys == nil {
		preview.Warnings = append(preview.Warnings,
			"the backup has no keyring: Variables encrypted with keys missing from the current keyring are unreadable, "+
				"and the Consul KV is not restored when a value of it is encrypted with such a key")
	}
	preview.Warnings = append(preview.Warnings,
		"every change since the backup is lost; an automatic backup of the current state is taken first")
	return preview, nil
}

// secretLeasesLost counts the live leases of the current state that are not
// in the backup, and returns the time the last of their credentials expires.
func secretLeasesLost(current, backupState *state.StateStore, now time.Time) (int, time.Time, error) {
	iter, err := current.SecretLeases(nil)
	if err != nil {
		return 0, time.Time{}, err
	}
	count := 0
	var last int64
	for raw := iter.Next(); raw != nil; raw = iter.Next() {
		lease := raw.(*structs.SecretLease)
		if lease.Revoked || lease.MaxExpireTime <= now.UnixNano() {
			continue
		}
		old, err := backupState.SecretLeaseByID(nil, lease.ID)
		if err != nil {
			return 0, time.Time{}, err
		}
		if old == nil {
			count++
			last = max(last, lease.MaxExpireTime)
		}
	}
	return count, time.Unix(0, last), nil
}

// expireRestore marks a pending restore past its approval period expired.
func (b *Backup) expireRestore(record *structs.BackupRestore) (uint64, error) {
	expired := record.Copy()
	expired.Status = structs.BackupRestoreStatusExpired
	expired.StatusDescription = "the request was not approved in time"
	expired.ModifyTime = time.Now().UTC()
	index, err := b.writeRestoreRecord(expired)
	if err == nil {
		b.logger.Info("full restore request expired", "audit", true, "restore_id", record.ID)
	}
	return index, err
}

// pendingFullRestore returns a pending full restore request, expiring it if
// its approval period is over.
func (b *Backup) pendingFullRestore(id string) (*structs.BackupRestore, error) {
	if id == "" {
		return nil, structs.NewErrRPCCodedf(http.StatusBadRequest, "missing restore ID")
	}
	record, err := b.srv.State().BackupRestoreByID(nil, id)
	if err != nil {
		return nil, err
	}
	if record == nil {
		return nil, structs.NewErrRPCCodedf(http.StatusNotFound, "restore %q not found", id)
	}
	if record.Mode != structs.BackupRestoreModeFull {
		return nil, structs.NewErrRPCCodedf(http.StatusBadRequest, "restore %s is not a full restore", id)
	}
	if record.Expired(time.Now()) {
		if _, err := b.expireRestore(record); err != nil {
			return nil, err
		}
		return nil, structs.NewErrRPCCodedf(http.StatusBadRequest,
			"full restore %s expired at %s without approval", id, record.ExpiresAt.Format(time.RFC3339))
	}
	if record.Status != structs.BackupRestoreStatusPending {
		return nil, structs.NewErrRPCCodedf(http.StatusBadRequest, "full restore %s is %s", id, record.Status)
	}
	return record, nil
}

// ApproveRestore approves a pending full restore as the second
// administrator and runs it: an automatic backup of the current state, the
// keys of the backup into the keystore of every server, then the Raft state
// of the backup with the path of "operator snapshot restore".
func (b *Backup) ApproveRestore(args *structs.BackupRestoreApproveRequest, reply *structs.BackupRestoreResponse) (retErr error) {
	authErr := b.srv.Authenticate(b.ctx, args)
	if done, err := b.srv.forward("Backup.ApproveRestore", args, args, reply); done {
		return err
	}
	defer b.srv.auditCall("Backup.ApproveRestore", args).done(&retErr)
	b.srv.MeasureRPCRate("backup", structs.RateMetricWrite, args)
	if authErr != nil {
		return structs.ErrPermissionDenied
	}
	defer metrics.MeasureSince([]string{"server", "backup", "approve_restore"}, time.Now())

	identity, _, err := b.fullRestoreIdentity(args)
	if err != nil {
		return err
	}
	if err := b.checkVersion(); err != nil {
		return err
	}
	if !b.srv.backup.TryLockRestore() {
		return structs.NewErrRPCCodedf(http.StatusConflict, "a full restore is in progress")
	}
	defer b.srv.backup.UnlockRestore()

	record, err := b.pendingFullRestore(args.RestoreID)
	if err != nil {
		return err
	}
	if record.RequestedBy == identity {
		return structs.NewErrRPCCodedf(http.StatusForbidden,
			"the requester of a full restore can't approve it; a second administrator must")
	}

	ctx, cancel := b.backupContext()
	defer cancel()
	backupRecord, err := b.lookupRecord(ctx, record.BackupID, record.Destination)
	if err != nil {
		return err
	}
	dest, st, err := b.srv.backup.ReadDestination(backupRecord, record.Destination)
	if err != nil {
		return structs.NewErrRPCCodedf(http.StatusBadRequest, "%v", err)
	}
	// What the requester saw is what is approved. From here on only backupRecord and st say
	// what is restored: nothing reads the manifest again.
	checksum, err := backup.ManifestChecksum(ctx, dest, backupRecord, st)
	if err != nil && !errors.Is(err, backup.ErrOtherManifest) {
		return manifestError(err)
	}
	if err != nil || checksum != record.ManifestChecksum {
		return structs.NewErrRPCCodedf(http.StatusConflict,
			"backup %s on destination %q is not the one that was requested: it was changed since; reject restore %s and make a new request",
			record.BackupID, dest.Name(), record.ID)
	}
	if err := b.checkFullRestore(backupRecord); err != nil {
		return err
	}
	ids, err := backup.ParseIdentities(args.AgeIdentity)
	if err != nil {
		return structs.NewErrRPCCodedf(http.StatusBadRequest, "%v", err)
	}
	// The identity must decrypt the backup before the approval is recorded.
	if err := backup.CheckIdentity(ctx, dest, backupRecord, st, ids); err != nil {
		return structs.NewErrRPCCodedf(http.StatusBadRequest, "%v", err)
	}

	record = record.Copy()
	record.Status = structs.BackupRestoreStatusApproved
	record.Approvals = append(record.Approvals, identity)
	record.ApprovedAt = time.Now().UTC()
	record.ModifyTime = record.ApprovedAt
	// The request may have run out since it was read, and the backup been deleted.
	if _, err := b.srv.backup.UseForRestore(backupRecord, func() (uint64, error) { return b.writeRestoreRecord(record) }); err != nil {
		return err
	}
	b.logger.Info("full restore approved", "restore_id", record.ID, "backup_id", record.BackupID,
		"requested_by", record.RequestedBy, "approved_by", identity)

	restored, err := b.runFullRestore(ctx, record, backupRecord, dest, st, ids, args.AuthToken)
	reply.Restore = restored
	if restored != nil {
		reply.Index = restored.ModifyIndex
	}
	return err
}

// RejectRestore rejects a pending full restore. The requester can withdraw
// their own request.
func (b *Backup) RejectRestore(args *structs.BackupRestoreRejectRequest, reply *structs.BackupRestoreResponse) (retErr error) {
	authErr := b.srv.Authenticate(b.ctx, args)
	if done, err := b.srv.forward("Backup.RejectRestore", args, args, reply); done {
		return err
	}
	defer b.srv.auditCall("Backup.RejectRestore", args).done(&retErr)
	b.srv.MeasureRPCRate("backup", structs.RateMetricWrite, args)
	if authErr != nil {
		return structs.ErrPermissionDenied
	}
	defer metrics.MeasureSince([]string{"server", "backup", "reject_restore"}, time.Now())

	identity, _, err := b.fullRestoreIdentity(args)
	if err != nil {
		return err
	}
	if !b.srv.backup.TryLockRestore() {
		return structs.NewErrRPCCodedf(http.StatusConflict, "a full restore is in progress")
	}
	defer b.srv.backup.UnlockRestore()

	record, err := b.pendingFullRestore(args.RestoreID)
	if err != nil {
		return err
	}
	record = record.Copy()
	record.Status = structs.BackupRestoreStatusRejected
	record.RejectedBy = identity
	record.StatusDescription = "rejected"
	if args.Reason != "" {
		record.StatusDescription = "rejected: " + args.Reason
	}
	record.ModifyTime = time.Now().UTC()
	index, err := b.writeRestoreRecord(record)
	if err != nil {
		return err
	}
	b.logger.Info("full restore rejected", "restore_id", record.ID, "rejected_by", identity,
		"reason", args.Reason)
	record.ModifyIndex = index
	reply.Restore = record
	reply.Index = index
	return nil
}

// runFullRestore runs an approved full restore and returns the final
// restore record. authToken is the approver's management token; the other
// servers check it when they receive the keys of the backup.
func (b *Backup) runFullRestore(ctx context.Context, record *structs.BackupRestore, backupRecord *structs.BackupRecord,
	dest backup.Destination, st *structs.BackupDestinationStatus, ids backup.Identities, authToken string) (*structs.BackupRestore, error) {

	write := func() {
		record.ModifyTime = time.Now().UTC()
		index, err := b.writeRestoreRecord(record)
		if err != nil {
			b.logger.Error("failed to record the state of a full restore", "restore_id", record.ID, "error", err)
			return
		}
		record.ModifyIndex = index
	}
	fail := func(err error) (*structs.BackupRestore, error) {
		record.Status = structs.BackupRestoreStatusFailed
		record.StatusDescription = err.Error()
		write()
		b.logger.Error("full restore failed", "audit", true, "restore_id", record.ID, "error", err)
		return record, err
	}

	record.Status = structs.BackupRestoreStatusRunning
	write()
	b.logger.Info("full restore started", "audit", true, "restore_id", record.ID, "backup_id", backupRecord.ID)

	// 1. The automatic, pinned backup of the current state, to undo the
	// restore. Nothing is restored without it.
	pre, err := b.srv.backup.Save(backup.SaveOptions{
		Trigger: structs.BackupTriggerPreRestore,
		Pin:     true,
		Labels: map[string]string{
			"restore": record.ID,
			"note":    "automatic backup before the full restore of " + backupRecord.ID,
		},
	})
	if err != nil {
		return fail(fmt.Errorf("the automatic pre-restore backup failed, nothing was restored: %w", err))
	}
	record.PreRestoreBackupID = pre.ID
	write()

	// 2. The snapshot archive, verified against its checksum before
	// anything changes.
	archive, err := os.CreateTemp("", "norca-restore-*.snap")
	if err != nil {
		return fail(err)
	}
	defer func() {
		archive.Close()
		os.Remove(archive.Name())
	}()
	if _, err := backup.DownloadState(ctx, dest, backupRecord, st, ids, archive); err != nil {
		return fail(err)
	}
	keys, err := backup.ReadKeys(ctx, dest, backupRecord, st, ids)
	if err != nil {
		return fail(err)
	}
	coreKey, err := backup.ReadSecretStoreKey(ctx, dest, backupRecord, st, ids)
	if err != nil {
		return fail(err)
	}
	defer clear(coreKey)
	consulKV, err := backup.ReadConsulKV(ctx, dest, backupRecord, st, ids)
	if err != nil {
		return fail(err)
	}

	// 3. The keys of the backup into the keystore of every server, so the
	// restored Variables and workload identities stay readable.
	var notes []string
	if keys != nil {
		resp, err := b.srv.restoreKeyring(keys, authToken)
		if err != nil {
			return fail(fmt.Errorf("failed to restore the keyring, nothing was restored: %w", err))
		}
		for name, e := range resp.Errors {
			notes = append(notes, fmt.Sprintf("keys not restored on %s (keyring replication retries): %s", name, e))
		}
	} else {
		notes = append(notes, "the backup has no keyring")
	}

	// The backup and restore records are those of the stores, not of the
	// point in time of the backup: keep the current ones.
	store := b.srv.State()
	backups, err := store.BackupsList(nil)
	if err != nil {
		return fail(err)
	}
	restores, err := store.BackupRestoresList(nil)
	if err != nil {
		return fail(err)
	}
	// Norca: the keystores of the servers are not restored, so the seals
	// that wrap them are kept too.
	sealConfig := b.srv.seal.keptSealConfig()

	// 4. The Raft state.
	if _, err := archive.Seek(0, io.SeekStart); err != nil {
		return fail(err)
	}
	if err := b.srv.restoreRaftSnapshot(record.ID, archive); err != nil {
		return fail(fmt.Errorf("failed to restore the state: %w", err))
	}
	// The re-run of the leader actions reconciled the clients with the
	// restored state (reconcileRestore).
	if summary, ok := b.srv.restoreResults.take(record.ID); ok {
		notes = append(notes, summary)
	} else {
		notes = append(notes, "the clients were not reconciled with the restored state by this server (see the server log)")
	}

	if err := b.reapplyBackupRecords(backups, restores, record.ID); err != nil {
		notes = append(notes, "failed to keep the current backup records: "+err.Error())
	}
	// Norca: the Consul KV bucket of the system bus is not in the Raft
	// state; it gets the keys of the backup (keys added since are removed).
	if consulKV != nil {
		if err := b.srv.importConsulKV(ctx, consulKV.Entries, true); err != nil {
			notes = append(notes, "failed to restore the Consul KV: "+err.Error())
		}
	}
	if err := b.srv.reapplySealConfig(sealConfig); err != nil {
		notes = append(notes, "failed to keep the current keyring seal configuration: "+err.Error())
	}
	// Norca: a secret store wrapped by seals the region does not use is
	// re-wrapped with the key of the backup, or stays sealed until it is
	// recovered with the old shares.
	if b.srv.secretCoreNeedsRecovery() {
		switch {
		case coreKey != nil:
			if err := b.srv.recoverSecretCoreWithKey(ctx, coreKey); err != nil {
				notes = append(notes, "failed to re-wrap the key of the restored secret store: "+err.Error())
			} else {
				notes = append(notes, "the key of the restored secret store was re-wrapped with the seals of the region")
			}
		default:
			notes = append(notes, "the restored secret store is wrapped by seals this region does not use and stays sealed: "+
				"recover it with the old shares ('norca operator unseal -recover')")
		}
	}

	record.Status = structs.BackupRestoreStatusComplete
	record.StatusDescription = fmt.Sprintf("restored backup %s (Raft index %d); undo with backup %s",
		backupRecord.ID, backupRecord.RaftIndex, pre.ID)
	if len(notes) > 0 {
		record.StatusDescription += "; " + strings.Join(notes, "; ")
	}
	write()
	b.logger.Info("full restore finished", "audit", true, "restore_id", record.ID, "backup_id", backupRecord.ID,
		"pre_restore_backup_id", pre.ID)
	return record, nil
}

// reapplyBackupRecords writes the backup and restore records of before a
// full restore over those of the restored state: backups deleted since the
// backup was taken are removed, newer ones (the pre-restore backup among
// them) and the restore records are kept.
func (b *Backup) reapplyBackupRecords(backups []*structs.BackupRecord, restores []*structs.BackupRestore, skipID string) error {
	store := b.srv.State()
	restored, err := store.BackupsList(nil)
	if err != nil {
		return err
	}
	var deleted []string
	for _, r := range restored {
		if !slices.ContainsFunc(backups, func(c *structs.BackupRecord) bool { return c.ID == r.ID }) {
			deleted = append(deleted, r.ID)
		}
	}
	if len(deleted) > 0 {
		if _, _, err := b.srv.raftApply(structs.BackupDeleteRequestType|structs.IgnoreUnknownTypeFlag,
			&structs.BackupDeleteRequest{IDs: deleted}); err != nil {
			return err
		}
	}

	var upsert []*structs.BackupRecord
	for _, c := range backups {
		r, err := store.BackupByID(nil, c.ID)
		if err != nil {
			return err
		}
		if r == nil || r.ModifyIndex != c.ModifyIndex {
			upsert = append(upsert, c)
		}
	}
	if len(upsert) > 0 {
		if _, _, err := b.srv.raftApply(structs.BackupUpsertRequestType|structs.IgnoreUnknownTypeFlag,
			&structs.BackupUpsertRequest{Backups: upsert}); err != nil {
			return err
		}
	}

	var restoreUpsert []*structs.BackupRestore
	for _, c := range restores {
		if c.ID == skipID {
			continue
		}
		r, err := store.BackupRestoreByID(nil, c.ID)
		if err != nil {
			return err
		}
		if r == nil || r.ModifyIndex != c.ModifyIndex {
			restoreUpsert = append(restoreUpsert, c)
		}
	}
	if len(restoreUpsert) > 0 {
		if _, _, err := b.srv.raftApply(structs.BackupRestoreUpsertRequestType|structs.IgnoreUnknownTypeFlag,
			&structs.BackupRestoreUpsertRequest{Restores: restoreUpsert}); err != nil {
			return err
		}
	}
	return nil
}

// restoreRaftSnapshot restores a Raft snapshot archive on the leader and
// re-runs the leader actions on the new state, like snapshotRestore of the
// Operator endpoint: the leader's subsystems (eval broker, plan queue,
// deployment watcher, ...) are stopped and started again on the restored
// state, and the clients are reconciled with it (restoreRaftArchive).
func (s *Server) restoreRaftSnapshot(restoreID string, archive io.Reader) error {
	if err := s.restoreRaftArchive(restoreID, archive); err != nil {
		return err
	}

	timeout := time.After(time.Minute)
	errCh := make(chan error, 1)
	select {
	case s.reassertLeaderCh <- errCh:
	case <-timeout:
		return errors.New("timed out waiting to re-run leader actions")
	case <-s.shutdownCh:
		return errors.New("server is shutting down")
	}
	select {
	case err := <-errCh:
		return err
	case <-timeout:
		return errors.New("timed out waiting for re-run of leader actions")
	case <-s.shutdownCh:
		return errors.New("server is shutting down")
	}
}

// GetRestore returns a restore record, with the preview of a full restore.
// The changed objects of the preview were computed without a filter, for the
// management token that requested the restore: they name ACL tokens,
// policies and roles and the Variables, secret and Consul KV paths of every
// namespace. Only a management token gets them back; backup read gets the
// record with the counts of the preview, as ListRestores gives it, and the
// items and results of a selective restore it may read
// (backupRestoreForReader).
func (b *Backup) GetRestore(args *structs.BackupRestoreSpecificRequest, reply *structs.SingleBackupRestoreResponse) error {
	authErr := b.srv.Authenticate(b.ctx, args)
	if done, err := b.srv.forward("Backup.GetRestore", args, args, reply); done {
		return err
	}
	b.srv.MeasureRPCRate("backup", structs.RateMetricRead, args)
	if authErr != nil {
		return structs.ErrPermissionDenied
	}
	defer metrics.MeasureSince([]string{"server", "backup", "get_restore"}, time.Now())

	aclObj, err := b.srv.ResolveACL(args)
	if err != nil {
		return err
	}
	if !aclObj.AllowBackupRead() {
		return structs.ErrPermissionDenied
	}

	opts := blockingOptions{
		queryOpts: &args.QueryOptions,
		queryMeta: &reply.QueryMeta,
		run: func(ws memdb.WatchSet, store *state.StateStore) error {
			record, err := store.BackupRestoreByID(ws, args.RestoreID)
			if err != nil {
				return err
			}
			if record, err = backupRestoreForReader(store, aclObj, record); err != nil {
				return err
			}
			reply.Restore = record
			if record != nil {
				reply.Index = record.ModifyIndex
			} else {
				index, err := store.Index(state.TableBackupRestores)
				if err != nil {
					return err
				}
				reply.Index = max(1, index)
			}
			b.srv.setQueryMeta(&reply.QueryMeta)
			return nil
		}}
	return b.srv.blockingRPC(&opts)
}

// ListRestores returns the restore records of the region, newest first,
// without the changed objects of the previews, and with the items and
// results the caller may read (backupRestoreForReader).
func (b *Backup) ListRestores(args *structs.BackupRestoreListRequest, reply *structs.BackupRestoreListResponse) error {
	authErr := b.srv.Authenticate(b.ctx, args)
	if done, err := b.srv.forward("Backup.ListRestores", args, args, reply); done {
		return err
	}
	b.srv.MeasureRPCRate("backup", structs.RateMetricList, args)
	if authErr != nil {
		return structs.ErrPermissionDenied
	}
	defer metrics.MeasureSince([]string{"server", "backup", "list_restores"}, time.Now())

	aclObj, err := b.srv.ResolveACL(args)
	if err != nil {
		return err
	}
	if !aclObj.AllowBackupRead() {
		return structs.ErrPermissionDenied
	}

	opts := blockingOptions{
		queryOpts: &args.QueryOptions,
		queryMeta: &reply.QueryMeta,
		run: func(ws memdb.WatchSet, store *state.StateStore) error {
			records, err := store.BackupRestoresList(ws)
			if err != nil {
				return err
			}
			reply.Restores = make([]*structs.BackupRestore, 0, len(records))
			for _, r := range records {
				if r.Preview != nil {
					r = r.Copy()
					preview := *r.Preview
					preview.Objects = nil
					r.Preview = &preview
				}
				if r, err = backupRestoreForReader(store, aclObj, r); err != nil {
					return err
				}
				reply.Restores = append(reply.Restores, r)
			}
			index, err := store.Index(state.TableBackupRestores)
			if err != nil {
				return err
			}
			reply.Index = max(1, index)
			b.srv.setQueryMeta(&reply.QueryMeta)
			return nil
		}}
	return b.srv.blockingRPC(&opts)
}
