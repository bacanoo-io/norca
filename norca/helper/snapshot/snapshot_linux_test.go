// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package snapshot

import (
	"crypto/rand"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/hashicorp/go-hclog"
	"github.com/stretchr/testify/require"
)

// A snapshot that does not fit on the disk gives its space back at once.
func TestSnapshot_New_FullDisk(t *testing.T) {
	tmp := t.TempDir()
	if err := syscall.Mount("tmpfs", tmp, "tmpfs", 0, "size=2m"); err != nil {
		t.Skipf("no right to mount: %v", err)
	}
	t.Cleanup(func() { _ = syscall.Unmount(tmp, syscall.MNT_DETACH) })

	r, _ := makeRaft(t, filepath.Join(t.TempDir(), "raft"))
	defer r.Shutdown()
	for range 40 {
		b := make([]byte, 100<<10)
		_, _ = rand.Read(b)
		require.NoError(t, r.Apply(b, time.Second).Error())
	}

	t.Setenv("TMPDIR", tmp)
	_, err := New(hclog.NewNullLogger(), r)
	require.ErrorContains(t, err, syscall.ENOSPC.Error())

	var st syscall.Statfs_t
	require.NoError(t, syscall.Statfs(tmp, &st))
	require.Equal(t, st.Blocks, st.Bfree, "the space of the snapshot is still taken")
	files, err := os.ReadDir(tmp)
	require.NoError(t, err)
	require.Empty(t, files)
}
