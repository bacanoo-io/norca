// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package state

import "fmt"

// unreadable is the error of a client state that does not open. An empty state
// would let the agent start, but what is on the disk may still be of use: what
// happens to it is for the operator to decide.
func unreadable(path string, err error) error {
	return fmt.Errorf("failed to open the client state %s: %w. If a file is damaged, move %s to another place and start the agent again. "+
		"The client then stops what is left of its allocations, and starts them again", path, err, path)
}
