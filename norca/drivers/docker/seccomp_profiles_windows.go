// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package docker

import "errors"

func checkOnlyRootWrites(string) error {
	return errors.New("there are no seccomp profiles on Windows")
}
