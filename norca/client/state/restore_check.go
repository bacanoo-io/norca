// Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package state

import (
	"errors"
	"fmt"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// ErrNoAllocation is the error of GetAllAllocations for an allocation of which
// only other values are stored: one was written after the allocation was
// deleted, or the deletion did not come to its end.
var ErrNoAllocation = errors.New("the state has no allocation")

// usableAllocEntry checks an allocation read back from the client state
// before anything uses it, and canonicalizes it. A damaged or partly written
// state file can decode into an entry without an allocation, without a job,
// or with a job that lacks the allocation's group; the restore code and the
// alloc runner dereference all three. Such an entry is reported as an error of
// that allocation instead, so that the client skips it as it skips entries
// that fail to decode.
func usableAllocEntry(allocID string, ae *allocEntry) (*structs.Allocation, error) {
	if ae == nil || ae.Alloc == nil {
		return nil, errors.New("stored entry has no allocation")
	}
	alloc := ae.Alloc
	if alloc.ID != allocID {
		return nil, fmt.Errorf("stored allocation has the ID %q", alloc.ID)
	}
	if alloc.Job == nil {
		return nil, errors.New("stored allocation has no job")
	}
	if alloc.Job.LookupTaskGroup(alloc.TaskGroup) == nil {
		return nil, fmt.Errorf("stored job has no task group %q", alloc.TaskGroup)
	}

	// Handle upgrade path
	alloc.Canonicalize()
	alloc.Job.Canonicalize()
	return alloc, nil
}
