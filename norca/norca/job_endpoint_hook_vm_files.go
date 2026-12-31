// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"

	"github.com/bacanoo-io/norca/norca/client/taskenv"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// checkVMFiles refuses the files that never reach the guest of a VM, or not as the job
// says. The guest gets copies of what is in local/ and secrets/ of its task, and all of
// them belong to root. What other tasks of the group can use is allowed.
func checkVMFiles(tg *structs.TaskGroup, vm *structs.Task) (errs []error) {
	others := slices.ContainsFunc(tg.Tasks, func(task *structs.Task) bool { return !isVMTask(task) })

	const destination = `destination must be below "local/" or "secrets/": the guest gets no other files`
	for i, template := range vm.Templates {
		if template.Envvars {
			continue // it is no file for the guest
		}
		if !reachesGuest(template.DestPath, others) {
			errs = append(errs, fmt.Errorf("template %d: %s", i+1, destination))
		}
		if template.Uid != nil || template.Gid != nil {
			errs = append(errs, fmt.Errorf("template %d: uid and gid are not possible with a VM: all its files belong to root in the guest", i+1))
		}
	}
	for i, artifact := range vm.Artifacts {
		if !reachesGuest(artifact.RelativeDest, others) {
			errs = append(errs, fmt.Errorf("artifact %d: %s", i+1, destination))
		}
	}

	if others {
		return errs
	}
	if len(tg.Volumes) > 0 && len(vm.VolumeMounts) == 0 {
		errs = append(errs, errors.New("volume is not possible in a group that has only a VM: nothing can mount it"))
	}
	if disk := tg.EphemeralDisk; disk != nil && (disk.Sticky || disk.Migrate) {
		errs = append(errs, errors.New("ephemeral_disk.sticky and migrate are not possible in a group that has only a VM: "+
			"they do not keep the disk of the VM, which is new at each start"))
	}
	return errs
}

// reachesGuest reports whether a file with the destination gets into the guest, or is for
// other tasks if the group has some. It is true for what only the node knows.
func reachesGuest(destination string, others bool) bool {
	for variable, directory := range map[string]string{
		taskenv.TaskLocalDir: "local",
		taskenv.SecretsDir:   "secrets",
		taskenv.AllocDir:     "../alloc",
	} {
		if rest, ok := strings.CutPrefix(destination, "${"+variable+"}"); ok {
			destination = directory + rest
			break
		}
	}
	// A path from the root is one in the directory of the task too.
	first, _, _ := strings.Cut(path.Clean(strings.TrimLeft(destination, "/")), "/")
	switch first {
	case "local", "secrets", ".": // an archive can have the directories itself
		return true
	case "..":
		return others
	}
	return strings.HasPrefix(first, "${")
}
