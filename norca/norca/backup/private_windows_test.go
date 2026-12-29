// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package backup

import (
	"path/filepath"
	"testing"
	"unsafe"

	"github.com/shoenig/test/must"
	"golang.org/x/sys/windows"

	"github.com/bacanoo-io/norca/norca/ci"
)

// The rights stay when those of the parent change later, and go to what is in the directory.
func TestMkdirPrivate(t *testing.T) {
	ci.Parallel(t)
	parent := t.TempDir()
	dir := filepath.Join(parent, "copy")
	must.NoError(t, mkdirPrivate(dir))
	openToAll(t, parent)
	must.True(t, private(t, dir))

	sd, err := windows.GetNamedSecurityInfo(dir, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	must.NoError(t, err)
	dacl, _, err := sd.DACL()
	must.NoError(t, err)
	must.Eq(t, 3, dacl.AceCount)
	for i := range uint32(dacl.AceCount) {
		var ace *windows.ACCESS_ALLOWED_ACE
		must.NoError(t, windows.GetAce(dacl, i, &ace))
		must.Eq(t, windows.OBJECT_INHERIT_ACE|windows.CONTAINER_INHERIT_ACE, int(ace.Header.AceFlags))
	}
}

// openToAll gives everybody all rights on a directory and what is made in it, as a disk of its
// own often does.
func openToAll(t *testing.T, dir string) {
	t.Helper()
	sd, err := windows.SecurityDescriptorFromString("D:(A;OICI;FA;;;WD)")
	must.NoError(t, err)
	dacl, _, err := sd.DACL()
	must.NoError(t, err)
	must.NoError(t, windows.SetNamedSecurityInfo(dir, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION, nil, nil, dacl, nil))
}

// private reports whether only the user, the system and its administrators have rights on a file.
func private(t *testing.T, file string) bool {
	t.Helper()
	sd, err := windows.GetNamedSecurityInfo(file, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	must.NoError(t, err)
	dacl, _, err := sd.DACL()
	must.NoError(t, err)
	must.NotNil(t, dacl)
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	must.NoError(t, err)
	mine := false
	for i := range uint32(dacl.AceCount) {
		var ace *windows.ACCESS_ALLOWED_ACE
		must.NoError(t, windows.GetAce(dacl, i, &ace))
		sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
		switch {
		case sid.Equals(user.User.Sid):
			mine = true
		case sid.IsWellKnown(windows.WinLocalSystemSid), sid.IsWellKnown(windows.WinBuiltinAdministratorsSid):
		default:
			return false
		}
	}
	return mine
}
