// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// An administrator blocks an image by its digest, in the list "blocked" of any
// VMStore. No VM starts from it then, from whichever source and in whichever
// namespace.
//
// The servers refuse what would start such a VM: checkBlockedVMImages is asked
// on every way to a new version, count or instance of a job. That is for whoever
// reads the answer. What holds is that each node asks before each start
// (VM.ImageSource): the list can change after a job was stored, and the scheduler
// does not know it.

// blockedVMImageError says that a VM would start from a blocked image.
type blockedVMImageError struct{ text string }

func (e *blockedVMImageError) Error() string { return e.text }

// checkBlockedVMImage returns a *blockedVMImageError if the image of a VM is
// blocked. It names the VMStore only if the namespace can use it: for all others
// that source is not there. Any other error is one of the state.
func checkBlockedVMImage(snap *state.StateSnapshot, namespace string, config *structs.VMTaskConfig) error {
	if config.ImageDigest == "" {
		return nil
	}
	stores, err := vmStores(snap)
	if err != nil {
		return err
	}
	image := "the image"
	if _, _, err := structs.ParseVMImageName(config.Image); err == nil { // else it can be an address with a password
		image += fmt.Sprintf(" %q", config.Image)
	}
	blocked := false
	for _, store := range stores {
		if !slices.Contains(structs.BlockedVMImages(store), config.ImageDigest) {
			continue
		}
		blocked = true
		if vmStoreAllows(store, namespace) {
			return &blockedVMImageError{fmt.Sprintf("%s is blocked by the administrator (VMStore %q)", image, store.Name)}
		}
	}
	if blocked {
		return &blockedVMImageError{image + " is blocked by an administrator"}
	}
	return nil
}

// checkBlockedVMImages returns a *blockedVMImageError if the job would start a VM
// from a blocked image. stored is the job as it is now, nil for a new one. Rerun
// starts all of a batch job again.
//
// What only stops VMs or leaves them alone passes: a VM that runs already goes on,
// and its owner must be able to make the job smaller and to change its other
// groups.
func checkBlockedVMImages(snap *state.StateSnapshot, stored, job *structs.Job, rerun bool) error {
	if job.Stop || !jobHasVM(job) {
		return nil
	}
	var texts []string
	for _, tg := range job.TaskGroups {
		if !startsVMs(stored, job, tg, rerun) {
			continue
		}
		for _, task := range tg.Tasks {
			if !isVMTask(task) {
				continue
			}
			config, _ := structs.ParseVMTaskConfig(task.Config) // other faults were found before
			switch err := checkBlockedVMImage(snap, job.Namespace, config).(type) {
			case nil:
			case *blockedVMImageError:
				texts = append(texts, vmError(tg.Name, task.Name, err).Error())
			default:
				return err
			}
		}
	}
	if len(texts) == 0 {
		return nil
	}
	return &blockedVMImageError{strings.Join(texts, "; ")}
}

// validateBlockedVMImages is checkBlockedVMImages for a job that is only looked at, with the
// counts that Job.Register would give it. A job that is wrong otherwise can miss what the
// comparison with the stored job needs, so it is only checked if it is new.
func (s *Server) validateBlockedVMImages(job *structs.Job, valid bool) error {
	if !jobHasVM(job) {
		return nil
	}
	snap, err := s.State().Snapshot()
	if err != nil {
		return err
	}
	stored, err := snap.JobByID(nil, job.Namespace, job.ID)
	if err != nil {
		return err
	}
	if stored != nil && !valid {
		return nil
	}
	job = job.Copy()
	keepScaledCounts(stored, job, false, false)
	return checkBlockedVMImages(snap, stored, job, false)
}

// blockedRevert says why an automatic revert from the current version of a job to
// another one would start a VM from a blocked image, "" if it does not.
func (s *Server) blockedRevert(current, target *structs.Job) string {
	snap, err := s.State().Snapshot()
	if err == nil {
		err = checkBlockedVMImages(snap, current, target, false)
	}
	if blocked, ok := errors.AsType[*blockedVMImageError](err); ok {
		return blocked.Error()
	}
	if err != nil {
		// The nodes ask again before they start a VM
		s.logger.Error("failed to look for blocked images before a revert", "job_id", target.ID, "namespace", target.Namespace, "error", err)
	}
	return ""
}

// refusedIfBlocked gives the error of checkBlockedVMImages for a caller of the API
// the status of a refused job.
func refusedIfBlocked(err error) error {
	if _, ok := errors.AsType[*blockedVMImageError](err); ok {
		return refused(err)
	}
	return err
}

// startsVMs reports whether the job starts tasks of the group that the stored job
// does not run: the group is new, it is larger, or its change replaces or moves
// its allocations.
func startsVMs(stored, job *structs.Job, tg *structs.TaskGroup, rerun bool) bool {
	if tg.Count == 0 {
		return false
	}
	if stored == nil || stored.Stop || rerun {
		return true
	}
	old := stored.LookupTaskGroup(tg.Name)
	return old == nil || tg.Count > old.Count ||
		structs.TasksUpdated(stored, job, tg.Name).Modified || placementChanged(stored, job, old, tg)
}

// placementChanged reports whether the allocations of a group can have to go to
// other nodes.
func placementChanged(stored, job *structs.Job, old, tg *structs.TaskGroup) bool {
	constraints := func(job *structs.Job, tg *structs.TaskGroup) []*structs.Constraint {
		all := slices.Concat(job.Constraints, tg.Constraints)
		for _, task := range tg.Tasks {
			all = append(all, task.Constraints...)
		}
		return all
	}
	return stored.NodePool != job.NodePool || !slices.Equal(stored.Datacenters, job.Datacenters) ||
		!slices.EqualFunc(constraints(stored, old), constraints(job, tg), (*structs.Constraint).Equal)
}
