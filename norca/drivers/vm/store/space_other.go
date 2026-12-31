// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build !linux

package store

import "errors"

// spaceOf: VMs run on Linux only. The tests bring a space of their own.
func spaceOf(string) (fileSystem, error) { return fileSystem{}, errors.ErrUnsupported }
