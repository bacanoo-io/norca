// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package backup

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/backup/s3fake"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// holdingStore is in front of the fake store: a request that hold matches waits until
// letGo is closed or its client goes away. held is closed when the first one waits.
type holdingStore struct {
	*httptest.Server
	hold        atomic.Pointer[func(r *http.Request) bool]
	held, letGo chan struct{}
}

func newHoldingStore(t *testing.T, s *s3fake.Server) *holdingStore {
	h := &holdingStore{held: make(chan struct{}), letGo: make(chan struct{})}
	first := sync.OnceFunc(func() { close(h.held) })
	h.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hold := h.hold.Load(); hold != nil && (*hold)(r) {
			// The body is read first, so that the server sees the client go.
			body, _ := io.ReadAll(r.Body)
			r.Body = io.NopCloser(bytes.NewReader(body))
			first()
			select {
			case <-h.letGo:
			case <-r.Context().Done():
				return
			}
		}
		s.Config.Handler.ServeHTTP(w, r)
	}))
	t.Cleanup(h.Close)
	return h
}

func (h *holdingStore) holdIf(f func(r *http.Request) bool) { h.hold.Store(&f) }

func (h *holdingStore) waitHeld(t *testing.T) {
	t.Helper()
	select {
	case <-h.held:
	case <-time.After(10 * time.Second):
		t.Fatal("no request waits")
	}
}

// lead makes m the leader until the end of the test.
func lead(t *testing.T, m *Manager) *Manager {
	m.SetLeader(true)
	t.Cleanup(func() { m.SetLeader(false) })
	return m
}

func (env *testEnv) record(t *testing.T, id string) *structs.BackupRecord {
	t.Helper()
	record, err := env.store.BackupByID(nil, id)
	must.NoError(t, err)
	return record
}

// A deletion that stopped after the first of two destinations is finished later, although
// the folder on the first one is gone by then.
func TestManager_StoppedDeletionIsFinished(t *testing.T) {
	ci.Parallel(t)
	env := newTestEnv(t, 1024)
	cfg := env.config("primary")
	dir := t.TempDir()
	cfg.Destinations = append([]*DestinationConfig{{
		Name: "dir", Type: DestinationTypeDirectory, Path: dir, Prefix: "/", Prune: true,
	}}, cfg.Destinations...)
	cfg.Retention = &RetentionConfig{}
	m := lead(t, New(cfg, env.deps))
	first, err := m.Save(SaveOptions{Pin: true}) // the retention would delete it at once
	must.NoError(t, err)
	_, err = m.Update(first.ID, func(r *structs.BackupRecord) error { r.Pinned = false; return nil })
	must.NoError(t, err)

	env.s3.SetFailing(true)
	_, err = m.Delete(first.ID)
	must.Error(t, err)
	record := env.record(t, first.ID)
	must.Eq(t, structs.BackupStatusDeleting, record.Status)
	must.False(t, record.Usable())
	entries, err := os.ReadDir(dir)
	must.NoError(t, err)
	must.Len(t, 1, entries) // latest.json
	env.s3.SetFailing(false)

	second, err := m.Save(SaveOptions{Pin: true})
	must.NoError(t, err)
	must.Eq(t, []string{second.ID}, env.backupIDs(t))
	for _, key := range env.s3.Keys("bucket-primary") {
		must.StrNotContains(t, key, first.ID)
	}
}

// Nobody can pin, label or restore a backup while its objects are being deleted, and the
// manifest does not come back.
func TestManager_NoUseDuringTheDeletion(t *testing.T) {
	ci.Parallel(t)
	env := newTestEnv(t, 1024)
	store := newHoldingStore(t, env.s3)
	cfg := env.config("primary")
	cfg.Destinations[0].Endpoint = store.URL
	cfg.Retention = &RetentionConfig{}
	m := lead(t, New(cfg, env.deps))
	record, err := m.Save(SaveOptions{Pin: true})
	must.NoError(t, err)
	record, err = m.Update(record.ID, func(r *structs.BackupRecord) error { r.Pinned = false; return nil })
	must.NoError(t, err)

	store.holdIf(func(r *http.Request) bool { return r.Method == http.MethodPost || r.Method == http.MethodDelete })
	deleted := make(chan error, 1)
	go func() {
		_, err := m.Delete(record.ID)
		deleted <- err
	}()
	store.waitHeld(t)
	_, err = m.Update(record.ID, func(r *structs.BackupRecord) error { r.Pinned = true; return nil })
	must.ErrorIs(t, err, ErrNoRecord)
	_, err = m.UseForRestore(record, func() (uint64, error) { t.Fatal("a restore is recorded"); return 0, nil })
	must.ErrorIs(t, err, ErrNoRecord)
	close(store.letGo)
	must.NoError(t, <-deleted)

	must.Nil(t, env.record(t, record.ID))
	must.Eq(t, []string{"norca/eu/" + LatestKey}, env.s3.Keys("bucket-primary"))
	_, err = m.Update(record.ID, func(r *structs.BackupRecord) error { r.Pinned = true; return nil })
	must.ErrorIs(t, err, ErrNoRecord)
	must.Nil(t, env.record(t, record.ID))
}

// The retention looks at the pin again right before it deletes.
func TestManager_PinDuringTheRetention(t *testing.T) {
	ci.Parallel(t)
	env := newTestEnv(t, 16)
	cfg := env.config("primary")
	cfg.Retention = &RetentionConfig{}
	m := lead(t, New(cfg, env.deps))
	record, err := m.Save(SaveOptions{Pin: true})
	must.NoError(t, err)
	_, dests, err := m.configAndDestinations()
	must.NoError(t, err)
	_, err = m.deleteLocked(t.Context(), cfg, dests, record.ID, false)
	must.ErrorContains(t, err, "is pinned")
	must.Eq(t, structs.BackupStatusComplete, env.record(t, record.ID).Status)
}
