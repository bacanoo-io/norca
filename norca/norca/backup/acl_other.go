// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build !linux

package backup

import "os"

// hasACL looks for the access control list of a directory on Linux only.
func hasACL(*os.Root) (bool, error) { return false, nil }
