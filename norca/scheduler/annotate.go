// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"strconv"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

const (
	AnnotationForcesCreate            = "forces create"
	AnnotationForcesDestroy           = "forces destroy"
	AnnotationForcesInplaceUpdate     = "forces in-place update"
	AnnotationForcesDestructiveUpdate = "forces create/destroy update"
)

// UpdateTypes denote the type of update to occur against the task group.
const (
	UpdateTypeIgnore            = "ignore"
	UpdateTypeCreate            = "create"
	UpdateTypeDestroy           = "destroy"
	UpdateTypeMigrate           = "migrate"
	UpdateTypeCanary            = "canary"
	UpdateTypeInplaceUpdate     = "in-place update"
	UpdateTypeDestructiveUpdate = "create/destroy update"

	// UpdateTypeInterrupted is for the work of a batch job that was interrupted and is not
	// done again (Norca).
	UpdateTypeInterrupted = "interrupted"

	// UpdateTypeFailed is for the work of a batch job that failed, has no attempt left, and is
	// not done again for the same reason
	UpdateTypeFailed = "stay failed"

	// UpdateTypeDone is for the work of a batch job that is done and stays so, and
	// UpdateTypeRerun for what is started once more (Norca).
	UpdateTypeDone  = "stay done"
	UpdateTypeRerun = "run again"
)

// Annotate takes the diff between the old and new version of a Job, the
// scheduler's plan annotations and will add annotations to the diff to aide
// human understanding of the plan.
//
// Currently the things that are annotated are:
// * Task group changes will be annotated with:
//   - Count up and count down changes
//   - Update counts (creates, destroys, migrates, etc)
//
// * Task changes will be annotated with:
//   - forces create/destroy update
//   - forces in-place update
//
// The plan is the one that the scheduler made, and the jobs are the two versions of the diff
// (Norca). A change of a task is marked by what happens to its allocation: the tasks of a group
// restart together, so a task whose own change needs no restart is marked as the others are.
func Annotate(diff *structs.JobDiff, plan *structs.Plan, before, after *structs.Job) error {
	tgDiffs := diff.TaskGroups
	if len(tgDiffs) == 0 {
		return nil
	}
	if plan == nil {
		plan = new(structs.Plan)
	}

	// The groups with an allocation that the plan stops for an update
	stopped := make(map[string]bool)
	for _, allocs := range plan.NodeUpdate {
		for _, alloc := range allocs {
			if alloc.DesiredDescription == allocUpdating {
				stopped[alloc.TaskGroup] = true
			}
		}
	}

	for _, tgDiff := range tgDiffs {
		restarts := stopped[tgDiff.Name] || groupRestarts(plan.Annotations, before, after, tgDiff.Name)
		if err := annotateTaskGroup(tgDiff, plan.Annotations, restarts); err != nil {
			return err
		}
	}

	return nil
}

// groupRestarts returns whether the change of the job replaces allocations of the group. The
// comparison of the scheduler decides, and the plan it made: an allocation is replaced too
// when its node does not fit the new version (Norca). One of a system job is only stopped
// then, which the numbers do not tell from a lost one, see Annotate.
func groupRestarts(annotations *structs.PlanAnnotations, before, after *structs.Job, group string) bool {
	if annotations != nil {
		// A deployment places canaries only for allocations that it will replace
		if u := annotations.DesiredTGUpdates[group]; u != nil && u.DestructiveUpdate+u.Canary > 0 {
			return true
		}
	}
	if before == nil || after == nil || before.LookupTaskGroup(group) == nil || after.LookupTaskGroup(group) == nil {
		return false
	}
	return structs.TasksUpdated(after, before, group).Modified
}

// annotateTaskGroup takes a task group diff and annotates it. restarts is whether the
// allocations of the group are replaced.
func annotateTaskGroup(diff *structs.TaskGroupDiff, annotations *structs.PlanAnnotations, restarts bool) error {
	// Annotate the updates
	if annotations != nil {
		tg, ok := annotations.DesiredTGUpdates[diff.Name]
		if ok {
			if diff.Updates == nil {
				diff.Updates = make(map[string]uint64, 6)
			}

			if tg.Ignore != 0 {
				diff.Updates[UpdateTypeIgnore] = tg.Ignore
			}
			if tg.Place != 0 {
				diff.Updates[UpdateTypeCreate] = tg.Place
			}
			if tg.Migrate != 0 {
				diff.Updates[UpdateTypeMigrate] = tg.Migrate
			}
			if tg.Stop != 0 {
				diff.Updates[UpdateTypeDestroy] = tg.Stop
			}
			if tg.Canary != 0 {
				diff.Updates[UpdateTypeCanary] = tg.Canary
			}
			if tg.InPlaceUpdate != 0 {
				diff.Updates[UpdateTypeInplaceUpdate] = tg.InPlaceUpdate
			}
			if tg.DestructiveUpdate != 0 {
				diff.Updates[UpdateTypeDestructiveUpdate] = tg.DestructiveUpdate
			}
			if tg.Interrupted != 0 {
				diff.Updates[UpdateTypeInterrupted] = tg.Interrupted
			}
			if tg.Failed != 0 {
				diff.Updates[UpdateTypeFailed] = tg.Failed
			}
			if tg.Done != 0 {
				diff.Updates[UpdateTypeDone] = tg.Done
			}
			if tg.Rerun != 0 {
				diff.Updates[UpdateTypeRerun] = tg.Rerun
			}
		}
	}

	// Annotate the count
	if err := annotateCountChange(diff); err != nil {
		return err
	}

	// Annotate the tasks.
	taskDiffs := diff.Tasks
	if len(taskDiffs) == 0 {
		return nil
	}

	for _, taskDiff := range taskDiffs {
		annotateTask(taskDiff, diff, restarts)
	}

	return nil
}

// annotateCountChange takes a task group diff and annotates the count
// parameter.
func annotateCountChange(diff *structs.TaskGroupDiff) error {
	var countDiff *structs.FieldDiff
	for _, diff := range diff.Fields {
		if diff.Name == "Count" {
			countDiff = diff
			break
		}
	}

	// Didn't find
	if countDiff == nil {
		return nil
	}
	var oldV, newV int
	var err error
	if countDiff.Old == "" {
		oldV = 0
	} else {
		oldV, err = strconv.Atoi(countDiff.Old)
		if err != nil {
			return err
		}
	}

	if countDiff.New == "" {
		newV = 0
	} else {
		newV, err = strconv.Atoi(countDiff.New)
		if err != nil {
			return err
		}
	}

	if oldV < newV {
		countDiff.Annotations = append(countDiff.Annotations, AnnotationForcesCreate)
	} else if newV < oldV {
		countDiff.Annotations = append(countDiff.Annotations, AnnotationForcesDestroy)
	}

	return nil
}

// annotateTask takes a task diff and annotates it.
func annotateTask(diff *structs.TaskDiff, parent *structs.TaskGroupDiff, restarts bool) {
	if diff.Type == structs.DiffTypeNone {
		return
	}

	// The whole task group is changing
	if parent.Type == structs.DiffTypeAdded || parent.Type == structs.DiffTypeDeleted {
		if diff.Type == structs.DiffTypeAdded {
			diff.Annotations = append(diff.Annotations, AnnotationForcesCreate)
			return
		} else if diff.Type == structs.DiffTypeDeleted {
			diff.Annotations = append(diff.Annotations, AnnotationForcesDestroy)
			return
		}
	}

	if restarts {
		diff.Annotations = append(diff.Annotations, AnnotationForcesDestructiveUpdate)
	} else {
		diff.Annotations = append(diff.Annotations, AnnotationForcesInplaceUpdate)
	}
}
