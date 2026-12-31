// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build !linux

package vm

import (
	"errors"
	"os"

	"github.com/hashicorp/go-hclog"

	"github.com/bacanoo-io/norca/norca/drivers/vm/virt"
)

// openHost says that no VM can run here.
func openHost(*Config, hclog.Logger) (*Host, error) { return nil, errors.New("VMs run only on Linux") }

func runningVMs() ([]virt.VMID, error) { return nil, nil }

func makeRunDir(dir string) error { return os.MkdirAll(dir, 0o711) }

func giveToGroup(*os.File, int) error { return nil }
