// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package backup

import (
	"fmt"
	"time"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// maxRestoreTime is how long an approved or running restore needs its backup at most,
// from the last write of its record. A leader that is gone does not end its restore, and
// the backup would stay for ever.
const maxRestoreTime = 24 * time.Hour

// InUseError refuses the deletion of a backup that a restore needs.
type InUseError struct {
	BackupID string
	Restore  *structs.BackupRestore
}

func (e *InUseError) Error() string {
	if e.Restore.Status == structs.BackupRestoreStatusPending {
		return fmt.Sprintf("backup %s is needed by restore %s, which waits for approval until %s; reject the restore first",
			e.BackupID, e.Restore.ID, e.Restore.ExpiresAt.UTC().Format(time.RFC3339))
	}
	return fmt.Sprintf("backup %s is needed by restore %s, which is %s", e.BackupID, e.Restore.ID, e.Restore.Status)
}

// needsBackup reports whether the restore still reads its backup, or will.
func needsBackup(r *structs.BackupRestore, now time.Time) bool {
	switch r.Status {
	case structs.BackupRestoreStatusPending:
		return !r.Expired(now)
	case structs.BackupRestoreStatusApproved, structs.BackupRestoreStatusRunning:
		return now.Sub(r.ModifyTime) < maxRestoreTime
	}
	return false
}

// checkUnused returns an InUseError when a restore needs the backup. The restores are
// records of the state, so every leader knows them. m.recordsLock must be held.
func (m *Manager) checkUnused(backupID string) error {
	restores, err := m.deps.State().BackupRestoresList(nil)
	if err != nil {
		return err
	}
	now := time.Now()
	for _, r := range restores {
		if r.BackupID == backupID && needsBackup(r, now) {
			return &InUseError{BackupID: backupID, Restore: r}
		}
	}
	return nil
}

// UseForRestore calls write, which records a restore of the backup, unless the backup
// was deleted since record was read. The backup is not deleted from then on until the
// restore ends.
func (m *Manager) UseForRestore(record *structs.BackupRecord, write func() (uint64, error)) (uint64, error) {
	m.recordsLock.Lock()
	defer m.recordsLock.Unlock()
	current, err := m.deps.State().BackupByID(nil, record.ID)
	if err != nil {
		return 0, err
	}
	// One that was found in a store only has no record.
	if current == nil && record.ModifyIndex != 0 {
		return 0, fmt.Errorf("backup %s was deleted", record.ID)
	}
	return write()
}
