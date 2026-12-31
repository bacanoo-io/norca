// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build !linux

package vm

import (
	"errors"
	"os"
)

// openHost says that no VM can run here.
func openHost(*Config) (*Host, error) { return nil, errors.New("VMs run only on Linux") }

func makeRunDir(dir string) error { return os.MkdirAll(dir, 0o711) }

func giveToGroup(*os.File, int) error { return nil }
