// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package backup

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io/fs"
	"math"
	"os"
	"testing"

	"github.com/shoenig/test/must"
	"golang.org/x/sys/unix"

	"github.com/bacanoo-io/norca/norca/ci"
)

// letWrite gives another user the right to write to a directory with an access control list. The
// mask is the most that the list gives to anybody but the owner.
func letWrite(t *testing.T, dir string, mask uint16) {
	t.Helper()
	type entry struct {
		Tag, Rights uint16
		ID          uint32
	}
	var list bytes.Buffer
	must.NoError(t, binary.Write(&list, binary.LittleEndian, uint32(2))) // the version of the format
	must.NoError(t, binary.Write(&list, binary.LittleEndian, []entry{
		{0x01, 7, math.MaxUint32}, // the owner
		{0x02, 7, 1},              // the user with the ID 1
		{0x04, 5, math.MaxUint32}, // the group
		{0x10, mask, math.MaxUint32},
		{0x20, 5, math.MaxUint32}, // all others
	}))
	err := unix.Setxattr(dir, aclAttr, list.Bytes(), 0)
	if errors.Is(err, unix.ENOTSUP) {
		t.Skip("the file system of the test has no access control lists")
	}
	must.NoError(t, err)
}

// The mode of a directory with an access control list does not tell who can write to it: it looks as
// one that only the group of the user can write to.
func TestCopyDir_AccessControlList(t *testing.T) {
	ci.Parallel(t)
	for name, tc := range map[string]struct {
		mask uint16
		mode fs.FileMode
		err  string
	}{
		"another user can write":  {7, 0o775, "others may write to it by its access control list (ACL): name a new directory"},
		"the mask does not allow": {5, 0o755, ""},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			root, err := os.OpenRoot(dir)
			must.NoError(t, err)
			defer root.Close()
			has, err := hasACL(root)
			must.NoError(t, err)
			must.False(t, has)

			letWrite(t, dir, tc.mask)
			has, err = hasACL(root)
			must.NoError(t, err)
			must.True(t, has)
			info, err := os.Stat(dir)
			must.NoError(t, err)
			must.Eq(t, tc.mode, info.Mode().Perm())

			d, err := openCopyDir(t.Context(), dir)
			if tc.err != "" {
				must.EqError(t, err, tc.err)
				return
			}
			must.NoError(t, err)
			d.close()
		})
	}
}
