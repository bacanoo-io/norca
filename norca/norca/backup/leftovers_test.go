// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package backup

import (
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// The backups lie in the root of the bucket, beside the objects of another program.
func TestS3Destination_RootOfTheBucket(t *testing.T) {
	ci.Parallel(t)
	const bucket = "bucket-primary"
	for _, prefix := range []string{"/", "norca/eu"} {
		t.Run(prefix, func(t *testing.T) {
			ci.Parallel(t)
			env := newTestEnv(t, 1024)
			cfg := env.config("primary")
			cfg.Destinations[0].Prefix = prefix
			cfg.Retention = &RetentionConfig{}
			root := strings.TrimPrefix(prefix+"/", "//")
			env.s3.PutObject(bucket, "other/data", []byte("x"))
			env.s3.PutObject(bucket, "norca/eu2/data", []byte("x"))
			env.s3.StartUpload(bucket, "other/upload")
			env.s3.StartUpload(bucket, root+"2026/01/01/20260101T000000Z-1/"+StateKey)
			m := lead(t, New(cfg, env.deps))

			record, err := m.Save(SaveOptions{Pin: true})
			must.NoError(t, err)
			_, err = m.Update(record.ID, func(r *structs.BackupRecord) error { r.Pinned = false; return nil })
			must.NoError(t, err)
			_, err = m.Delete(record.ID)
			must.NoError(t, err)
			must.Eq(t, []string{root + LatestKey, "norca/eu2/data", "other/data"}, sorted(env.s3.Keys(bucket), root+LatestKey))

			dest, err := m.Destination("primary")
			must.NoError(t, err)
			n, err := dest.AbortIncompleteUploads(t.Context(), "")
			must.NoError(t, err)
			must.One(t, n)
			must.One(t, env.s3.IncompleteUploads()) // the one of the other program
		})
	}
}

// sorted returns the keys with first at the front.
func sorted(keys []string, first string) []string {
	slices.SortFunc(keys, func(a, b string) int {
		switch first {
		case a:
			return -1
		case b:
			return 1
		}
		return strings.Compare(a, b)
	})
	return keys
}

func TestS3Destination_WholeBucketIsNotDeleted(t *testing.T) {
	ci.Parallel(t)
	env := newTestEnv(t, 16)
	cfg := env.config("primary")
	cfg.Destinations[0].Prefix = "/"
	env.s3.PutObject("bucket-primary", "other/data", []byte("x"))
	dest, err := New(cfg, env.deps).Destination("primary")
	must.NoError(t, err)
	must.ErrorContains(t, dest.DeletePrefix(t.Context(), ""), "whole bucket")
	must.Eq(t, []string{"other/data"}, env.s3.Keys("bucket-primary"))
}

// The leadership is lost when the state is uploaded and the keyring is not: nothing stays.
func TestManager_LeadershipLostDuringTheUpload(t *testing.T) {
	ci.Parallel(t)
	env := newTestEnv(t, 1024)
	store := newHoldingStore(t, env.s3)
	store.holdIf(func(r *http.Request) bool {
		return r.Method == http.MethodPost && strings.Contains(r.URL.Path, KeyringKey)
	})
	cfg := env.config("primary")
	cfg.Destinations[0].Endpoint = store.URL
	m := New(cfg, env.deps)
	m.SetLeader(true)
	saved := make(chan error, 1)
	go func() {
		_, err := m.Save(SaveOptions{})
		saved <- err
	}()
	store.waitHeld(t)
	must.Len(t, 1, env.s3.Keys("bucket-primary"))
	m.SetLeader(false)
	must.Error(t, <-saved)
	must.SliceEmpty(t, env.s3.Keys("bucket-primary"))
}

// The next leader removes what one that crashed left behind, but no backup, nothing that
// can still be written and nothing of others.
func TestManager_LeftoversOfAnotherLeader(t *testing.T) {
	ci.Parallel(t)
	env := newTestEnv(t, 16)
	cfg := env.config("primary", "dr")
	cfg.Destinations[1].Prune = false
	dir := t.TempDir()
	cfg.Destinations = append(cfg.Destinations, &DestinationConfig{
		Name: "dir", Type: DestinationTypeDirectory, Path: dir, Prefix: "/", Prune: true,
	})
	cfg.Enabled = true

	object := func(age time.Duration, index uint64, name string) string {
		folder, err := PathFor(NewID(time.Now().Add(-age), index))
		must.NoError(t, err)
		return path.Join(folder, name)
	}
	unfinished := []string{object(24*time.Hour, 1, StateKey), object(24*time.Hour, 1, KeyringKey)}
	recorded := object(24*time.Hour, 4, StateKey)
	keep := []string{
		object(24*time.Hour, 2, StateKey), // a whole backup without a record
		object(time.Minute, 3, StateKey),  // one that may still be written
		recorded,
		"notes/" + StateKey,
	}
	keep = append(keep, path.Join(path.Dir(keep[0]), ManifestKey))
	for _, key := range slices.Concat(unfinished, keep) {
		env.s3.PutObject("bucket-primary", "norca/eu/"+key, []byte("x"))
		env.s3.PutObject("bucket-dr", "norca/eu/"+key, []byte("x"))
		file := filepath.Join(dir, filepath.FromSlash(key))
		must.NoError(t, os.MkdirAll(filepath.Dir(file), 0o700))
		must.NoError(t, os.WriteFile(file, []byte("x"), 0o600))
	}
	id := path.Base(path.Dir(recorded))
	must.NoError(t, env.store.UpsertBackups(structs.MsgTypeTestSetup, env.index.Add(1), []*structs.BackupRecord{{
		ID: id, Path: path.Dir(recorded), Region: "eu", Trigger: structs.BackupTriggerManual, Status: structs.BackupStatusFailed,
		StartedAt: time.Now().Add(-24 * time.Hour),
	}}))

	lead(t, New(cfg, env.deps))
	must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool {
		records, err := env.store.BackupsList(nil)
		must.NoError(t, err)
		return len(records) == 2 // the scheduled one comes after the cleanup
	}), wait.Timeout(20*time.Second), wait.Gap(20*time.Millisecond)))

	local := files(t, dir)
	for _, key := range unfinished {
		must.SliceNotContains(t, env.s3.Keys("bucket-primary"), "norca/eu/"+key)
		must.SliceContains(t, env.s3.Keys("bucket-dr"), "norca/eu/"+key)
		must.SliceNotContains(t, local, key)
	}
	for _, key := range keep {
		must.SliceContains(t, env.s3.Keys("bucket-primary"), "norca/eu/"+key)
		must.SliceContains(t, local, key)
	}
}
