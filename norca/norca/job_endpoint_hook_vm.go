// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/bacanoo-io/norca/norca/drivers/vm/virt"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/hashicorp/go-multierror"
)

// jobVMHook handles the tasks with the driver "vm":
//
//   - as a mutator it turns the name of the image into the name with its source
//     and a digest, so that all instances of a version of the job start the same
//     image, and it adds the constraints on the nodes that can run the VM. It
//     runs after the mutating webhooks, which can choose another image: with a
//     digest from before them the job would be refused.
//   - as a validator it refuses what a VM cannot do. The servers know the
//     config of no other driver. A VM is different: without the check the job
//     would start and its files, volumes or signals would never reach the guest.
//
// What the servers make out of a stored job (an instance of a periodic or
// parameterized job, a new count, an automatic revert) keeps the digest and does
// not come here.
type jobVMHook struct {
	srv *Server
}

func (jobVMHook) Name() string { return "vm" }

// leastVMMemoryMB is the least memory that a job can reserve for a VM.
const leastVMMemoryMB = 256

// shortVMKillTimeout is the kill_timeout from which on there is no warning. Many
// guests need more than the 5 seconds that a task has by default.
const shortVMKillTimeout = time.Minute

// jobHasVM reports whether a task of the job is a VM. All other jobs leave the
// hook here.
func jobHasVM(job *structs.Job) bool {
	return slices.ContainsFunc(job.TaskGroups, func(tg *structs.TaskGroup) bool {
		return slices.ContainsFunc(tg.Tasks, isVMTask)
	})
}

func isVMTask(task *structs.Task) bool { return task.Driver == structs.VMDriver }

// Mutate leaves alone what Validate refuses. A digest that the job has already
// stays: Validate decides if it is a right one.
func (h jobVMHook) Mutate(job *structs.Job) (*structs.Job, []error, error) {
	if !jobHasVM(job) {
		return job, nil, nil
	}
	snap, err := h.srv.State().Snapshot()
	if err != nil {
		return nil, nil, asServerError(err)
	}
	var warnings []error
	for _, tg := range job.TaskGroups {
		for _, task := range tg.Tasks {
			if !isVMTask(task) {
				continue
			}
			config, err := structs.ParseVMTaskConfig(task.Config)
			if err != nil {
				continue
			}
			if store, name, image, err := vmStoreImage(snap, job.Namespace, config.Image); err == nil {
				task.Config["image"] = store + "/" + name
				if config.ImageDigest == "" {
					task.Config["image_digest"] = image.Checksum
				}
			}
			constraints := vmConstraints(tg, config)
			removed, err := removeOldVMConstraints(snap, job, tg, constraints)
			if err != nil {
				return nil, nil, asServerError(err)
			}
			for _, constraint := range removed {
				warnings = append(warnings, vmError(tg.Name, task.Name, fmt.Errorf(
					"the constraint on %s is removed, because an earlier version of this VM needed it", constraint.LTarget)))
			}
			for _, constraint := range constraints {
				mutateConstraint(constraintMatcherFull, tg, constraint)
			}
		}
	}
	return job, warnings, nil
}

// removeOldVMConstraints removes and returns the constraints that Mutate added for an earlier
// config of the VM, such as another machine type. They are in a job that somebody
// reads from the servers, changes and submits.
//
// Its author can write the same constraint, and nothing in the job tells the two
// apart. So one is only removed if a stored version of the job has a VM in this
// group that needed it. All others stay.
func removeOldVMConstraints(snap *state.StateSnapshot, job *structs.Job, tg *structs.TaskGroup,
	wanted []*structs.Constraint) (removed []*structs.Constraint, err error) {

	versions, err := snap.JobVersionsByID(nil, job.Namespace, job.ID)
	if err != nil {
		return nil, err
	}
	var old []*structs.Constraint
	for _, version := range versions {
		stored := version.LookupTaskGroup(tg.Name)
		if stored == nil {
			continue
		}
		for _, task := range stored.Tasks {
			if isVMTask(task) {
				config, _ := structs.ParseVMTaskConfig(task.Config)
				old = append(old, vmConstraints(stored, config)...)
			}
		}
	}
	tg.Constraints = slices.DeleteFunc(tg.Constraints, func(c *structs.Constraint) bool {
		if !slices.ContainsFunc(old, c.Equal) || slices.ContainsFunc(wanted, c.Equal) {
			return false
		}
		removed = append(removed, c)
		return true
	})
	return removed, nil
}

// vmConstraints returns the constraints on the nodes that can run the VM.
func vmConstraints(tg *structs.TaskGroup, config *structs.VMTaskConfig) []*structs.Constraint {
	attributes := []string{"hypervisor." + config.Hypervisor}
	if config.Firmware == structs.VMFirmwareUEFI {
		attributes = append(attributes, "firmware.uefi")
	}
	if config.QEMUMachine != "" {
		attributes = append(attributes, "qemu.machine."+config.QEMUMachine)
	}
	if config.Pool != "" {
		attributes = append(attributes, "pool."+config.Pool)
	}
	if len(tg.Networks) > 0 && isCNIMode(tg.Networks[0].Mode) {
		attributes = append(attributes, "network.cni")
	}
	constraints := make([]*structs.Constraint, len(attributes))
	for i, attribute := range attributes {
		constraints[i] = &structs.Constraint{
			LTarget: "${attr.driver.vm." + attribute + "}",
			Operand: structs.ConstraintAttributeIsSet,
		}
	}
	return constraints
}

// isCNIMode reports whether the mode of a network is "cni/<name>".
func isCNIMode(mode string) bool {
	name, ok := strings.CutPrefix(mode, "cni/")
	return ok && name != ""
}

// Validate refuses what a VM cannot do. The texts name the group, the task and
// the field, and what to write instead. They do not repeat what the job has in
// the field, because that can be a password in a wrong place.
func (h jobVMHook) Validate(job *structs.Job) ([]error, error) {
	if !jobHasVM(job) {
		return nil, nil
	}
	snap, err := h.srv.State().Snapshot()
	if err != nil {
		return nil, asServerError(err)
	}

	isStored := storedVMImages(snap, job)
	var warnings []error
	var mErr multierror.Error
	for _, tg := range job.TaskGroups {
		first := slices.IndexFunc(tg.Tasks, isVMTask)
		if first < 0 {
			continue
		}
		fail := func(task string, errs ...error) {
			for _, err := range errs {
				mErr.Errors = append(mErr.Errors, vmError(tg.Name, task, err))
			}
		}
		warn := func(task string, warning error) {
			if warning != nil {
				warnings = append(warnings, vmError(tg.Name, task, warning))
			}
		}

		vm := tg.Tasks[first]
		fail(vm.Name, checkVMGroup(tg, vm)...)
		warn(vm.Name, warnPortsBesideVM(tg))
		for _, task := range tg.Tasks[first:] {
			if !isVMTask(task) {
				continue
			}
			if task != vm {
				fail(vm.Name, fmt.Errorf("the group has the VMs %q and %q, and it can have one, "+
					"because all ports of the group go to the VM: put each VM into a group of its own", vm.Name, task.Name))
			}
			fail(task.Name, checkVMTask(task)...)
			fail(task.Name, checkVMFiles(tg, task)...)

			config, configErr := structs.ParseVMTaskConfig(task.Config)
			if configErr != nil {
				fail(task.Name, multierror.Append(nil, configErr).Errors...)
			}
			fail(task.Name, checkVMResources(task, config)...)
			if _, _, err := structs.ParseVMImageName(config.Image); err == nil {
				warning, err := checkVMImage(snap, job, config, isStored)
				// Mutate gave no digest to a config with another fault.
				if err != nil && (configErr == nil || !errors.Is(err, errNoVMImageDigest)) {
					fail(task.Name, err)
				}
				warn(task.Name, warning)
			}
			if task.KillTimeout < shortVMKillTimeout {
				warn(task.Name, errors.New("kill_timeout is under a minute. When it is over, the VM is turned off, also if the guest is still "+
					`shutting down. Set for example kill_timeout = "2m", and max_kill_timeout in the config of the clients to at least `+
					"the same: its default is 30s, and a longer kill_timeout is cut to it"))
			}
			if job.Type == structs.JobTypeService && !config.Agent && !groupHasCheck(tg) {
				warn(task.Name, errors.New("nothing says if the guest works, so an update goes on as soon as the VM runs: "+
					"set config.agent = true if the image has the guest agent of QEMU, or give a service of the group a check"))
			}
		}
	}
	return warnings, mErr.ErrorOrNil()
}

// vmError names the task of an error or a warning.
func vmError(group, task string, err error) error {
	return fmt.Errorf("group %q, task %q: %w", group, task, err)
}

// errNoVMImageDigest says that Mutate gave the image no digest, and that the
// source has it now.
var errNoVMImageDigest = errors.New("config.image: the source has this image only since a moment ago: submit the job again")

// errOldVMImageDigest says that the source has the image with another digest, and that no
// stored version of the job has this one.
var errOldVMImageDigest = errors.New("config.image_digest is not the digest that the source has for this image: " +
	"leave it out, and the servers fill it in")

// checkVMImage checks that the source has the image of a task with the digest
// of the job.
//
// A version of the job that was stored before can come back, by a revert or as
// somebody read it: it keeps its digest, also when the source has another image
// by now. Then the warning says so. But the namespace must still have the right
// to the source.
func checkVMImage(snap *state.StateSnapshot, job *structs.Job, config *structs.VMTaskConfig,
	isStored func(*structs.VMTaskConfig) (bool, error)) (warning, err error) {

	_, _, image, err := vmStoreImage(snap, job.Namespace, config.Image)
	code, text, coded := structs.CodeFromRPCCodedErr(err)
	switch {
	case err != nil && !coded:
		return nil, asServerError(err)
	case err == nil && config.ImageDigest == "":
		return nil, errNoVMImageDigest
	case err == nil && image.Checksum == config.ImageDigest:
		return nil, nil
	case err == nil || code == http.StatusNotFound:
		stored, stateErr := isStored(config)
		if stateErr != nil {
			return nil, asServerError(stateErr)
		}
		if stored {
			now := "another image with this name now"
			if err != nil {
				now = "no image with this name any more"
			}
			return fmt.Errorf("config.image: the source has %s. This version of the job keeps its own one, "+
				"and only a node that has it already can start it: leave config.image_digest out to take what the source has", now), nil
		}
	}
	if err != nil {
		return nil, fmt.Errorf("config.image: %s", text)
	}
	return nil, errOldVMImageDigest
}

// storedVMImages returns a function that reports whether a stored version of the job
// has a VM with the image and the digest. It reads the versions once, at its first
// call: a job can have thousands of VMs.
func storedVMImages(snap *state.StateSnapshot, job *structs.Job) func(*structs.VMTaskConfig) (bool, error) {
	type image struct{ name, digest string }
	read := sync.OnceValues(func() (map[image]bool, error) {
		versions, err := snap.JobVersionsByID(nil, job.Namespace, job.ID)
		if err != nil {
			return nil, err
		}
		images := make(map[image]bool)
		for _, version := range versions {
			for _, tg := range version.TaskGroups {
				for _, task := range tg.Tasks {
					if isVMTask(task) {
						name, _ := task.Config["image"].(string)
						digest, _ := task.Config["image_digest"].(string)
						images[image{name, digest}] = true
					}
				}
			}
		}
		return images, nil
	})
	return func(config *structs.VMTaskConfig) (bool, error) {
		images, err := read()
		return images[image{config.Image, config.ImageDigest}], err
	}
}

// checkVMGroup returns what a group with a VM cannot have.
func checkVMGroup(tg *structs.TaskGroup, vm *structs.Task) (errs []error) {
	fail := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }

	if len(tg.Networks) == 0 || tg.Networks[0].Mode != "bridge" && !isCNIMode(tg.Networks[0].Mode) {
		fail(`network.mode of the group must be "bridge" or "cni/<name>": a VM has no other network`)
	}
	if len(tg.Networks) > 0 && tg.Networks[0].Hostname != "" {
		fail("network.hostname is not possible with a VM: the guest gets its host name from the name of the job")
	}
	if after := tg.StopAfterClientDisconnect; after != nil && *after != 0 {
		fail("stop_after_client_disconnect is not possible with a VM: the servers would start another one while this one can still run")
	}
	for _, service := range vmGroupServices(tg) {
		if service.Connect != nil {
			fail("service %q: connect is not possible beside a VM: its proxy gets no connections, because all ports of the group go to the VM", service.Name)
		}
		if service.MTLS != nil {
			fail("service %q: mtls is not possible beside a VM: use certificates in the guest", service.Name)
		}
		// The services of the other tasks name their task.
		usesVM := func(task string) bool { return task == vm.Name || task == "" }
		const noDriverAddress = `address_mode = "driver" is not possible with a VM, because its driver has no address: ` +
			`leave address_mode out, or use "host"`
		if service.AddressMode == structs.AddressModeDriver && usesVM(service.TaskName) {
			fail("service %q: "+noDriverAddress, service.Name)
		}
		for _, check := range service.Checks {
			if check.AddressMode == structs.AddressModeDriver && usesVM(check.TaskName) {
				fail("check %q of the service %q: "+noDriverAddress, check.Name, service.Name)
			}
			if check.Type == structs.ServiceCheckScript && check.TaskName == vm.Name {
				fail(`check %q of the service %q: the type "script" is not possible with a VM: use "tcp", "http" or "grpc"`, check.Name, service.Name)
			}
		}
	}
	return errs
}

// vmGroupServices returns the services of the group and of its tasks. The ones
// of a task name it, and their checks too: Canonicalize has done that.
func vmGroupServices(tg *structs.TaskGroup) []*structs.Service {
	services := slices.Clone(tg.Services)
	for _, task := range tg.Tasks {
		services = append(services, task.Services...)
	}
	return services
}

// checkVMTask returns the blocks and fields of a task that have no meaning for a
// VM.
func checkVMTask(task *structs.Task) (errs []error) {
	fail := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }

	if task.User != "" {
		fail("user is not possible with a VM: the users are those of the guest")
	}
	if task.KillSignal != "" {
		fail("kill_signal is not possible with a VM: the guest gets no signal. It is asked to shut down, and turned off after kill_timeout")
	}
	if task.KillExitDone {
		fail("kill_exit_done is not possible with a VM: a guest that shuts down because Norca asks has the exit code 0 too, " +
			"so work that was interrupted would count as done")
	}
	if len(task.VolumeMounts) > 0 {
		fail("volume_mount is not possible with a VM: files come into the guest by a template or an artifact")
	}
	if task.CSIPluginConfig != nil {
		fail("csi_plugin is not possible with a VM: a plugin has to reach the node")
	}
	if id := task.Identity; id != nil && (id.Env || id.File) {
		fail("identity with env or file is not possible with a VM: the token would get old in the guest")
	}

	changeMode := func(where, mode string) {
		if mode == structs.TemplateChangeModeSignal || mode == structs.TemplateChangeModeScript {
			fail(`%s: change_mode must be "restart" or "noop": nothing in the guest takes a signal or runs a script of Norca`, where)
		}
	}
	for i, template := range task.Templates {
		changeMode(fmt.Sprintf("template %d", i+1), template.ChangeMode)
	}
	for _, secret := range task.Secrets {
		changeMode(fmt.Sprintf("secret %q", secret.Name), secret.ChangeMode)
	}
	if task.Vault != nil {
		changeMode("vault", task.Vault.ChangeMode)
	}
	return errs
}

// checkVMResources compares the resources of a task with the config of its VM.
func checkVMResources(task *structs.Task, config *structs.VMTaskConfig) (errs []error) {
	resources := task.Resources // Canonicalize has set it
	fail := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }

	switch {
	case resources.Cores > structs.MaxVMVCPUs:
		fail("resources.cores can be at most %d with a VM", structs.MaxVMVCPUs)
	case resources.Cores > 0:
		if config.VCPUs != 0 && config.VCPUs != resources.Cores {
			fail("config.vcpus must be the number of resources.cores, or be left out: each processor of the guest gets a core of its own")
		}
	case task.Config["vcpus"] == nil:
		fail("config.vcpus is required with resources.cpu: it is the number of processors that the guest sees")
	}

	if resources.MemoryMB < leastVMMemoryMB {
		fail("resources.memory must be at least %d: the VM itself needs a part of it", leastVMMemoryMB)
	} else if config.RootSize > 0 {
		if _, err := virt.GuestBytes(int64(resources.MemoryMB)*virt.MiB, config.RootSize); err != nil {
			fail("resources.memory: %w", err)
		}
	}
	if resources.MemoryMaxMB != 0 {
		fail("resources.memory_max is not possible with a VM: the guest has all of resources.memory from its start")
	}
	if len(resources.Devices) > 0 {
		fail("resources.device is not possible with a VM: it cannot have a device of the node")
	}
	if len(resources.Networks) > 0 {
		fail("resources.network is not possible with a VM: put the ports into the network block of the group")
	}
	return errs
}

// groupHasCheck reports whether a service of the group has a check.
func groupHasCheck(tg *structs.TaskGroup) bool {
	return slices.ContainsFunc(vmGroupServices(tg), func(s *structs.Service) bool { return len(s.Checks) > 0 })
}

// warnPortsBesideVM returns a warning if another task of the group wants to be
// reached at a port. The servers see it by a service of the task, and by the
// key "ports" that drivers of containers have.
func warnPortsBesideVM(tg *structs.TaskGroup) error {
	for _, task := range tg.Tasks {
		if isVMTask(task) {
			continue
		}
		ports, _ := task.Config["ports"].([]any)
		if len(ports) > 0 || slices.ContainsFunc(vmGroupServices(tg), func(s *structs.Service) bool {
			return s.TaskName == task.Name && s.PortLabel != ""
		}) {
			return fmt.Errorf("the task %q cannot be reached at a port, because all ports of the group go to the VM: "+
				"put the task into a group of its own", task.Name)
		}
	}
	return nil
}
