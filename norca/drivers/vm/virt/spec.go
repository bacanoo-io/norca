// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package virt

// Spec is a VM as the driver wants it. It says what is wanted, and the
// hypervisor decides how. The paths in it are already those of this host.
//
// More fields will come, for example a list of devices. A new field with its
// zero value means that the VM has nothing of it, and an implementation that
// does not know a kind of device refuses the VM.
type Spec struct {
	ID    VMID
	Owner Owner

	VCPUs int
	CPU   CPU

	// MemoryBytes is what the guest sees. LimitBytes is the last guard for the
	// whole VM on the host, with what the hypervisor itself needs.
	MemoryBytes int64
	LimitBytes  int64

	Firmware Firmware
	Disks    []Disk // the guest starts from the first one
	Cards    []Card

	// GuestAgent gives the guest a channel for its agent.
	GuestAgent bool

	// Options is what only this hypervisor knows, from its own block in the job,
	// for example "machine" from qemu { }.
	Options map[string]string
}

// Owner says to whom a VM belongs. The hypervisor keeps it with the VM, so a
// client that lost its state can still tell whose VM this is.
type Owner struct {
	Cluster   string // the history of the cluster (drivers.TaskConfig.Cluster), can be empty
	NodeID    string
	Namespace string
	JobID     string
	AllocID   string
	Task      string
	Start     string // the ID of the task at this start (drivers.TaskConfig.ID)
}

// CPU is the share of a VM in the cores of the host.
type CPU struct {
	// Weight counts against the other VMs of the host when the cores are busy. It
	// has the unit of the file cpu.weight of a control group: from CPUWeightMin to
	// CPUWeightMax, and CPUWeightNormal is normal. The driver computes it from what
	// the job reserves, and the hypervisor uses it as it is. Another number is an
	// error.
	Weight uint64
	// Dedicated has one core of the host for each vCPU, in this order. If it is
	// empty, the vCPUs run on Shared.
	Dedicated []int
	// Shared has the cores for everything that has none of its own. If it is
	// empty, these are all cores.
	Shared []int
}

// Limits of CPU.Weight.
const (
	CPUWeightMin    = 1
	CPUWeightNormal = 100
	CPUWeightMax    = 10000
)

// Firmware is what starts the guest.
type Firmware string

const (
	FirmwareUEFI Firmware = "uefi"
	FirmwareBIOS Firmware = "bios"
)

// Disk is a file or device of the host that the guest sees as a disk.
type Disk struct {
	Name   string // the serial in the guest, at most 20 characters
	Path   string
	Format string // of the content, for example "qcow2"

	// Base is the file below this disk, if DiskFormat.Clone said that the disk
	// needs it. Many VMs can have the same one, so nobody may write it, and its
	// owner and rights stay as they are.
	Base string

	// ReadOnly is for a disk that the guest cannot write. Its file can lie in the
	// memory of the host, as the seed disk does, so it is read through the cache of
	// the host. All other disks go past this cache.
	ReadOnly bool
}

// Card is a network card of the guest that the host network has prepared.
type Card struct {
	Name   string
	Device string // what the hypervisor connects the card to, as HostNetwork named it
	MAC    string
	MTU    int
}
