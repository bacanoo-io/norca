// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// blockedVMImageWarnings returns what whoever writes a source has to know about
// blocked images. before is the source as it is stored, nil for a new one, and
// after is the one that is written, nil if it is deleted. later is set if the
// deletion only marks it: it blocks its images until it is gone.
func blockedVMImageWarnings(snap *state.StateSnapshot, name string, before, after *structs.CustomObject, later bool) ([]string, error) {
	stores, err := vmStores(snap)
	if err != nil {
		return nil, err
	}
	elsewhere := make(map[string]bool)
	for _, store := range stores {
		if store.Name != name {
			maps.Copy(elsewhere, blockedVMDigestSet(store))
		}
	}
	was, is := blockedVMDigestSet(before), blockedVMDigestSet(after)
	added, removed := maps.Clone(is), maps.Clone(was)
	maps.DeleteFunc(added, func(digest string, _ bool) bool { return was[digest] || elsewhere[digest] })
	maps.DeleteFunc(removed, func(digest string, _ bool) bool { return is[digest] || elsewhere[digest] })

	var warnings []string
	if after != nil {
		var names []string
		images, _ := after.Spec["image"].(map[string]any)
		for name, value := range images {
			image, _ := value.(map[string]any)
			if digest, _ := image["checksum"].(string); is[digest] || elsewhere[digest] {
				names = append(names, name)
			}
		}
		if len(names) > 0 {
			slices.Sort(names)
			warnings = append(warnings, "no VM starts from these images of the source, because they are blocked: "+firstOf(names))
		}
	}
	if len(added) > 0 {
		used, err := vmDigestUse(snap, added)
		if err != nil {
			return nil, err
		}
		warnings = append(warnings, used...)
	}
	if len(removed) > 0 {
		text := "nothing blocks these digests any more"
		if later {
			text = "as soon as the VMStore is gone, nothing blocks these digests"
		}
		warnings = append(warnings, text+", so VMs start from them again: "+firstOf(slices.Sorted(maps.Keys(removed))))
	}
	return warnings, nil
}

// vmDigestUse says how many allocations with one of the digests have not ended, and
// how many jobs that wait for their next start have one.
func vmDigestUse(snap *state.StateSnapshot, digests map[string]bool) ([]string, error) {
	uses := func(tg *structs.TaskGroup) bool {
		return slices.ContainsFunc(tg.Tasks, func(task *structs.Task) bool {
			digest, _ := task.Config["image_digest"].(string)
			return isVMTask(task) && digests[digest]
		})
	}

	allocs, err := snap.Allocs(nil, state.SortDefault)
	if err != nil {
		return nil, err
	}
	notEnded := 0
	for raw := allocs.Next(); raw != nil; raw = allocs.Next() {
		alloc := raw.(*structs.Allocation)
		if alloc.ClientTerminalStatus() || alloc.Job == nil {
			continue
		}
		if tg := alloc.Job.LookupTaskGroup(alloc.TaskGroup); tg != nil && uses(tg) {
			notEnded++
		}
	}

	jobs, err := snap.Jobs(nil)
	if err != nil {
		return nil, err
	}
	waiting := 0
	for raw := jobs.Next(); raw != nil; raw = jobs.Next() {
		job := raw.(*structs.Job)
		// An instance of a periodic or parameterized job does not start twice.
		if job.ParentID == "" && (job.Stop || job.IsPeriodic() || job.IsParameterized()) && slices.ContainsFunc(job.TaskGroups, uses) {
			waiting++
		}
	}

	var texts []string
	if notEnded > 0 {
		texts = append(texts, fmt.Sprintf("allocations that have not ended with a digest that is blocked now: %d. This counts those that run, "+
			"those that wait for their start (pending) and those on a node that is not connected (unknown). A VM that runs goes on. "+
			"One that has not started does not start, and one that ends does not come back, also after a crash, a drain or the loss of its node: "+
			"submit their jobs with another image", notEnded))
	}
	if waiting > 0 {
		texts = append(texts, fmt.Sprintf("periodic, parameterized and stopped jobs with a digest that is blocked now: %d. "+
			"They start no VM until they have another image", waiting))
	}
	return texts, nil
}

// firstOf returns the first texts of a list that can be long.
func firstOf(texts []string) string {
	const most = 5
	if more := len(texts) - most; more > 0 {
		return fmt.Sprintf("%s and %d more", strings.Join(texts[:most], ", "), more)
	}
	return strings.Join(texts, ", ")
}

// vmStores returns the sources of images.
func vmStores(snap *state.StateSnapshot) ([]*structs.CustomObject, error) {
	iter, err := snap.CustomObjects(nil, structs.VMGroup, structs.VMStoreKind, "", state.SortDefault)
	if err != nil {
		return nil, err
	}
	var stores []*structs.CustomObject
	for raw := iter.Next(); raw != nil; raw = iter.Next() {
		stores = append(stores, raw.(*structs.CustomObject))
	}
	return stores, nil
}

// blockedVMDigests returns the digests that a source blocks. It reads them alone:
// a source whose other parts cannot be read blocks them too.
func blockedVMDigests(store *structs.CustomObject) []string {
	if store == nil {
		return nil
	}
	values, _ := store.Spec["blocked"].([]any)
	digests := make([]string, 0, len(values))
	for _, value := range values {
		if digest, ok := value.(string); ok {
			digests = append(digests, digest)
		}
	}
	return digests
}

func blockedVMDigestSet(store *structs.CustomObject) map[string]bool {
	set := make(map[string]bool)
	for _, digest := range blockedVMDigests(store) {
		set[digest] = true
	}
	return set
}
