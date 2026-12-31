// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package store

import "os"

// ownerOf: here a user has no number, and VMs run on Linux only.
func ownerOf(os.FileInfo) int { return os.Geteuid() }
