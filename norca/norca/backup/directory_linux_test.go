// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package backup

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// pipeAt makes a named pipe: opening it waits for a writer, as every call waits on a
// network mount whose server is gone.
func pipeAt(t *testing.T, file string) (letGo func()) {
	must.NoError(t, os.MkdirAll(filepath.Dir(file), 0o700))
	must.NoError(t, syscall.Mkfifo(file, 0o600))
	return func() {
		w, err := os.OpenFile(file, os.O_WRONLY, 0)
		must.NoError(t, err)
		w.Close()
	}
}

func TestDirDestination_Hangs(t *testing.T) {
	ci.Parallel(t)
	d, _ := testDirDestination(t)
	letGo := pipeAt(t, filepath.Join(d.root, "pipe"))
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	_, err := d.Get(ctx, "pipe")
	must.ErrorIs(t, err, context.DeadlineExceeded)
	must.ErrorContains(t, err, "does not answer")

	// Nothing else waits, or leaves another goroutine behind.
	start := time.Now()
	must.ErrorContains(t, d.Put(t.Context(), "a", strings.NewReader("x"), -1, ""), "does not answer")
	must.ErrorContains(t, d.DeletePrefix(t.Context(), "2026/"), "does not answer")
	_, err = d.Get(t.Context(), "a")
	must.ErrorContains(t, err, "does not answer")
	_, err = d.Size(t.Context(), "a")
	must.ErrorContains(t, err, "does not answer")
	_, err = d.exists(t.Context(), "a")
	must.ErrorContains(t, err, "does not answer")
	_, err = d.AbortIncompleteUploads(t.Context(), "")
	must.ErrorContains(t, err, "does not answer")
	_, err = d.BackupKeys(t.Context())
	must.ErrorContains(t, err, "does not answer")
	must.Less(t, time.Second, time.Since(start))

	letGo()
	<-d.hanging
	must.NoError(t, d.Put(t.Context(), "a", strings.NewReader("x"), -1, ""))
	must.Eq(t, []string{"a", "pipe"}, files(t, d.root))
}

// The read of an object hangs, not the open.
func TestDirDestination_ReadHangs(t *testing.T) {
	ci.Parallel(t)
	file := filepath.Join(t.TempDir(), "pipe")
	must.NoError(t, syscall.Mkfifo(file, 0o600))
	f, err := os.OpenFile(file, os.O_RDWR, 0)
	must.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	r := readAhead(ctx, f)
	_, err = r.Read(make([]byte, 1))
	must.ErrorIs(t, err, context.DeadlineExceeded)
	f.Close()
	must.NoError(t, r.Close())
}

// A backup and the retention go on with the other destination.
func TestManager_HangingDirectory(t *testing.T) {
	ci.Parallel(t)
	env := newTestEnv(t, 1024)
	cfg, dir := env.dirTestConfig(t)
	cfg.Retention = &RetentionConfig{MinKeep: 1, KeepFailed: 1}
	m := lead(t, New(cfg, env.deps))
	first, err := m.Save(SaveOptions{})
	must.NoError(t, err)
	must.Eq(t, structs.BackupStatusComplete, first.Status)

	cfg.Timeout = time.Second
	must.NoError(t, m.SetConfig(cfg))
	letGo := pipeAt(t, filepath.Join(dir, "norca", "eu", "pipe"))
	defer letGo()
	local, err := m.Destination(cfg.Destinations[0].Name)
	must.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
	defer cancel()
	_, err = local.Get(ctx, "pipe")
	must.ErrorContains(t, err, "does not answer")

	second, err := m.Save(SaveOptions{})
	must.NoError(t, err)
	must.Eq(t, structs.BackupStatusPartial, second.Status)
	must.StrContains(t, second.StatusDescription, "does not answer")
	must.SliceLen(t, 1, second.VerifiedDestinations())
	must.Eq(t, structs.BackupStatusComplete, env.record(t, first.ID).Status) // not deleted from one of two
}
