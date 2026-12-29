// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package backup

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

// aclAttr is where Linux keeps the access control list of a file. There is none if the list says no
// more than the mode does.
const aclAttr = "system.posix_acl_access"

// hasACL reports whether a directory has an access control list, which can give rights to more users
// and groups than its mode shows.
func hasACL(dir *os.Root) (bool, error) {
	f, err := dir.Open(".")
	if err != nil {
		return false, err
	}
	defer f.Close()
	size, err := unix.Fgetxattr(int(f.Fd()), aclAttr, nil)
	if errors.Is(err, unix.ENODATA) || errors.Is(err, unix.ENOTSUP) {
		return false, nil
	}
	return size > 0, err
}
