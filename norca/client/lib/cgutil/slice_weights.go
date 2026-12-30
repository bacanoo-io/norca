// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package cgutil

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/hashicorp/go-hclog"
)

const (
	// defaultSliceWeight is the weight that the kernel and systemd give to a group.
	defaultSliceWeight = 100

	// sliceWeightInterval is the time between two looks while the node has a VM: systemd can
	// write its own value at any time.
	sliceWeightInterval = 5 * time.Second

	// vmDriver is the name of the driver whose tasks are VMs.
	vmDriver = "vm"
)

// vmGroups are the names that the group of the VMs can have at the top of the tree: with systemd,
// and without it.
var vmGroups = []string{"norcavm.slice", "norcavm.partition"}

// SplitWeights returns the weights of the group of the tasks and of the group of the VMs, from the
// CPU that is reserved in each. Both together are always 200, twice the default. So while both are
// busy, their share against the rest of the host is that of two groups with the default. When the
// VMs are idle, the tasks have less of the host than without VMs. With nothing reserved in one of
// them there is nothing to compare, and both have the default.
func SplitWeights(tasksMHz, vmsMHz int64) (tasks, vms uint64) {
	const sum = 2 * defaultSliceWeight
	if tasksMHz <= 0 || vmsMHz <= 0 {
		return defaultSliceWeight, defaultSliceWeight
	}
	share := float64(tasksMHz) / (float64(tasksMHz) + float64(vmsMHz))
	tasks = min(max(uint64(math.Round(sum*share)), 1), sum-1) // the kernel takes no 0
	return tasks, sum - tasks
}

// SliceWeigher gives the group of the tasks and the group of the VMs a weight each. The VMs are in
// a group of their own beside that of the tasks, and the kernel compares weights only within one
// group: without this, all VMs together would get as much CPU as all tasks together, whatever they
// reserved.
//
// On a node that has no VM it does not touch the groups. After the last VM the tasks have the
// weight again that they had before the first one. It writes nothing but these two weights, and
// only in Run: an allocation never waits for it, and never fails because of it.
//
// What counts is what the allocations have reserved: a VM that has ended counts while another task
// of its group runs.
type SliceWeigher struct {
	logger   hclog.Logger
	root     string // of the tree
	tasksDir string // the group of the tasks
	off      bool   // there are no cgroups v2, so there are no VMs
	nested   bool   // the group of the tasks is not at the top of the tree

	changed chan struct{} // has a value when the reserved CPU may be another one

	lock     sync.Mutex // for reserved
	reserved map[string]reservedMHz

	// only Run uses these
	shared  bool   // the weights are those for tasks and VMs, and are to be put back after the last VM
	before  uint64 // the weight of the tasks before that, 0 if an earlier agent wrote the weights
	lastErr string // what is in the log already
}

// reservedMHz is the CPU that one allocation has reserved.
type reservedMHz struct {
	tasks, vms int64
	hasVM      bool
}

// NewSliceWeigher returns a weigher for a client with the cgroup parent. It works once Run is
// called.
func NewSliceWeigher(parent string, logger hclog.Logger) *SliceWeigher {
	w := newSliceWeigher(CgroupRoot, GetCgroupParent(parent), logger)
	w.off = !UseV2
	return w
}

func newSliceWeigher(root, parent string, logger hclog.Logger) *SliceWeigher {
	parent = strings.TrimPrefix(path.Clean("/"+parent), "/")
	return &SliceWeigher{
		logger:   logger.Named("slice_weights"),
		root:     root,
		tasksDir: filepath.Join(root, parent),
		nested:   parent == "" || strings.Contains(parent, "/"),
		changed:  make(chan struct{}, 1),
		reserved: make(map[string]reservedMHz),
	}
}

// AddAlloc counts what the allocation has reserved. One that is known already is counted once.
func (w *SliceWeigher) AddAlloc(alloc *structs.Allocation) {
	if w.off || alloc == nil || alloc.AllocatedResources == nil {
		return
	}
	mhz := reservedOf(alloc)
	w.lock.Lock()
	w.reserved[alloc.ID] = mhz
	w.lock.Unlock()
	w.wake()
}

// RemoveAlloc forgets the allocation.
func (w *SliceWeigher) RemoveAlloc(allocID string) {
	w.lock.Lock()
	delete(w.reserved, allocID)
	w.lock.Unlock()
	w.wake()
}

func (w *SliceWeigher) wake() {
	select {
	case w.changed <- struct{}{}:
	default: // Run looks anyway
	}
}

// Run writes the weights until the context ends: after each change of the allocations, and every
// few seconds while the node has a VM. The weights stay when it ends, as the tasks and VMs do. The
// restored allocations are to be added before, or the VMs that run would look like ended ones.
func (w *SliceWeigher) Run(ctx context.Context) {
	if w.off {
		return
	}
	w.shared = w.leftFromBefore()
	for {
		var next <-chan time.Time
		if w.look() {
			next = time.After(sliceWeightInterval)
		}
		select {
		case <-ctx.Done():
			w.look() // the last VM may have ended just now
			return
		case <-w.changed:
		case <-next:
		}
	}
}

// look writes the weights that are not as they should be. It returns whether it has to look again
// without a change of the allocations.
func (w *SliceWeigher) look() bool {
	all := w.sum()
	if !all.hasVM && !w.shared {
		return false
	}
	if w.nested {
		w.report(fmt.Errorf("the cgroup parent of the client is not directly below %s", w.root))
		return false
	}

	// The group of the VMs comes with the first VM. Until then the tasks compete with none.
	groups := w.vmDirs()
	if all.hasVM && len(groups) > 0 {
		w.report(w.share(all, groups))
	} else if w.shared {
		w.report(w.putBack(groups))
	}
	return all.hasVM || w.shared
}

// share gives the tasks and the VMs their weights. It keeps the one that the tasks have before.
func (w *SliceWeigher) share(all reservedMHz, groups []string) error {
	if !w.shared {
		before, err := readWeight(w.tasksDir)
		if err != nil {
			if isDir(w.tasksDir) {
				return err // what is not known cannot be put back
			}
			before = defaultSliceWeight
		}
		w.shared, w.before = true, before
		if before != defaultSliceWeight {
			w.logger.Info("the CPU weight of the cgroup of the tasks does not count while the node has a VM",
				"path", w.tasksDir, "weight", before)
		}
	}
	tasks, vms := SplitWeights(all.tasks, all.vms)
	return w.setWeights(tasks, groups, vms)
}

// putBack gives the tasks the weight that they had before the VMs.
func (w *SliceWeigher) putBack(groups []string) error {
	weight := cmp.Or(w.before, defaultSliceWeight)
	if err := w.setWeights(weight, groups, defaultSliceWeight); err != nil {
		return err
	}
	if w.before == 0 {
		w.logger.Info("the cgroup of the tasks has the default CPU weight now, this agent does not know the one from before the VMs",
			"path", w.tasksDir, "weight", weight)
	} else if weight != defaultSliceWeight {
		w.logger.Info("the cgroup of the tasks has its own CPU weight again, no VM runs any more",
			"path", w.tasksDir, "weight", weight)
	}
	w.shared = false
	return nil
}

// setWeights writes the weights of the tasks and of the groups for VMs. One that fails does not
// keep the others from theirs.
func (w *SliceWeigher) setWeights(tasks uint64, groups []string, vms uint64) error {
	errs := []error{w.setWeight(w.tasksDir, tasks)}
	for _, dir := range groups {
		errs = append(errs, w.setWeight(dir, vms))
	}
	return errors.Join(errs...)
}

func (w *SliceWeigher) sum() reservedMHz {
	w.lock.Lock()
	defer w.lock.Unlock()
	var all reservedMHz
	for _, mhz := range w.reserved {
		all.tasks += mhz.tasks
		all.vms += mhz.vms
		all.hasVM = all.hasVM || mhz.hasVM
	}
	return all
}

// report logs an error once, until there is another one or none.
func (w *SliceWeigher) report(err error) {
	if err == nil {
		w.lastErr = ""
		return
	}
	if err.Error() == w.lastErr {
		return
	}
	w.lastErr = err.Error()
	w.logger.Warn("cannot weigh VMs and tasks against each other, the CPU of a VM and of a task can mean different shares",
		"error", err)
}

// leftFromBefore returns whether the weights are those that an earlier agent wrote for tasks and
// VMs: both add up as they do then, or the tasks have exactly the weight that belongs to the
// restored allocations. The group of the VMs can be gone or have another weight by now.
func (w *SliceWeigher) leftFromBefore() bool {
	if w.nested {
		return false
	}
	tasks, err := readWeight(w.tasksDir)
	if err != nil || tasks == defaultSliceWeight {
		return false
	}
	for _, dir := range w.vmDirs() {
		if vms, err := readWeight(dir); err == nil && tasks+vms == 2*defaultSliceWeight {
			return true
		}
	}
	all := w.sum()
	split, _ := SplitWeights(all.tasks, all.vms)
	return all.hasVM && tasks == split
}

// vmDirs returns the groups for VMs that are there.
func (w *SliceWeigher) vmDirs() []string {
	var dirs []string
	for _, name := range vmGroups {
		if dir := filepath.Join(w.root, name); isDir(dir) {
			dirs = append(dirs, dir)
		}
	}
	return dirs
}

// setWeight writes the weight of a group that has another one. A group that is not there needs
// none.
func (w *SliceWeigher) setWeight(dir string, weight uint64) error {
	now, err := readWeight(dir)
	if err == nil {
		if now == weight {
			return nil
		}
		err = os.WriteFile(weightFile(dir), []byte(strconv.FormatUint(weight, 10)), 0o644)
	}
	if err != nil {
		if !isDir(dir) {
			return nil
		}
		return err
	}
	w.logger.Debug("set the CPU weight of a cgroup", "path", dir, "weight", weight, "before", now)
	return nil
}

func readWeight(dir string) (uint64, error) {
	content, err := os.ReadFile(weightFile(dir))
	if err != nil {
		return 0, err
	}
	return strconv.ParseUint(strings.TrimSpace(string(content)), 10, 64)
}

func weightFile(dir string) string {
	return filepath.Join(dir, "cpu.weight")
}

func isDir(dir string) bool {
	info, err := os.Stat(dir)
	return err == nil && info.IsDir()
}

// reservedOf returns the CPU of the VMs of an allocation and that of its other tasks, each
// counted as the node counts it: tasks that never run together do not add up.
func reservedOf(alloc *structs.Allocation) reservedMHz {
	tasks, vms := *alloc.AllocatedResources, *alloc.AllocatedResources
	tasks.Tasks = make(map[string]*structs.AllocatedTaskResources)
	vms.Tasks = make(map[string]*structs.AllocatedTaskResources)
	for name, resources := range alloc.AllocatedResources.Tasks {
		if task := alloc.LookupTask(name); task != nil && task.Driver == vmDriver {
			vms.Tasks[name] = resources
		} else {
			tasks.Tasks[name] = resources
		}
	}
	return reservedMHz{
		tasks: tasks.Comparable().Flattened.Cpu.CpuShares,
		vms:   vms.Comparable().Flattened.Cpu.CpuShares,
		hasVM: len(vms.Tasks) > 0,
	}
}

// WithSliceWeigher returns the manager in a form that tells the weigher of each allocation too: the
// weights follow the allocations wherever their cgroups do.
func WithSliceWeigher(manager CpusetManager, weigher *SliceWeigher) CpusetManager {
	if weigher.off {
		return manager
	}
	return &weighedCpusets{CpusetManager: manager, weigher: weigher}
}

type weighedCpusets struct {
	CpusetManager
	weigher *SliceWeigher
}

func (m *weighedCpusets) AddAlloc(alloc *structs.Allocation) {
	m.CpusetManager.AddAlloc(alloc)
	m.weigher.AddAlloc(alloc)
}

func (m *weighedCpusets) RemoveAlloc(allocID string) {
	m.CpusetManager.RemoveAlloc(allocID)
	m.weigher.RemoveAlloc(allocID)
}
