// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package backup

import (
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

func (env *testEnv) upsertRestore(t *testing.T, r *structs.BackupRestore) {
	t.Helper()
	must.NoError(t, env.store.UpsertBackupRestores(structs.MsgTypeTestSetup, env.index.Add(1), []*structs.BackupRestore{r}))
}

func (env *testEnv) backupIDs(t *testing.T) []string {
	t.Helper()
	records, err := env.store.BackupsList(nil)
	must.NoError(t, err)
	return ids(records)
}

// A backup stays while a restore of it waits for approval or runs, whatever the
// retention says and also when it is deleted by hand.
func TestManager_BackupOfARestoreStays(t *testing.T) {
	ci.Parallel(t)
	now := time.Now()
	for _, tc := range []struct {
		name    string
		restore structs.BackupRestore
		stays   bool
	}{
		{"pending", structs.BackupRestore{Status: structs.BackupRestoreStatusPending, ExpiresAt: now.Add(time.Hour)}, true},
		{"pending too long", structs.BackupRestore{Status: structs.BackupRestoreStatusPending, ExpiresAt: now.Add(-time.Second)}, false},
		{"approved", structs.BackupRestore{Status: structs.BackupRestoreStatusApproved, ExpiresAt: now.Add(-time.Second)}, true},
		{"running", structs.BackupRestore{Status: structs.BackupRestoreStatusRunning}, true},
		{"running on a leader that is gone", structs.BackupRestore{Status: structs.BackupRestoreStatusRunning, ModifyTime: now.Add(-25 * time.Hour)}, false},
		{"rejected", structs.BackupRestore{Status: structs.BackupRestoreStatusRejected}, false},
		{"expired", structs.BackupRestore{Status: structs.BackupRestoreStatusExpired}, false},
		{"complete", structs.BackupRestore{Status: structs.BackupRestoreStatusComplete}, false},
		{"failed", structs.BackupRestore{Status: structs.BackupRestoreStatusFailed}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ci.Parallel(t)
			env := newTestEnv(t, 16)
			cfg := env.config("primary")
			cfg.Retention = &RetentionConfig{MinKeep: 1}
			m := New(cfg, env.deps)
			m.SetLeader(true)
			first, err := m.Save(SaveOptions{})
			must.NoError(t, err)

			restore := tc.restore
			restore.ID, restore.BackupID, restore.Mode = "restore-1", first.ID, structs.BackupRestoreModeFull
			if restore.ModifyTime.IsZero() {
				restore.ModifyTime = now
			}
			env.upsertRestore(t, &restore)

			// The next leader has nothing but the state.
			m.SetLeader(false)
			m = New(cfg, env.deps)
			m.SetLeader(true)
			defer m.SetLeader(false)
			second, err := m.Save(SaveOptions{})
			must.NoError(t, err)
			if tc.stays {
				_, err = m.Delete(first)
				var inUse *InUseError
				must.ErrorAs(t, err, &inUse)
				must.ErrorContains(t, err, "restore-1")
			}
			if tc.stays {
				must.SliceContainsAll(t, []string{first.ID, second.ID}, env.backupIDs(t))
				must.NotNil(t, env.s3.Object("bucket-primary", "norca/eu/"+first.Path+"/"+StateKey))
			} else {
				must.Eq(t, []string{second.ID}, env.backupIDs(t))
			}
		})
	}
}

// The backup before a restore costs no other backup.
func TestManager_NoRetentionBeforeARestore(t *testing.T) {
	ci.Parallel(t)
	env := newTestEnv(t, 16)
	cfg := env.config("primary")
	m := New(cfg, env.deps)
	m.SetLeader(true)
	defer m.SetLeader(false)
	var want []string
	for range 3 {
		record, err := m.Save(SaveOptions{})
		must.NoError(t, err)
		want = append(want, record.ID)
	}
	cfg.Retention = &RetentionConfig{MinKeep: 1}
	must.NoError(t, m.SetConfig(cfg))
	record, err := m.Save(SaveOptions{Trigger: structs.BackupTriggerPreRestore, Pin: true})
	must.NoError(t, err)
	must.SliceContainsAll(t, append(want, record.ID), env.backupIDs(t))
}

// A restore of a backup that was deleted after it was read is not recorded.
func TestManager_UseForRestore(t *testing.T) {
	ci.Parallel(t)
	env := newTestEnv(t, 16)
	cfg := env.config("primary")
	cfg.Retention = &RetentionConfig{}
	m := New(cfg, env.deps)
	m.SetLeader(true)
	defer m.SetLeader(false)
	record, err := m.Save(SaveOptions{Pin: true})
	must.NoError(t, err)
	record.Pinned = false
	_, err = m.Update(record)
	must.NoError(t, err)
	record, err = env.store.BackupByID(nil, record.ID)
	must.NoError(t, err)

	written := 0
	write := func() (uint64, error) { written++; return 1, nil }
	_, err = m.UseForRestore(record, write)
	must.NoError(t, err)
	must.One(t, written)

	_, err = m.Delete(record)
	must.NoError(t, err)
	_, err = m.UseForRestore(record, write)
	must.ErrorContains(t, err, "was deleted")
	must.One(t, written)

	// One that only a store has, as in another region after a disaster
	_, err = m.UseForRestore(&structs.BackupRecord{ID: record.ID}, write)
	must.NoError(t, err)
}
