// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package virttest

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/bacanoo-io/norca/norca/drivers/vm/virt"
	"github.com/shoenig/test/must"
)

func TestDisks(t *testing.T) {
	d := NewDisks()
	dir := t.TempDir()
	image, base, root := filepath.Join(dir, "image"), filepath.Join(dir, "base"), filepath.Join(dir, "root")
	must.NoError(t, os.WriteFile(image, []byte("content"), 0o600))

	// A file that the fake did not make is as large as its content.
	size, err := d.Inspect(t.Context(), image, "raw")
	must.NoError(t, err)
	must.Eq(t, 7, size)

	must.NoError(t, d.Convert(t.Context(), image, "raw", base, virt.GiB))
	size, err = d.Inspect(t.Context(), base, d.Name())
	must.NoError(t, err)
	must.Eq(t, 7, size)

	shared, err := d.Clone(t.Context(), base, root, 100*virt.GiB)
	must.NoError(t, err)
	must.False(t, shared)
	size, err = d.Inspect(t.Context(), root, d.Name())
	must.NoError(t, err)
	must.Eq(t, 100*virt.GiB, size)
	content, err := os.ReadFile(root)
	must.NoError(t, err)
	must.StrHasSuffix(t, "\ncontent", string(content))

	d.Shared = true
	shared, err = d.Clone(t.Context(), base, root+"2", 7)
	must.NoError(t, err)
	must.True(t, shared)
}

func TestDisks_Refuse(t *testing.T) {
	d := NewDisks()
	dir := t.TempDir()
	image, base, dst := filepath.Join(dir, "image"), filepath.Join(dir, "base"), filepath.Join(dir, "dst")
	must.NoError(t, os.WriteFile(image, []byte("content"), 0o600))
	must.NoError(t, d.Convert(t.Context(), image, "raw", base, virt.GiB))

	_, err := d.Clone(t.Context(), image, dst, 100)
	must.ErrorContains(t, err, "was not converted")
	_, err = d.Clone(t.Context(), base, dst, 6)
	must.ErrorContains(t, err, "smaller")
	_, err = d.Clone(t.Context(), base, image, 100)
	must.ErrorIs(t, err, os.ErrExist)
	must.ErrorIs(t, d.Convert(t.Context(), image, "raw", base, virt.GiB), os.ErrExist)
	_, err = d.Inspect(t.Context(), dst, "raw")
	must.ErrorIs(t, err, os.ErrNotExist)

	// The disk may take exactly this much, and nothing stays of one that needs more.
	content, err := os.ReadFile(base)
	must.NoError(t, err)
	for _, most := range []int64{int64(len(content)) - 1, 0, -1} {
		must.ErrorIs(t, d.Convert(t.Context(), image, "raw", dst, most), virt.ErrNeedsMore)
		_, err = os.Stat(dst)
		must.ErrorIs(t, err, os.ErrNotExist)
	}
	must.NoError(t, d.Convert(t.Context(), image, "raw", dst, int64(len(content))))
	must.NoError(t, os.Remove(dst))

	broken := errors.New("broken")
	d.Fail("Clone", broken)
	_, err = d.Clone(t.Context(), base, dst, 100)
	must.ErrorIs(t, err, broken)
	_, err = os.Stat(dst)
	must.ErrorIs(t, err, os.ErrNotExist)
}
