// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build !linux

package executor

import "github.com/hashicorp/go-hclog"

// removeContainers does nothing: only Linux has containers of an executor.
func removeContainers(hclog.Logger, string) (known, stopped bool, err error) {
	return false, false, nil
}
