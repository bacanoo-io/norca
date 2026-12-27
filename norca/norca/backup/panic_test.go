// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package backup

import (
	"context"
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/panics"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// brokenDestination panics when an object with the suffix is uploaded.
type brokenDestination struct {
	Destination
	suffix string
}

func (d *brokenDestination) Put(ctx context.Context, key string, r io.Reader, size int64, contentType string) error {
	if strings.HasSuffix(key, d.suffix) {
		panic("broken")
	}
	return d.Destination.Put(ctx, key, r, size, contentType)
}

// brokenSnapshot panics while it is read.
type brokenSnapshot struct{ Snapshot }

func (s *brokenSnapshot) NewReader() (io.Reader, error) { return s, nil }
func (s *brokenSnapshot) Read([]byte) (int, error)      { panic("broken") }

// A panic is a failed backup: it has a record, nothing of it stays in the store, and the
// schedule goes on with its next time.
func TestManager_Panic(t *testing.T) {
	ci.Parallel(t)
	for _, tc := range []struct {
		name string
		set  func(env *testEnv, m *Manager)
	}{
		{"snapshot", func(env *testEnv, m *Manager) {
			env.deps.Snapshot = func() (Snapshot, error) { panic("broken") }
		}},
		{"keyring", func(env *testEnv, m *Manager) {
			env.deps.Keyring = func() ([]*structs.RootKey, error) { panic("broken") }
		}},
		{"encryption", func(env *testEnv, m *Manager) {
			snapshot := env.deps.Snapshot
			env.deps.Snapshot = func() (Snapshot, error) {
				s, err := snapshot()
				return &brokenSnapshot{s}, err
			}
		}},
		{"upload", func(env *testEnv, m *Manager) { m.dests[0] = &brokenDestination{m.dests[0], KeyringKey} }},
		{"manifest", func(env *testEnv, m *Manager) { m.dests[0] = &brokenDestination{m.dests[0], ManifestKey} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ci.Parallel(t)
			env := newTestEnv(t, 2048)
			cfg := env.config("primary")
			cfg.Enabled = true
			cfg.RetryInterval = 100 * time.Millisecond
			m := New(cfg, env.deps)
			tc.set(env, m)
			m.SetLeader(true)
			defer m.SetLeader(false)

			records := func() []*structs.BackupRecord {
				records, err := env.store.BackupsList(nil)
				must.NoError(t, err)
				return records
			}
			must.Wait(t, wait.InitialSuccess(
				wait.BoolFunc(func() bool { return len(records()) > 0 }),
				wait.Timeout(20*time.Second), wait.Gap(20*time.Millisecond)))
			record := records()[0]
			must.Eq(t, structs.BackupStatusFailed, record.Status)
			must.StrContains(t, record.StatusDescription, panics.ErrPass.Error())
			must.True(t, record.Panicked)
			must.Eq(t, cfg.NextScheduled(record.StartedAt, RegionOffset("eu", cfg.Jitter)),
				cfg.ScheduleStatus(records(), "eu", time.Now()).NextDue)
			must.SliceEmpty(t, env.s3.Keys("bucket-primary"))
			must.Zero(t, env.s3.IncompleteUploads())

			// The next one is not due.
			must.NoError(t, m.SetConfig(cfg))
			time.Sleep(500 * time.Millisecond)
			must.Len(t, 1, records())
		})
	}
}

// A panic with one destination does not cost the backup on the others.
func TestManager_PanicOfOneDestination(t *testing.T) {
	ci.Parallel(t)
	env := newTestEnv(t, 2048)
	m := New(env.config("primary", "dr"), env.deps)
	m.dests[1] = &brokenDestination{m.dests[1], StateKey}
	m.SetLeader(true)
	defer m.SetLeader(false)

	record, err := m.Save(SaveOptions{})
	must.NoError(t, err)
	must.Eq(t, structs.BackupStatusPartial, record.Status)
	must.Eq(t, []string{"primary"}, record.VerifiedDestinations())
	must.False(t, record.Panicked)
	must.SliceEmpty(t, env.s3.Keys("bucket-dr"))
}

// A panic outside of a backup does not end the scheduler.
func TestManager_Scheduler_Panic(t *testing.T) {
	ci.Parallel(t)
	env := newTestEnv(t, 2048)
	cfg := env.config("primary")
	cfg.Enabled = true
	var isBroken, isLooked atomic.Bool
	isBroken.Store(true)
	env.deps.State = func() *state.StateStore {
		isLooked.Store(true)
		if isBroken.Load() {
			panic("broken")
		}
		return env.store
	}
	m := New(cfg, env.deps)
	m.SetLeader(true)
	defer m.SetLeader(false)
	until := func(what string, ok func() bool) {
		must.Wait(t, wait.InitialSuccess(wait.BoolFunc(ok), wait.Timeout(20*time.Second), wait.Gap(20*time.Millisecond)), must.Sprint(what))
	}
	until("the scheduler looks", isLooked.Load)
	isBroken.Store(false)
	until("a backup is taken", func() bool {
		must.NoError(t, m.SetConfig(cfg)) // which wakes the scheduler
		records, err := env.store.BackupsList(nil)
		must.NoError(t, err)
		return len(records) == 1 && records[0].Status == structs.BackupStatusComplete
	})
}
