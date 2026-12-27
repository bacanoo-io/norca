// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package taskrunner

// fifoOwner knows no owner: Windows has no users of tasks with numbers.
func fifoOwner(string) (int, bool) { return 0, false }
