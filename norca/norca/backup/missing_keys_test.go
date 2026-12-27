// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package backup

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// needKey puts the metadata of a root key into the state, and with used a Variable that is
// encrypted with it.
func (env *testEnv) needKey(t *testing.T, used bool) string {
	key, err := structs.NewRootKey(structs.EncryptionAlgorithmAES256GCM)
	must.NoError(t, err)
	must.NoError(t, env.store.UpsertRootKeyMeta(env.index.Add(1), key.Meta, false))
	if used {
		v := mock.VariableEncrypted()
		v.KeyID = key.Meta.KeyID
		must.NoError(t, env.store.VarSet(env.index.Add(1), &structs.VarApplyStateRequest{Op: structs.VarOpSet, Var: v}).Error)
	}
	return key.Meta.KeyID
}

// A server that lacks a key takes the backup, and says what can't be read from it.
func TestManager_MissingKeys(t *testing.T) {
	ci.Parallel(t)
	env := newTestEnv(t, 1024)
	secretStore := errors.New("the seal does not open the secret store")
	env.deps.SecretStoreKey = func() ([]byte, error) { return nil, secretStore }
	m := lead(t, New(env.config("primary"), env.deps))
	env.needKey(t, false)
	id := env.needKey(t, true)

	record, err := m.Save(SaveOptions{Trigger: structs.BackupTriggerSchedule})
	must.NoError(t, err)
	must.Eq(t, structs.BackupStatusPartial, record.Status)
	expected := []*structs.BackupMissingKey{
		{KeyID: id, NeededFor: "Variables (1)"},
		{KeyID: structs.BackupObjectSecretStoreKey, NeededFor: "the secret store"},
	}
	must.Eq(t, expected, record.MissingKeys)
	must.StrContains(t, record.StatusDescription, "missing keys: "+id+" (needed for Variables (1))")
	must.Eq(t, expected, env.record(t, record.ID).MissingKeys)

	// It is known without the record too.
	loaded, err := m.LoadRecord(t.Context(), record.ID, "")
	must.NoError(t, err)
	must.Eq(t, structs.BackupStatusPartial, loaded.Status)
	must.Eq(t, expected, loaded.MissingKeys)
	warnings := RestoreWarnings(loaded)
	must.Len(t, 3, warnings)
	must.StrContains(t, warnings[1], "lacks the key "+id+", needed for Variables (1)")

	records, err := env.store.BackupsList(nil)
	must.NoError(t, err)
	status := m.Config().ScheduleStatus(records, "eu", time.Now())
	must.Eq(t, "", status.LastSuccessID)
	must.Eq(t, expected, status.MissingKeys)
	must.Eq(t, record.StatusDescription, status.LastError)

	// With all keys, or without the keyring as it is configured, it is complete.
	secretStore = nil
	cfg := env.config("primary")
	cfg.IncludeKeyring = false
	must.NoError(t, m.SetConfig(cfg))
	record, err = m.Save(SaveOptions{})
	must.NoError(t, err)
	must.Eq(t, structs.BackupStatusComplete, record.Status)
	must.SliceEmpty(t, record.MissingKeys)
}

// An observer that lacks a key leaves the backup to the leader, which may have it.
func TestManager_TakeDelegated_MissingKeys(t *testing.T) {
	ci.Parallel(t)
	env := newTestEnv(t, 16)
	env.needKey(t, true)
	cfg := env.config("primary")
	_, err := observerManager(env, cfg).TakeDelegated(t.Context(), &DelegateRequest{
		ID: NewID(time.Now(), 1), Trigger: structs.BackupTriggerManual, Fingerprint: cfg.Fingerprint()})
	must.ErrorIs(t, err, ErrDelegateRefused)
	must.ErrorContains(t, err, "missing keys")
}

// A backup that lacks a key keeps its place in the schedule, but does not count as a success,
// and pushes out no backup that has all keys.
func TestBackups_MissingKeysCount(t *testing.T) {
	ci.Parallel(t)
	now := time.Date(2026, 10, 24, 14, 20, 0, 0, time.UTC)
	records := hourlyRecords(now.Add(-9*time.Hour-30*time.Minute), 10) // the last one at 13:50
	for _, b := range records[3:] {
		b.Status = structs.BackupStatusPartial
		b.MissingKeys = []*structs.BackupMissingKey{{KeyID: "a", NeededFor: "b"}}
	}
	cfg := DefaultConfig()
	cfg.Enabled = true
	cfg.Destinations = []*DestinationConfig{{Name: "a"}}
	cfg.Jitter = 0
	status := cfg.ScheduleStatus(records, "eu", now)
	must.Eq(t, time.Date(2026, 10, 24, 14, 0, 0, 0, time.UTC), status.NextDue)
	must.Eq(t, records[2].ID, status.LastSuccessID)
	must.Eq(t, records[9].StartedAt, status.LastAttempt)
	must.True(t, status.Overdue)

	r := &RetentionConfig{MinKeep: 2}
	kept := func() []string {
		expired := ids(Expired(slices.Clone(records), r, now))
		var out []string
		for _, b := range records {
			if !slices.Contains(expired, b.ID) {
				out = append(out, b.ID)
			}
		}
		return out
	}
	must.Eq(t, []string{records[1].ID, records[2].ID, records[8].ID, records[9].ID}, kept())
	must.ErrorContains(t, CanDelete(records[2], records, r, now), "min_keep")
	must.ErrorContains(t, CanDelete(records[1], records, r, now), "min_keep")
	must.NoError(t, CanDelete(records[0], records, r, now))
	must.NoError(t, CanDelete(records[7], records, r, now))
}
