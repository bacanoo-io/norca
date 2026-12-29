<!--
SPDX-FileCopyrightText: 2026 Norca contributors
SPDX-License-Identifier: MPL-2.0
-->

# Virtual machines in Norca

Status: final, approved on 2026-12-29 with the calls of section 16. Nothing of it is built, and the start of the work waits for a decision of its own.

This document says how Norca runs virtual machines (VMs) with libvirt, QEMU and KVM: what a VM is for the servers, how a client runs it, how it moves, where its disks and images are, how it is backed up to S3, and what the deployer prepares on a host. Section 16 lists the calls that the maintainer confirmed.

The deployer prepares the hosts already: packages, daemon and TLS for migration (`norca-deployer/design/libvirt-host-design.md`, built 2026-12-06). Its decisions stand: libvirt is loaded at run time (`libvirt_dlopen`), Norca has no Ceph library, and the host has no `libvirt-guests` service.

Code references are of `main` at ceb916fa26, 2026-12-29. *(prototype)* marks what no source or code proves yet. Section 14 tests these points first.

## 1. What it is for

A user can:

- declare a VM with its CPU, memory, disks and network, and start, stop and restart it
- see its state, its use of resources, its events and its console
- move it to another host, live where the disks allow it
- make VMs from images of sources that the administrator named before, in S3 or without it
- back a VM up to S3 on a schedule, and restore it, also into another cluster
- use the CSI volumes of Norca as disks

Not in this design: Windows and macOS hosts, a hypervisor other than QEMU/KVM (section 4.4 keeps the way open), moves between regions, nested clusters, a compatible API of another product, and GPU passthrough with live migration.

## 2. Plugin or a part of Norca?

The task driver interface (`plugins/drivers/driver.go:54`) knows start, stop, wait, inspect, statistics, signals and exec. A VM also needs pause, migration, console, snapshots, backup and the change of a disk while it runs. None of them has a place there.

| Way | For | Against |
| --- | --- | --- |
| A. External plugin | Own release | None of the operations above fits. The plugin protocol grows for one user |
| B. A runner of its own beside the allocation | Free form | Network, volumes, secrets, templates, services, checks, drain, quota and restore after a restart exist only for allocations. All of it is written a second time |
| C. Internal runtime inside the allocation | Uses all of this. An internal driver is a plain Go object without a second process or gRPC (`loader/loader.go:171`), so the client can call more methods on it | The life of an allocation needs a new state for a move (section 8) |

**Way C.** The runtime implements the driver interface for what every task has, and a second Go interface for the rest. The client finds the second one by a type assertion, as it does today for `ExecTaskStreaming` and `LeftoverStopper`. The external protocol does not change.

```go
// Machine is what the VM runtime can do beyond a task driver.
type Machine interface {
	Pause(ctx context.Context, taskID string) error
	Resume(ctx context.Context, taskID string) error
	Reset(ctx context.Context, taskID string) error
	State(ctx context.Context, taskID string) (*MachineState, error)
	OpenConsole(ctx context.Context, taskID string, kind ConsoleKind) (io.ReadWriteCloser, error)
	PrepareIncoming(ctx context.Context, cfg *drivers.TaskConfig, m *Migration) error
	Migrate(ctx context.Context, taskID string, m *Migration) (<-chan Progress, error)
	Snapshot(ctx context.Context, taskID string, s *SnapshotRun) error
	Backup(ctx context.Context, taskID string, b *BackupRun) (<-chan Progress, error)
	ResizeDisk(ctx context.Context, taskID, disk string, bytes int64) error
}
```

The runtime is off by default. `plugin "vm" { config { enabled = true } }` turns it on. A cluster that runs VMs with an external plugin sees no change, and the driver `qemu` stays as it is.

## 3. The model

There are two ways to a VM, with one runtime below.

**A task with `driver = "vm"`** in a normal job. The VM is replaceable: its root disk comes from an image at each start and ends with the allocation. Counts, updates, autoscaling and Rigger work as for a container. It has no persistent disk that it can write: the servers refuse a volume that is not read only. Data that stays needs the second way, because only that one has the protection of section 9.

**A `VirtualMachine` object.** The VM is a thing with a name that exists while it is off. It owns its disks, its MAC address and its firmware state. A built-in operator on the leader makes a job of one allocation out of it (`vm-<name>`, owned by the object). So scheduler, quota, admission, network policies, events and metrics need no second path. The servers protect jobs with a manager from other users (`job_endpoint_hook_managed.go`), but not from a management token, and `alloc stop` has no such check. So the safety of the data never rests on the job. It rests on the record of the disk (section 9).

**Which one to use.** Both are written in HCL. The difference is what they describe: a job says what runs, and the object is the machine itself.

| | Job with `driver = "vm"` | `VirtualMachine` object |
| --- | --- | --- |
| Made with | `norca job run ci.hcl` | `norca object apply db1.hcl` |
| For | Equal machines that can be replaced: CI runners, services without state | One machine with its own data: a database, an old application |
| Number | `count`, also by autoscaling | One object is one machine |
| Disks | The root disk comes from an image and ends with the allocation. No persistent disk that it can write | Its own disks, which stay after a stop and a move |
| Turned off | The job is stopped and the machine is gone | The machine exists while it is off, with its disks |
| Change | An update of the job: a new instance replaces the old one | The same machine changes. If it needs a restart, the object says so and Norca does not restart it by itself |
| Backup, live move | No, the machine can be replaced | Yes |
| Loss of the host | Another one starts at once | It starts elsewhere only after a proof that the old one cannot write any more (section 9) |

The rule of thumb: if the machine can be deleted and made new without a loss, it is a job. If something on it would be missed, it is an object. The object is not a second path below: the servers make the job `vm-<name>` out of it, and the user changes only the object.

This table also belongs in the public documentation, on the first page about VMs, when phase 2 is built.

Objects of the group `vm.norca.io`, as built-in kinds (the way of `CSIVolumeRequest` and `Certificate`: storage, watch, events, backup of the state, HTTP, CLI, Rigger and GitOps come with the kind):

| Kind | Scope | What it holds |
| --- | --- | --- |
| `VirtualMachine` | namespace | Wanted state of a VM (section 4) |
| `VMDisk` | namespace | A disk that lives longer than an allocation: size, place, node or CSI volume, origin |
| `VMBackup` | namespace | One backup: VM, time, disks, size, state, expiry |
| `VMBackupSchedule` | namespace | Which VMs, when, how many are kept |
| `VMSnapshot` | namespace | The disks of a VM at one moment, on the same storage: VM, time, size, expiry (section 10) |
| `VMFence` | cluster | How a VM host is turned off from outside: address, path of the login, node (section 9) |
| `VMOperation` | namespace | One long action: move, snapshot, backup, restore, import, resize. Phase, progress, error, cancel |
| `VMStore` | cluster, see calls 5 and 16 | A named source of images or a place for backups: type, address, path of its credentials, namespaces that can use it |

No new Raft message type is needed: 124 of 127 are in use. The status of an object holds changes of state only. CPU, memory and progress in bytes come from the node on request, as each write is a Raft entry.

A restore of single objects from a state backup brings back no status (`backup_restore_objects.go:267`). So no status is the only place of a fact: each disk directory has a small file with the ID of its disk and VM, a CSI volume has its own record, and a backup in S3 describes itself. The operator builds the status again from them. Until it did, an unknown disk counts as *in use with data*, never as new.

## 4. The settings of a VM

```hcl
kind      = "vm.norca.io/VirtualMachine"
name      = "db1"
namespace = "prod"

spec {
  running    = true
  hypervisor = "qemu"

  qemu {
    machine = "pc-q35-7.2"   # filled in when it is empty
  }

  cpu {
    vcpus = 4
    mhz   = 2000
    model = "cluster"
  }
  memory {
    size = "8GiB"
  }
  firmware {
    type        = "uefi"
    secure_boot = false
    tpm         = false
  }

  disk "root" {
    size  = "40GiB"
    image = "company/debian-13"
    pool  = "local"
  }
  disk "data" {
    size = "200GiB"
    csi { plugin_id = "ceph-rbd" }
  }

  network "main" {
    mode = "bridge"
    port "pg" { to = 5432 }
  }

  guest {
    agent    = true
    hostname = "db1"
    timezone = "Europe/Budapest"
    cloud_init { user_data_secret = "vms/db1/user-data" }
  }

  on_node_loss     = "fence"
  self_stop_after  = "5m"
  on_drain         = "migrate"
  shutdown_timeout = "2m"
  delete_disks     = false
}
```

- **Sizes.** `resources` of the job are made from `cpu` and `memory`. The memory of the job is that of the guest and an overhead for QEMU. The formula comes from the prototype. A guest does not use `memory_max`.
- **CPU.** `vcpus` is the number of processors that the guest sees. What the VM reserves on the node is a second number: `mhz` is a share, and the VM can use more while the node has free time, up to its `vcpus`. `dedicated = true` reserves one core for each vCPU and pins them. One of the two is required and there is no default, because the default would be a hidden overcommit or a hidden waste. In a job with `driver = "vm"` the same two are `resources.cpu` and `resources.cores`. `config.vcpus` is required with `cpu`, and is the number of cores with `cores`.
- **Changes.** A disk can grow while the VM runs. CPU, memory, firmware and network need a restart. The object then shows `RestartRequired` and what waits, and Norca does not restart a VM by itself. `spec.apply = "restart"` allows it.
- **CPU model.** `cluster` is the set of features that all VM hosts of the node pool have, so that a VM can move. `host` takes all of its host and gives up live moves to other CPUs.
- **Guest settings.** cloud-init gets a small seed disk that the client makes from the secret store. It is in the secrets directory of the task, in memory. Ignition uses the firmware strings of QEMU. Norca writes its own part as vendor data, so the user data of the user wins. The files are made by a YAML encoder and not from text, and user data that cannot be read refuses the write of the object, because cloud-init then drops the part of Norca too.
- **When cloud-init runs.** It runs its first start once for each instance ID. The ID stays (section 4.1), so changed user data has no effect on a VM that ran already. The object says so in its status.
- **Not possible on purpose:** raw libvirt XML or QEMU arguments, paths of the host, and devices of the host. An operator can allow named devices in the configuration of the client later.

### 4.1 What stays the same for the guest

A guest must not notice that it runs in another allocation. These values are set once and are fields of `spec`, filled in by the operator when they are empty. So they are in the backup of the state, which has no status of single objects.

| Value | If it changed | How it is set |
| --- | --- | --- |
| `instance_id` of cloud-init | The guest takes itself for a new machine: new SSH host keys, first start again, passwords set again | A random ID, never that of the allocation |
| `qemu { machine }`, the machine type of QEMU with its version, as `pc-q35-7.2` | Other hardware after an update of the host. A host with an older QEMU cannot take the VM | The newest version that all VM hosts of the node pool have. The operator raises it only on request, with a restart |
| MAC address of each card | A new name of the card in the guest, another address from an outside DHCP | Random, in the range for local use |
| Serial of each disk | `vda` and `vdb` can change places | The name of the disk. The guest finds it as `/dev/disk/by-id/virtio-<name>`. A name has at most 20 characters, because virtio cuts longer serials |

- The distributions name their machine types differently, so a node pool with mixed distributions can have none in common *(prototype)*. Then a VM stays on hosts that know its type. The runtime reports the types as attributes of the node, and the scheduler compares them.
- The user can set the machine type too. VMs with different types and sizes run side by side on one host, as long as its QEMU knows each type.
- A backup holds the four values. `restore -replace` keeps them. A restore as a new VM, and a VM from a captured image, gets new ones. A captured image also has the SSH keys and the `machine-id` of its origin, so the guide says how to clean it first.

### 4.2 The other files

A replaceable VM is a normal job. It starts with a new root disk each time:

```hcl
job "ci-runner" {
  group "vm" {
    count = 3

    network {
      mode = "bridge"
      port "ssh" { to = 22 }
    }

    service {
      name = "ci-runner"
      port = "ssh"
    }

    task "vm" {
      driver = "vm"

      config {
        image     = "public/debian-13"
        root_size = "20GiB"
        vcpus     = 2
        firmware  = "uefi"
        agent     = true
      }

      env {
        RUNNER_POOL = "small"
      }

      resources {
        cpu    = 1000
        memory = 4096
      }
    }
  }
}
```

A source of images, a place for backups and a schedule, each in a file of its own:

```hcl
kind = "vm.norca.io/VMStore"
name = "backups"

spec {
  use         = "backups"
  type        = "s3"
  endpoint    = "https://s3.example.com"
  bucket      = "norca-vm-backups"
  secret_path = "vm/s3-backups"
}
```

```hcl
kind = "vm.norca.io/VMStore"
name = "company"

spec {
  use         = "images"
  type        = "s3"
  endpoint    = "https://s3.example.com"
  bucket      = "vm-images"
  secret_path = "vm/s3-images"
  namespaces  = ["prod", "ci"]
  default     = true
}
```

```hcl
kind      = "vm.norca.io/VMBackupSchedule"
name      = "db-nightly"
namespace = "prod"

spec {
  vms           = ["db1"]
  store         = "backups"
  cron          = "0 2 * * *"
  require_agent = true

  keep {
    daily  = 7
    weekly = 4
  }
}
```

### 4.3 What a job hands to its VM

A container sees its environment and its directories. A VM does not, so `driver = "vm"` needs a rule for each of them:

| Part of the job | In the VM |
| --- | --- |
| `env` and the variables of Norca | A file on the seed disk, written to `/etc/norca/env` in the guest |
| `template`, `artifact` with a destination below `local` or `secrets` | Files on the seed disk, up to a limit of 16 MiB together |
| `template` with `change_mode = "restart"` or `"noop"` | Works. With `noop` the guest sees the new file after its next start |
| `change_mode = "signal"` or `"script"`, `identity` | Refused. A VM takes no signal, and the token of an identity is renewed while the seed disk is not |
| `volume_mount` | Only a block device, read only. A directory is refused |

**No shared directories** (virtiofs, 9p) in the first releases. A read only share is enforced by the host only from libvirt 11 on. Below it the guest mounts it read only by its own will, and root in the guest can undo that. Of the hosts, only Debian 13 and newer have such a version for certain. A share also stands against a live move on older hosts (section 13).

### 4.4 Other hypervisors later

Only QEMU with KVM is built, managed by libvirt. A second one, for example Hyper-V on Windows hosts or Cloud Hypervisor on Linux, gets a plan of its own when somebody needs it. Hyper-V is the one to expect, so the interfaces are cut for it from phase 1 on. Four rules keep the objects and the servers free of QEMU, so that they need no second version then:

- `hypervisor` is a field of the VM and of `config` in a job. `qemu` is the only value and the default. It cannot be changed after the first start, because the guest has drivers for the devices of one hypervisor.
- What only QEMU knows is in a block `qemu { }`, as the machine type. Fields outside of it have a meaning for every hypervisor.
- A node reports its hypervisors as attributes, and the scheduler places a VM only where its own is. A cluster can have several side by side.
- The client reaches the runtime only by the driver interface and `Machine` (section 2). Nothing outside the QEMU part of the runtime imports libvirt.

**The runtime has a common part and three small interfaces below it.** What is hard and has nothing to do with QEMU is written once: the state *unknown*, recover, VMs without an owner, the steps of an operation, the image cache, the space of the pools, the writer of a disk, the seed disk, permissions and copies between hosts.

| Interface | What it does | QEMU on Linux | Hyper-V on Windows, later |
| --- | --- | --- | --- |
| `Hypervisor` | Define, start, shut down, turn off, pause, list, state, events, console, statistics, move | libvirt | The management interface of Windows, on the host itself |
| `DiskFormat` | Make, clone, grow, convert, freeze a moment, name the changed blocks | qcow2 and raw, `qemu-img`, bitmaps | VHDX, its checkpoints and its tracking of changes |
| `HostNetwork` | Connect a card to the network of the allocation, with its rules | Tap, bridge, namespace | The virtual switch |

```go
// Hypervisor runs the VMs of one host. All calls end with their context.
type Hypervisor interface {
	Name() string // "qemu"
	Capabilities(ctx context.Context) (*Capabilities, error)

	Define(ctx context.Context, vm *Spec) error
	Start(ctx context.Context, id VMID) error
	Shutdown(ctx context.Context, id VMID) error
	PowerOff(ctx context.Context, id VMID) error
	Remove(ctx context.Context, id VMID) error

	// List returns the VMs of this cluster, also those that the client does not know.
	List(ctx context.Context) ([]Info, error)
	// State says Ended only when the guest cannot write any more, and Unknown when in doubt.
	State(ctx context.Context, id VMID) (State, error)
	Events(ctx context.Context) (<-chan Event, error)
}
```

- **What not every hypervisor has is an interface of its own:** `Pauser`, `Consoler`, `Migrator`, `GuestAgent`, found by a type assertion. `Capabilities` reports the same to the servers, so a VM that needs one of them is not placed on a host without it, and an action that is missing is refused with a clear text.
- **No type of libvirt, no XML, no path of Linux and no number of a process** is in these interfaces. `Spec` holds what section 4 describes and the paths that the common part made with the rules of the host.
- **The objects say what is wanted, not how:** `firmware = "uefi"`, `secure_boot`, `tpm`, sizes and cards mean the same in Hyper-V. The format of a disk is not a field of the VM.
- **Images** say their format in the source. The host converts into its own format when it loads the image into its cache, and the digest is checked before.
- **A backup holds the content of the disk** and not the file (section 12). So a backup of one hypervisor can be restored to a disk of another one. If the guest starts there depends on its drivers.
- **The common part builds and passes its tests on Windows** in CI from phase 1 on, with a fake hypervisor. Without this check, paths and calls of Linux creep in.
- **One set of tests for every hypervisor.** It is written against the interfaces and runs with the fake and with libvirt. A new hypervisor is ready when it passes.

**What stays as work for Hyper-V:** the three implementations, networks and policies on Windows (the mode `bridge` and the rules of a namespace do not exist there), the guest agent, and the Hyper-V service in the deployer. libvirt is not installed on Windows.

**Hyper-V by libvirt** is possible for the simple part only. libvirt has a driver for it, but no daemon on Windows: the driver is a client that speaks to WinRM of the host (port 5986), with a user name and password (Basic, which is off in Windows by default). By the support table of libvirt (read on 2026-12-29) it defines, starts, stops and destroys VMs, attaches devices and takes screenshots. The table has no entry for live moves, backup, checkpoints, events, the serial console, statistics of all domains, the guest agent and the growth of a disk. These are the parts for which this design uses libvirt. So a Hyper-V runtime would use the interfaces of Windows itself, and libvirt would save little.

A live move goes only between hosts with the same hypervisor. Windows as a guest needs none of this: it runs on QEMU (phase 10). A platform with a cluster and a scheduler of its own is not a hypervisor in this sense, because two schedulers would decide about one VM, and the guard of section 9 could not hold.

## 5. API, CLI and rights

Objects are read and written with the object API and its rights by kind, as all built-in kinds. Actions have endpoints of their own, and shortcuts for reading.

| Endpoint | What | Right |
| --- | --- | --- |
| `GET /v1/vms`, `/v1/vm/:name` | List and details: object, allocation, node, address, disks, last backup, running operation | read of the kind |
| `GET /v1/vm/:name/state` | Live from the node: power state and reason, CPU, memory, disk and network counters, guest agent, file systems, addresses in the guest | read of the kind |
| `PUT /v1/vm/:name/power` | `start`, `shutdown`, `off`, `reboot`, `reset`, `pause`, `resume` | `vm-lifecycle` |
| `PUT /v1/vm/:name/move` | To another node, live or cold. `dry_run` names the target or the reason against each node | `vm-migrate` |
| `GET /v1/vm/:name/console` | Serial console or VNC through a websocket | `vm-console` |
| `PUT /v1/vm/:name/backup`, `/restore` | Backup now. Restore to new disks or a new VM | `vm-backup` |
| `GET`, `PUT /v1/vm/:name/snapshots`, `DELETE /v1/vm/:name/snapshot/:id` | List, make, go back to one, delete | read, or `vm-backup` |
| `PUT /v1/vm/:name/confirm-dead` | An operator says that the old host of the VM does not write any more (section 9) | `vm-confirm-dead` |
| `PUT /v1/vm/:name/disk/:disk` | Grow, attach, detach | write of the kind |
| `GET /v1/vm/operations`, `PUT /v1/vm/operation/:id/cancel` | Progress and cancel | read, or the right of the action |
| `GET /v1/vm/images`, `/v1/vm/image/:store/:name` | The images of all sources that the namespace can use: source, name, digest, sizes, format, and which VMs use it. `?store=` for one source | `vm-image-read` |
| `PUT /v1/vm/image/upload` | Upload in parts into a source that can be written | `vm-image-write` |

- **CLI:** `norca vm list | status | start | stop | reboot | pause | move | console | snapshot | backup | restore | image | disk | operation | confirm-dead | fence`.
- **Power is wanted state.** `start`, `shutdown` and `off` change `spec.running`, so a server or node restart cannot turn it back. `pause`, `reset` and `reboot` go to the node and are not kept.
- **New rights** `vm-lifecycle`, `vm-console`, `vm-migrate`, `vm-backup`, `vm-image-read`, `vm-image-write` and `vm-confirm-dead` of a namespace. `vm-console` and `vm-backup` are in no shorthand policy, because both give access to the data in the guest. Neither is `vm-confirm-dead`, because a wrong answer can destroy a disk.
- Every action is in the audit log, publishes an event and shows in the UI of the objects at once. A page for VMs in the UI comes later.
- **Console.** The exec stream of an allocation carries input, output and the size of a terminal through the servers already (`client_alloc_endpoint.go:374`). The console uses the same way. QEMU listens on a unix socket, and no port of the host is opened. A second client is refused unless it asks to take over.

**An operation** is `VMOperation`, stored before it starts. The node pulls it, works, and reports phases with a number that only grows. So a change of the leader does not interrupt it, and an agent that restarts continues or ends it. One VM has one operation at a time, because libvirt allows no backup during a migration.

## 6. The runtime on the client

- **Library.** `libvirt.org/go/libvirt` (MIT) with `libvirt_dlopen`, behind the interface `Hypervisor` of section 4.4. A pure Go client exists (Apache-2.0). It also works in builds without cgo, but its API is not stable and it lacks helpers. The decision of 2026-12-05 stays, and the interface keeps the change possible. Builds without cgo have no VMs. The release build for Alpine (musl) needs a test *(prototype)*.
- **Calls into C** have a time limit. A daemon that hangs makes the runtime unhealthy and does not stop the agent.
- **Fingerprint** every 30 seconds: versions of libvirt and QEMU, KVM, CPU features, firmware, pools with total and free space, migration address, and what the versions can do (section 13). The deployer's open question Q10 is answered by it: the migration address is in the configuration of the plugin and becomes an attribute of the node, not `meta`.
- **Domains** are persistent, with the name `norca-<allocation>-<task>` and the IDs of VM, allocation and cluster in the metadata. Autostart is off. The domain of an ended allocation is undefined.
- **VMs without an owner.** An agent can end between the start of a VM and the moment its handle is stored. The IDs are in the domain before it starts, so each VM that runs can be recognized. The runtime implements `LeftoverStopper`, as the other drivers do. At the start of the agent it also compares all domains of this cluster with the allocations. For a domain that the client does not know it asks the servers. If the allocation has no place on this node any more, the VM is shut down, its domain is removed and an event says so. Its disks are never touched. Without an answer of the servers nothing is stopped.
- **Restart of the agent or of libvirt** leaves the guest running. The runtime finds the domain by its ID. If libvirt does not answer, recover returns at once with a handle in the state *unknown*, because the client restores its allocations one after the other and one that waits blocks all (`client.go:714`). An error is wrong too: a failed recover destroys the task and starts it again today (`task_runner.go:1486`).
- **Unknown is never an end.** The wait for the end of the task goes on while the state is unknown. Only two things are an end: libvirt says that the domain is off, or the QEMU process with the recorded PID and start time is gone.
- **End of a guest.** Shutdown from inside is an exit with code 0. A crash is an exit with an error and follows `restart`. A pause because a disk is full is a state of its own with an event, not an end. A reboot from inside is not an end either, and it does not apply changes that wait for a restart, because QEMU goes on. Sleep and hibernation of the guest are turned off.
- **Running is not ready.** libvirt says *running* when the firmware starts. A rolling update would replace the next VM before this one has an operating system. With `agent = true` the health of the allocation counts from the first answer of the guest agent. Without it the checks of the services decide, and a group with neither gets a warning when the job is submitted. Loading an image can take minutes. It happens before the start, can be canceled, and reports its progress as events.
- **Shutdown** asks the guest agent, then ACPI, and turns the VM off after `shutdown_timeout`. `max_kill_timeout` of the client must allow it, and the write check of the object says so.
- **Control groups.** libvirt makes its own. Domains go below a slice for VMs, with weights and limits set by libvirt. Reserved cores are pinned one to one, and the emulator threads go to the shared cores *(prototype)*.
- **Safety.** QEMU runs as the user of the distribution, with sVirt or AppArmor per domain. The runtime refuses to start where a security driver is expected and off. Images are data of strangers: `qemu-img` reads them with limits on time and memory, and formats that name further files are refused, as in the driver `qemu`.
- **Logs.** The serial console goes to the task log, so `norca alloc logs` shows the boot. It can be turned off, as it may hold passwords. The definition of the domain, the user data and the content of the seed disk are never written to the log of the agent, at any level.
- **Always there:** a random number device, so that a guest does not wait for entropy at its first start, and a balloon device, only to read how much memory the guest uses.

## 7. Network

A system libvirt cannot open a tap device by name in another network namespace, because the kernel looks the name up in the namespace of the caller. An allocation has a namespace of its own. The way: the tap stays on the host in a small bridge of its own, and a pair of virtual interfaces joins this bridge to the namespace of the allocation. Everything is ready before QEMU starts, also for an incoming move.

| `mode` | In the guest | Live move |
| --- | --- | --- |
| `bridge` (default) | A fixed private address by DHCP. The namespace translates between it and the address of the allocation. Ports, services, checks and policies work as for a container | The guest keeps its address. The address outside changes, so open connections end and services point to the new place |
| `cni/<name>` | A card in a network of the operator (VLAN, routed network), with the MAC of the VM | If the network reaches both hosts, address and connections stay |

**Several cards.** Each `network` block of a VM is one card, up to eight. A typical VM has one card for its users and one for storage or the other machines of a database:

```hcl
network "main" {
  mode    = "bridge"
  primary = true
  port "pg" { to = 5432 }
}
network "storage" {
  mode = "cni/vlan20"
}
```

- **One card is primary.** It has the default route and the DNS servers, and its address is the one of the allocation. Services use it, or the card that they name with `network = "storage"`. With one card nothing has to be said.
- **At most one card has the mode `bridge`,** because all guests have the same private address there. The others are `cni/<name>`.
- **In the guest** the seed disk has a network configuration that finds each card by its MAC and gives it the name of the block. So a card does not change its place when another one is added.
- **A group has one `network` block today** (`structs.go:7719`), and that stays. The primary card becomes the network of the group. The others are in the `config` of the task, and the runtime calls the CNI plugins for them in the same namespace.
- **Policies** hold for every card. Nothing is forwarded from one card to another on the host. If the rules of one card cannot be made, the VM does not start.
- The scheduler places the VM only on hosts that have all its networks. A move checks the same.

**The address with `cni/<name>`.** Two ways, and the network decides:

- *The plugin gives an address (IPAM).* The runtime hands it to the guest by DHCP on the small bridge. Services and policies know it at once. An IPAM that works for each host alone gives another address after a move, so a live move needs a shared IPAM, or a fixed address in the `network` block of the VM: `address = "<address>/<prefix length>"`. In all other cases the field stays empty.
- *The network has its own DHCP server.* Norca does not know the address before the guest has it. Today an allocation without an address is an error (`networking_cni.go:182`), so this needs a change. The guest agent reports the address, and services are registered then. Without the guest agent this way is refused. Reading leases or the ARP table is not planned: both are guesses about a network that belongs to others.

Plugins that connect with a pair of virtual interfaces (`bridge`, `ptp`) can carry the MAC of the VM. `macvlan` and `ipvlan` accept only their own, so they are refused *(prototype)*.

- **Network policies.** The rules of an allocation are in the hooks for input and output of its namespace (`netpolicy/compile.go`). The traffic of a guest is forwarded there and does not pass them. So the rule set gets the same chains in the forward hook. Without this, a VM is outside every egress policy. It is a condition for the first release, with a test.
- **With `cni/<name>`** the frames of the guest can pass below these rules. They need rules for the bridge family. If a policy that selects the VM cannot be enforced, the VM does not start.
- **The small bridge** has no address and no IPv6, and the host drops what comes from it. Otherwise a guest reaches services of the host without a rule. The host filters bridged traffic too (`bridge-nf-call-iptables = 1` from the deployer), and all guests have the same private address, so each VM needs a connection tracking zone of its own.
- A guest cannot send with another MAC or address than its own.
- IPv6 only with `cni/<name>`, as for allocations today.

## 8. Moving a VM

**Cold move:** shutdown, release, start on the other node. It works with shared disks today, with the present paths of the scheduler. A disk in a local pool is copied on the way:

1. The operation chooses the target, and the disk takes its space in the pool there. The new copy is *writing*.
2. The VM is shut down. The old host reports the end.
3. The target loads the disk straight from the old host (section 8.1), with TLS and a permission of the servers for this disk only. An interrupted copy continues. At the end the target compares the digest.
4. One Raft entry makes the target the place and the writer of the disk. The VM starts there.
5. The old copy is deleted when the VM has run for ten minutes. Until step 4 any failure starts the VM on its old host again, where nothing was changed.

The VM is off for the time of the copy: a disk of 100 GiB takes at least 1.5 minutes with 10 Gbit/s and 14 minutes with 1 Gbit/s. `norca vm move -cold -dry-run` names the size and the estimate. Only used blocks are copied. A drain moves such VMs one after the other, as far as they fit into its deadline. So the maintenance of a host needs no shared storage from phase 4 on. Without the stop it is phase 9.

**Live move.** The scheduler of today stops an allocation and starts its replacement, which waits until the old one ended (`allocwatcher`, `migrate_hook.go:59`). A live move needs both at the same time. This is new work in the scheduler, and it is only for the VM runtime:

1. The operation names the VM. The leader chooses a target with the simulation of `norca alloc move`, and checks CPU features, versions, networks, space and volumes.
2. One plan places a second allocation, bound to this node and to the operation. The old one stays wanted. The plan is taken whole or not at all. From now on the record of each disk names both nodes.
3. The client of the target prepares directory, network, volumes and seed disk, and tells libvirt to expect the VM. Services are not registered. It reports *ready*.
4. The servers write *go*. The source starts the migration from libvirt to libvirt with TLS, with the order that **the guest stays paused on the target**. A restart of an agent does not end the migration.
5. The source reports that its guest is stopped, with certainty. One Raft entry makes the target the writer of the disks and the new allocation the VM, and ends the old one as *moved*. No restart rule applies to it.
6. The target sees this entry and lets the guest run. Services move, and the source gives the volumes free.

libvirt alone does not decide who runs. If the last answer of the target is lost, the source continues its guest and both sides say *running*. libvirt documents this and leaves it to lock managers. With the paused target and the entry of step 5, the guest on the target runs only after the one on the source is stopped for sure. The price is a longer pause: one round to the servers, and until a new leader is there if the leader is lost in this moment.

| Lost while the move is open | Result |
| --- | --- |
| Before *go* | The VM goes on at the source, and the target is cleaned up |
| Agent of the source or the target | The step waits for it. The guest runs or is paused, and never runs twice |
| Node of the target, before step 5 | The source continues its guest. The target needs a proof before the disks have one node again |
| Node of the source, before step 5 | The target stays paused until there is a proof for the source. If its memory is complete, it becomes the writer then. If not, it is removed and the VM starts new from its disks |
| Node of the source, after step 5 | No effect |
| Both nodes | One proof for each |

- **Post-copy** (the guest runs on the target before its memory is there) is off. When it breaks, the guest is lost.
- **A guest that writes faster than the network:** libvirt slows the guest down after a while. The operation has a time limit and an allowed pause (default 500 ms), and ends without a move otherwise.
- **Drain, rebalancer and `drain_on_shutdown`** use the same operation. If a live move is not possible in a drain, `on_drain` decides: `migrate` (live, else cold), `live-only` (the drain reports what holds it) or `shutdown`.
- **A copy of a local disk turns the VM off for a long time,** so nothing starts it without a word:

  | Started by | VM with shared disks | VM with a local disk |
  | --- | --- | --- |
  | Operator (`norca vm move`) | Live or cold | Live (phase 9) or cold, with the estimate |
  | Drain | By `on_drain` | Live, else cold only if the estimate, with the VMs before it, fits into the deadline of the drain. Otherwise the VM goes on, and the drain reports it with its size and estimate |
  | Rebalancer | Only live | Only live |
  | `drain_on_shutdown` | By `on_drain` | Only live. Otherwise the VM is shut down and stays on its node |
- **Disruption budgets.** A live move does not count as a disruption. A cold one does.
- **Limits:** 2 moves for each node and 5 for each region at the same time, both configurable, and a bandwidth for each node (section 8.1).

**What goes along.** A live move is complete only if all of this is on the target. Each point is a check of step 1 or 3, and `dry_run` shows them one by one:

| Part | How it gets there |
| --- | --- |
| Memory and the state of the devices | The migration of QEMU |
| Disks on shared storage | Attached on both nodes for the time of the move (below) |
| Disks in a local pool | Copied by QEMU while the guest runs (phase 9) |
| The image below a root disk | A root disk that is a layer on an image needs the same image, by digest, on the target first. The target loads it from its source. If the source has it no longer, it comes from the old host. A full clone needs none |
| Variables of UEFI, state of the TPM | By libvirt *(prototype)* |
| Seed disk | Made again on the target from the same content, before the start of the move. Its device has to be equal on both sides |
| Machine type, CPU features | Equal by section 4.1 and `model = "cluster"` |
| Address and MAC | Section 7 |
| Bitmaps of the backup | With the disk, else the next backup reads the whole disk |
| Open consoles | Cut, the user opens them again |

**Ready for it from the start.** The live move is built in phase 8, but its conditions are kept from phase 1 on, so that no VM of an earlier phase is locked out of it: a fixed machine type, serials of the disks, no shared directories, no paths of one host in the definition of the domain. From phase 2 on `norca vm status` shows if a VM could move live, and what stands against it.

**A replaceable VM** (`driver = "vm"`) is replaced and not moved, as a container is. Its new instance starts first, if the job says so.

**Both nodes need the disks for a moment.** CSI has no word for this. A volume with `single-node-writer` cannot be used on two nodes. So a live move with a CSI disk needs a volume with `multi-node-multi-writer` and `block-device`. The storage then lets two nodes write, and only the record of section 9 allows the second one, for the time of the move. A plugin that cannot do this gets a cold move, and `dry_run` says why.

### 8.1 The way of the data

**Disks, memory, images and backups of a VM never go through the servers of Norca.** Only the console does, as `alloc exec` today. They decide, give permissions and store the progress, which is a few kilobytes for a move of any size. There is no way around by the servers either: if two hosts cannot reach each other, the move is refused before the VM stops, and `dry_run` names the address and the port.

This differs from `ephemeral_disk { migrate = true }`. There the client falls back to the servers when the direct way fails, and always uses them between datacenters. That is made for small directories. The VM runtime does not use this code path.

| Data | Way | Port on the VM hosts |
| --- | --- | --- |
| Live move: control | libvirt to libvirt, TLS | 16514, opened by the `libvirt` block of the deployer today |
| Live move: memory, and local disks (phase 9) | QEMU to QEMU, TLS | 49152 to 49215, opened today. That the copy of a disk stays in this range and is encrypted is part of P4 |
| Cold move of a local disk, image from the old host | Client to client, mutual TLS | 4653, **new**. The `vm` block opens it from the same sources as 16514 |
| Image, backup and restore with S3 or a registry | Host to store | None, outgoing only |
| Image and backup in a `directory` | Host to the shared storage | None, the mount of the host |
| Upload of an image from the CLI | To S3 or the registry straight. For `directory` to a VM host. If the CLI cannot reach one, it says so, and the image can be copied into the directory by hand | The HTTP port of the client |

- **Why a new port.** 4651 serves the directory of an allocation, only inside of one datacenter and on the address of the cluster. The new listener has the same checks (certificate of the region, permission for one disk that ends), but it is on the migration address, continues after an interruption and serves one block range at a time. It runs only on VM hosts.
- **A network of its own.** With `migration.address` or `migration.interface` of the deployer, all of the first three rows use that network. This is the advice for local disks. Without it they share the network of the cluster.
- **Bandwidth.** `move_bandwidth` of the plugin limits the sum of all moves of a host. The default is half of the speed that the client finds for the interface. The limit is also given to libvirt for live moves. So the heartbeats of the client and the traffic of other work keep their part.
- **Servers on the same machines.** A master can also be a VM host. Then a copy uses the disk and the network of a server, although it does not go through its process. A slow disk delays Raft. So the deployer warns about a `vm` block on a master, and a separate disk and migration network are the advice there.
- **Between datacenters of a region** the way is the same: straight from host to host, on the same ports, over the line that connects the datacenters (a VPN or a routed network of the operator). Norca builds no tunnel for it. The default sources of the ports are all VM hosts of the plan, also those of other datacenters. If the hosts do not reach each other, the way is a backup and a restore.
- **Only an operator moves a VM to another datacenter,** with `norca vm move -datacenter <dc>`. The scheduler, a drain, the rebalancer and the start after the loss of a host keep it in its own. The speed of the card says nothing about the line between two datacenters: half of 10 Gbit/s fills a line of 1 Gbit/s, which also carries Raft when the servers are in several datacenters. So such a move has a limit of its own, `move_bandwidth_wan` of the plugin, for the sum of these moves of a host. There is no default, and without it the move is refused with this reason. Only one such move runs at a time in a region.
- **A live move between datacenters** also needs storage and a network that reach both. `dry_run` checks it.
- **Between regions** there is no move, only a backup and a restore.
- **500 GiB, all blocks used:** at least 72 minutes with the whole of 1 Gbit/s and 7 minutes with 10 Gbit/s, and twice that with the default limit. So `norca vm move` shows the estimate and asks before it stops a VM for more than five minutes. In phase 4 the VM is off for all of this time. Phase 9 copies while it runs.

The lab case of phase 4 measures the traffic of the servers during a copy and fails if it grows with the size of the disk.

## 9. One writer for each disk

This is the greatest danger for the data of a VM. The guest is a child of libvirt, not of the agent. When the agent or the network of a node ends, the VM can go on and write. A second VM on the same shared disk destroys the file system.

**The servers of today do not prevent it.** When a node is down, the volume watcher gives its volumes free, and without a controller in the plugin nothing happens in the storage (`volumewatcher/volume_watcher.go:230`, `csi_endpoint.go:1005`). After a restore of the state, running allocations are marked as lost and replaced. For a container this is a short overlap. For the disk of a VM it is the end.

**So the protection is on the disk, not on the VM.** Each `VMDisk` has one writer: the allocation and its node, in Raft. The CSI volume of a `VMDisk` belongs to it, and no other job can claim it. A new writer is entered only when there is none. The check is in the state machine of the servers, so no path goes around it: plan, claim, release, move, restore, or a management token.

The writer is removed only by a proof that the old one cannot write any more:

| Proof | Remark |
| --- | --- |
| The client reports the end of the guest | Only a certain end (section 6). *Lost* and *down* are not proofs |
| The node started again | By the boot ID, which the client reports as an attribute from now on. Autostart of domains is off |
| Node scaling deleted the machine | The provider confirms it |
| The storage cut the access of the node | Only for plugins that the administrator names, because many plugins confirm a detach that stops nobody |
| An operator says so: `norca vm confirm-dead <vm>` | Own right, audit log |

`on_node_loss` says what follows: `fence` (default) starts the VM elsewhere after the proof. `wait` starts it only on its old node or by an operator.

**Without one of these proofs a person must decide.** `norca vm status` and an event say which host is meant and what to do. That is the usual case for hardware of one's own, until the host can be turned off from outside.

**Turning the host off** (phase 5). A `VMFence` names the management board of one host:

```hcl
kind = "vm.norca.io/VMFence"
name = "vm1"

spec {
  node        = "vm1"
  type        = "redfish"
  endpoint    = "https://vm1-bmc.example.com"
  secret_path = "vm/bmc-vm1"
  delay       = "5m"
}
```

1. The node is down, and `delay` (default 5 minutes) is over. There is at least one VM on it with `on_node_loss = "fence"` whose disks another host can reach. Without such a VM nothing is turned off, because containers on this host may still run well.
2. Two other VM hosts try to reach libvirt on this host (port 16514). If one of them gets an answer, the host runs and only its agent is down. Then nothing is turned off: its VMs may be well. An event and `norca vm status` say so, and an operator decides. With fewer than two other VM hosts that can try, the one that there is decides, and without any an operator does.
3. The leader stores the intent in Raft, then orders *off* at the board. After a change of the leader the new one goes on.
4. Only the answer that the power **is** off counts as the proof. An accepted order does not, and neither does a board that is silent: it can have lost its power together with the host, or only its network.
5. The disks get free, and the VMs start elsewhere in the same datacenter. After that the host is turned on again (`after = "on"`, the default) or stays off.

- **Not in a storm.** One host at a time, and none when two or more VM hosts are down and they are more than a third of all. So it also works with two hosts. Then the network of the servers is probably the cause, and an operator decides.
- **A host that also runs a server** is turned off only if the other healthy servers have a majority without it. Otherwise an operator decides.
- **No answer is not a proof.** The check of step 2 can only stop the order. That the host is silent never frees a disk.
- **Tested before it is needed.** The servers log in at each board once an hour and read the state of the power. A board that does not answer is an event and a mark at the host, not a surprise in the night. `norca vm fence test <node>` turns a host off on request, when it runs no VM.
- **A VM with a disk in a local pool** does not start elsewhere. Its disk is on the lost host. It needs a backup or the return of the host.
- **The servers log in with a user and a password,** which `secret_path` names in the secret store. Other ways to log in, such as a certificate of the servers, are left for later.
- **The certificate of the board is always checked,** and there is no setting that turns this off. The servers send the password of the board and trust its answer that the power is off. Somebody who answers in its place gets the password, and could make Norca start a VM twice. So only `https` is accepted. Without a further field the certificate needs a CA that the servers trust. `ca_cert` names an own CA. `cert_fingerprint` (SHA-256 of the certificate) is for boards that signed their certificate themselves, as most do when they are new. A certificate that does not match counts as no answer: it proves nothing, no password is sent, and an event names the fingerprint that was seen.
- **Name or address.** Both work in `endpoint`. If the name server runs in this cluster, an address is safer, because the board is needed when something is broken.
- **The network of the boards** belongs apart from the others, open for the servers only. The user of the board gets no more rights than the power needs. The documentation says both.
- `redfish` comes first. `ipmi` follows in phase 10 for older boards. It has no certificates, and its protection of the password is weak, so the documentation advises it only for a closed network.

**The client also acts for itself.** `self_stop_after` (default off) turns the VM off after this time without a server. It runs before the client restores its other work, and can end QEMU by its PID without libvirt. It is a field of its own and never a proof for the servers. `stop_after_client_disconnect` is refused for VMs, because the servers read it as the permission to start a replacement.

**After a restore of the state of the servers** all disks have an unknown writer. Each VM host reports its domains and disks. A VM starts when its old host reported the end, or was confirmed as dead. In the first releases the old host stops its VMs in order, as clients do with all work after a restore. Taking them over without a stop is later work.

## 10. Disks

| Place | Format | Survives the allocation | Live move | Incremental read for backup |
| --- | --- | --- | --- | --- |
| Local pool | qcow2 | Yes, on its node | Later, with a copy of the disk | Yes, by the bitmaps of QEMU |
| CSI volume, block | raw | Yes | With `multi-node-multi-writer` | No. The whole disk is read, only changed parts are sent |
| CSI volume, file system | qcow2 in a file | Yes | With a shared file system | Yes |
| Ceph RBD by libvirt, without CSI | raw | Yes | Yes | No, as for block. Phase 10 |

**CSI.** The way exists: the client gets the path of the block device from the plugin (`csimanager/volume.go:96`) and gives it to the driver as a mount. Two things are missing. The driver does not learn that the path is a device, and nobody tells the guest that a volume grew. A disk with `csi { }` makes a `CSIVolumeRequest` that the VM owns, so creating, growing and deleting volumes is not written again. An existing volume is named with `volume = "<id>"`.

**Local pools** are directories that the operator names in the plugin block:

```hcl
plugin "vm" {
  config {
    enabled             = true
    migration_interface = "eth1"
    pool "local" {
      path       = "/var/lib/norca-vms"
      reserved   = "10%"
      overcommit = 1.0
    }
    image_cache {
      pool     = "local"
      max_size = "100GiB"
    }
  }
}
```

- **`migration_interface`** names the card for the moves of VMs (section 8.1), and the client takes its first IPv4 address. The same block then fits all hosts. `migration_address` gives an address instead, as in the `libvirt` block of the deployer. Without both it is the address of the node in the cluster.
- **Space is counted by the servers.** Today `ephemeral_disk` is one number, compared with the file system of the allocation directory, and nothing enforces it. The plan applier only adds up allocations, so it does not see the disk of a VM that is off, a disk that grows, or one that a restore kept. So each pool of a node has one counter in the state. A `VMDisk` takes its space there when it is made or grows and gives it back when it is deleted. Root disks of replaceable VMs, the image cache and the scratch space of backups count too. The scheduler reads the counter, and the state machine decides. Quotas get `vm_disk_mb`.
- **A new local disk** goes where the scheduler places the VM first. Then the VM is bound to this node.
- **A full pool** pauses the guest and does not damage it. The runtime sets this explicitly and sends an event. After space is free again, the guest continues.
- **Files, not storage pools of libvirt.** The runtime makes, clones and deletes the files itself. The pools of libvirt refuse a refresh while another disk is made, and their upload of sparse files is broken from 9.6 up to 10.1, which includes Ubuntu 24.04. A new disk gets a temporary name and its own name only when it is complete, so a disk that was half written is never started.
- **Sizes** are compared with the virtual size of the image, not with the size of its file. A disk that is smaller than its image is refused before anything is loaded.
- **Disks are never in the allocation directory.** `alloc fs` serves it, and the garbage collection deletes it.
- **`delete_disks = false`** keeps the disks of a deleted VM. `norca vm disk list` shows disks without a VM.

**Snapshots.** Their purpose is the way back from a change, for example an update of the operating system:

```shell
norca vm snapshot create db1 -name before-update
norca vm snapshot list db1
norca vm snapshot restore db1 before-update
```

- **A snapshot has all disks of the VM at one moment,** and no memory. With the guest agent the file systems are frozen for that moment. After a restore the VM starts as after a shutdown (with the agent) or a power failure (without it).
- **Local pool.** While the VM runs, new writes go to a small layer for a moment, the file below is still and is cloned, and the layer is merged back *(prototype)*. On XFS the clone takes a second and no space at first. On ext4 it is a full copy, and the command says so before. No chain of layers stays, because chains are slow and stand against a live move.
- **CSI.** The snapshots of the storage, with the present API of Norca. A plugin without them refuses, and the error says it.
- **Restore** needs the VM off, or `-stop`. The present disks are kept as a snapshot of their own first, so a restore can be undone.
- **Expiry** is 7 days by default, because a forgotten snapshot fills the pool. The space of a clone grows with every change of the VM, so a snapshot takes the full size of its disk in the counter of the pool.
- **A move of a local disk** leaves no snapshot behind without a word: it is refused while there are snapshots, unless `-with-snapshots` copies them or `-drop-snapshots` deletes them.
- **A snapshot is not a backup.** It is on the same storage and is lost with it.

## 11. Images

**Sources are named before.** An administrator defines each source once as a `VMStore` with `use = "images"`, as a host names its container registry and the login for it. A VM names the source and the image, `company/debian-13`, or only the image for the default source. It never names an address. So the administrator decides where images come from, a source can move without a change of any VM, and the login is in one place. An address in a VM is refused, also in a job.

| `type` | What it is | Can be listed | Can be written |
| --- | --- | --- | --- |
| `https` | Fixed files of a web server. The object names each one: `image "debian-13" { url = "...", checksum = "sha256:..." }` | Yes, from the object | No |
| `s3` | A bucket or a prefix of its own | Yes | Yes |
| `registry` | A container registry that is there already. An image is an artifact in it, with name, tag and digest | Yes, by its API | Yes |
| `directory` | A directory at the same path on all VM hosts, as an NFS mount | Yes, by a VM host | Yes |

- **Without S3** the images come from `https`, `registry` or `directory`. Uploads and captures need one that can be written. Without any `VMStore` there are no images, and the error says so. The hosts do not keep the only copy of an image: they have a cache, and copies between them would be a store of our own to build and repair.
- **The list** comes from the sources and is not kept in Raft. The leader reads each source every few minutes and on request, and answers `GET /v1/vm/images` from memory. A source that does not answer shows its last list and its error. In `s3` and `directory` a small file beside each image describes it (name, digest, sizes, format, architecture, firmware), so a new cluster sees the images of an old one at once.
- **A name becomes a digest** when a job or VM is submitted, and the digest is stored with it. So all instances of a job version have the same image, also when somebody uploads a new one under the same name meanwhile.
- **Registry login.** The registry has to give tokens that are short and for one image. The servers log in with the credentials of the source and hand the token to the node. A registry that knows only a password is refused when the `VMStore` is tested: the servers would have to pass the data through, or each node would get the password.

**An image in `s3` and `directory`** is one object: qcow2, compressed, under the name of its SHA-256.

- **Import** into a source that can be written: from an `https` source, by an upload from the CLI, or from a disk of a VM that is off (*capture*). A node of the pool does the work: load, check the digest, look at the format, convert, and store. S3 cannot confirm the SHA-256 of an object that came in parts, so the image is read back once before it is *ready*.
- **On a node** the image comes into the cache of the pool once, also for ten VMs that start together. The digest is checked before the first use. A clone of a file (reflink) or a qcow2 layer on top of it makes the root disk in a second. The cache is limited, and images in use stay.
- **For a CSI disk** the client writes the image to the block device at the first start. A second write destroys the data. So a `VMDisk` is *new*, *writing* or *ready* in Raft, and *ready* is stored before the first boot. The client writes the first MiB last, and refuses a device whose first MiB is not zero. After a restore of the state the disk is *unknown* and is never written.
- Running VMs do not depend on the source of their image. QEMU can read images from S3 by itself, but only with addresses that expire, and every read of the guest waits for the network.
- **Signed images:** an image can have a signature (the keys of Rigger). A client can demand it.

**A node never has the credentials of a source.** For S3: The servers read them from the secret store (`secret_path` of the `VMStore`) and give the node signed addresses for exactly the objects of its operation, for a short time. A broken node cannot read other VMs, delete backups or replace images. Uploads and downloads go straight between node and S3, not through the servers. Signing is arithmetic on the server and needs no request to S3, except for the start and the end of an upload in parts.

- A signed upload carries the checksum of its content and the condition that the object does not exist (`If-None-Match: *`). Without the condition, the same address replaces the object until it expires.
- A node asks for about 500 addresses at a time, and nothing of it goes into Raft. A full backup of 1 TiB needs about 260,000 addresses, which is more than 100 MB in requests to the servers over its whole time.
- A `VMStore` is tested when it is made: signature, condition, checksum. A store that ignores the condition is refused.
- Addresses signed with temporary credentials end with them. The server renews its credentials in time and gives short addresses.

## 12. Backup to S3

**Format.** A disk is cut into chunks of 4 MiB. A chunk is compressed (zstd), encrypted (AES-256-GCM) and stored once for this VM, under a keyed hash of its content. A backup is an index: the list of the chunks of each disk, and the definition of the VM. So every backup is complete, there is no chain that can break, and an unchanged chunk is not stored again. An interrupted backup continues, because the chunks of the first try are there. The index is an object in S3 in pages. `VMBackup` has only its name, digest and numbers.

**Nothing is shared between VMs.** This stores the system files of similar VMs several times. In return a node that is broken or taken over can only spoil the backups of the VMs that it runs, its key opens nothing else, and deleting never touches another VM.

**What is read:**

- qcow2: QEMU knows the blocks that changed since the last backup (dirty bitmaps, libvirt 7.6 and QEMU 6.1 or newer, which all supported hosts have). Only these are read. The index names the disk and the bitmap that it belongs to, and an old bitmap goes only after the new index is stored. If anything does not fit, for example after a crash of QEMU, a failed backup or a restore, the whole disk is read.
- raw: libvirt has no bitmaps for it. The whole disk is read and hashed, and only chunks that are new are sent. For a disk of 1 TiB this is much reading each night. A CSI snapshot as the source takes the load from the running VM, where the plugin has them.

The runtime opens the backup in pull mode: QEMU offers the state of one moment on a unix socket (NBD), while the guest goes on. QEMU keeps the old content of blocks that the guest overwrites in a scratch file. When this file is full, QEMU gives the guest a write error by default. So the pool reserves space for it, and the runtime cancels the backup before the file is full. The Go client for NBD is a small library with a permissive license, or some hundred lines of our own.

**Consistency.** With the guest agent, file systems are frozen for the moment in which the backup starts (`fsfreeze`), and scripts in the guest can prepare a database. Without it the backup is like a disk after a power failure. The backup says which one it is. `require_agent = true` makes the difference an error.

**Keys.** Each VM has a data key for its backups, protected by the key ring of the cluster and part of the state backup. It is also stored in S3, encrypted for the `age` recipients of the administrator, as the state backup does it. So backups can be read after the loss of the whole cluster, but only with the private key that is outside. The hash of a chunk is keyed, so a store does not show what is in it.

**Schedule and retention** are those of the state backup (hourly, daily, weekly, monthly). Deleting unused chunks is an operation of the VM, so it never runs beside a backup or restore of it. It decides by the indexes in the store, not by the state of the cluster, which can be older after a restore. Each cluster writes below a prefix of its own and reads others only. Indexes are signed as the manifests of the state backup. Bucket versioning or object lock against a stolen server key is documented. Object lock with extension of its time is later work.

**Without S3** a backup can go to a `VMStore` of the type `directory`, as the state backup can. The other types are refused for backups. The protection is weaker than with S3: every VM host can write into the directory, so a broken host can delete the backups of all VMs, although it cannot read them. The documentation says so. For images the digest stored with the job or VM shows a file that was exchanged.

**Restore** makes new disks and never writes over the disks of a VM:

- `norca vm restore <backup> -name db1-restored` makes a new VM. With `-no-network` it starts without a network.
- `-replace` swaps the disks of a VM that is off, and keeps the old ones until they are deleted.
- `-file` lists and restores from a store without the objects in the cluster, for a new cluster.
- A restore checks every chunk. `VMBackupSchedule` can test a backup: restore, start without network, wait for the guest agent, delete.

**Code.** The S3 part of the state backup (`norca/backup/destination.go`: S3 client, TLS, encryption, signatures, retention) becomes a package that both use. New are chunks, signed addresses and the deletion of unused chunks.

## 13. Hosts, versions and the deployer

What the versions of the distributions can do:

| | Debian 12, Ubuntu 22.04 and 24.04 | Debian 13, RHEL 9, Alpine 3.23 |
| --- | --- | --- |
| VMs, live move with shared disks, backup with bitmaps | yes | yes |
| Live move with a shared directory (virtiofs) | no | yes, not in the first releases |

The runtime asks each host what it can do and never decides by the name of the distribution.

### 13.1 Must the deployer make a file system?

**Not for VMs in general. Yes, as an option, for local disks.**

| Disks of the VMs | What the host needs |
| --- | --- |
| Only CSI or Ceph | No file system of its own. A directory for the image cache is enough |
| Local pool, few VMs or a test | A directory on the system disk works |
| Local pool in production | An own file system on an own disk or logical volume |

An own file system has three reasons. A growing qcow2 file cannot fill the system disk or the directory of the agent. The free space that the scheduler counts is only for VMs. And XFS can clone a file (reflink), so a new VM or a snapshot takes a second and no space. ext4 cannot clone. It works too, with the image as a lower layer. LVM thin, ZFS and Btrfs are not in the first releases: the thin pools of libvirt are not usable, and the other two need special settings for VM disks.

The deployer has no such function today. It is worth its own block, also for `data_dir`, for host volumes and for databases:

```yaml
storage:
  - name: vms
    hosts: [vm1, vm2]
    device: /dev/disk/by-id/nvme-SAMSUNG_X_S4EV...   # or by node in the inventory
    filesystem: xfs                                   # xfs or ext4
    mount: /var/lib/norca-vms
```

Rules, because formatting cannot be undone:

1. Only a device by the identity of the disk (`/dev/disk/by-id`). `/dev/sdb` can be another disk after a boot, and `by-path` names a slot, so both are refused.
2. The deployer formats only a device that is provably empty: no signature, no partition, no holder, not mounted, and the first and last MiB are zero. If a check fails or gives an error, that is *not empty*. The check runs again under an exclusive lock directly before the format, and the tool runs without its force option.
3. The check runs for all nodes before anything is changed, and one refusal stops the run. A disk that two nodes see (by WWN or serial) is refused. There is no option to force it. The error names what was found, and the operator cleans the disk by hand.
4. The deployer chooses the UUID and writes it to the record before the format, so an interrupted run continues. The next `apply` knows its own file system and only mounts it. **If the record names a file system that is not there, the run stops** and nothing is formatted: the disk was changed or is broken. A foreign file system is used only with `adopt: true`, and is never formatted.
5. The mount is by UUID, with `nofail`, and the agent waits for it. If it is missing, the directory below is locked and empty, so no VM writes to the system disk without notice. The pool is then unhealthy.
6. A decommission, also with `purge_data`, unmounts and never deletes or formats.

The same block gives the directory its label for SELinux (`virt_image_t`) and the owner. In the plan, `vm:` writes the plugin block of the client: pools, migration address (from the `libvirt` block) and limits. The credentials of S3 are not in the plan, because they are in the secret store.

The example script `prepare-data-disk.sh` of the deployer takes every error of `blkid` for *empty* and formats then. The block replaces it. The script needs a fix before that.

Machines of node scaling are not VM hosts in the first releases, as decided for `libvirt`.

### 13.2 Addresses and certificates

No address is built into Norca. The operator gives them, and only for the functions in use:

| Address | Whose | Who uses it | When it is needed | How it is protected |
| --- | --- | --- | --- | --- |
| `address` of a `network` block (section 7) | The VM, on one of its cards | The guest, and who talks to it in this network | If the network of each host gives its own addresses and the VM must keep its address after a move | Network policies say who can reach it. Norca does not encrypt this traffic. The program in the VM does, for example the TLS of a database |
| `endpoint` of a `VMFence` (section 9) | The management board of a host | The servers | If Norca is to turn off a host that is lost | `https`, and the certificate is always checked, by a CA or a fingerprint. The password is in the secret store |
| `migration_interface` or `migration_address`: live move (section 8.1) | The VM host | The other VM hosts | If the moves are to use a network of their own | Mutual TLS with a CA for libvirt alone, one for each region. The address is in the certificate of the host. QEMU refuses a move without TLS, and the firewall lets in only the other VM hosts |
| The same, for the copy of a disk or an image, port 4653 | The VM host | The other VM hosts | As above | Mutual TLS with the certificate of the region, and a permission for this one disk that ends |

This table also belongs in the public documentation, on the page about the VM hosts. Each row goes there with the phase that builds it: the card of a VM with phase 3, the copy of a disk with phase 4, the board with phase 5 and the live move with phase 8.

## 14. Prototype first

Six points can change the design. Each gets a small program on two hosts of the lab with nested KVM, before any code of the product. The results go into this document.

| | Question | If not |
| --- | --- | --- |
| P1 | Network of section 7: tap on the host, namespace, address translation, policies in the forward hook and for bridges, connection tracking zones, no way to the host, and an incoming move | A libvirt session for each VM inside the namespace |
| P2 | `libvirt_dlopen` in the glibc and musl release builds, and a hanging daemon | The pure Go client, or a helper process |
| P3 | Control groups: slice of libvirt, pinning, memory overhead of QEMU | Limits by the client from outside |
| P4 | Live move with a block device on both hosts and a paused target, with UEFI, TPM and seed disk. Loss of each agent and each daemon in each step | Only cold moves |
| P5 | Backup: bitmaps after shutdown, after a move and after a crash. Reflink copy of a running qcow2 | Whole reads, no local snapshots |
| P6 | The guest: can QEMU, as the user of the distribution, read a seed disk in the secrets directory? Machine types of all supported hosts, disks by serial, the same instance ID after a move, `cni/<name>` with and without IPAM | Seed disk in a directory of its own in memory. A node pool has one distribution. `cni/<name>` later |

## 15. Phases

The order follows the tests: first everything that one host can show, then two hosts with the VM off, then the loss of a host, and live moves only when all of this is safe. Every phase is usable alone.

| | Content | Hosts in the test | The test shows |
| --- | --- | --- | --- |
| 0 | Prototypes P1 to P6 | 2 | The answers of section 14 |
| 1 | **Replaceable VM.** `driver = "vm"`, `VMStore` with images by `https`, root disk in a pool, seed disk, one card with policies, console, recover, the interfaces of section 4.4, VMs without an owner, health by the guest agent, statistics | 1 | Start, stop, crash, update of a job. The agent and libvirt end at every step, and the guest goes on |
| 2 | **VM with a name.** `VirtualMachine`, `VMDisk` in a local pool with one writer (section 9), power, operations, API, CLI, rights, counters of the pools | 1 | Off and on with the same data and identity. No second start on a disk, whatever ends |
| 3 | **Snapshots and several cards** | 1 | Way back after a broken update. Two networks, and no way between them |
| 4 | **Moves with a stop.** CSI block disks, copy of local disks, drain | 2 | Move and drain there and back, with a failure in each step. The digest of the disk is equal. A drain with a short deadline leaves the VM running. A move to another datacenter without its limit is refused |
| 5 | **Loss of a host.** `confirm-dead`, `VMFence` with Redfish | 3 | The power of a host is cut. The VM starts elsewhere only after the proof. A silent board starts nothing, and neither does one with another certificate. With only the agent stopped, the host stays on |
| 6 | **Images.** Sources of the types `s3`, `directory` and `registry`, lists, upload, capture | 1 | The same image from each source, a wrong digest, a source that is gone |
| 7 | **Backup and restore,** schedules, keys, tests of backups | 2 | Restore into an empty cluster. An interrupted backup goes on |
| 8 | **Live move with shared disks.** Drain, rebalancer and `drain_on_shutdown` move live | 2 | The table of section 8, line by line. A guest that counts shows no step back and no second writer |
| 9 | **Live move with local disks** | 2 | As 8, with the copy |
| 10 | **Rest:** attach and detach while running, Windows guests, IPMI, Ceph RBD without CSI, devices of the host, take-over of running VMs after a restore of the state | 1 to 2 | Each one alone |
| 11 | **Web UI:** page of the VMs with state, console, actions, operations, snapshots and backups | 1 | The tests of the UI and one walk through it |

What needs what: 2 needs 1. 3, 4 and 6 need 2. 5 needs 4. 7 needs 3 and 6. 8 needs 4. 9 needs 8. 11 comes last. 3 and 6 can change places with their neighbors if it helps.

Deployer: the `storage` block is independent and can come first. The `vm` block comes with phase 1.

### 15.1 How it is tested

| Level | What runs | When | Aim |
| --- | --- | --- | --- |
| Unit | A fake `Hypervisor` that can fail, hang or answer late at each call, on Linux and Windows | Each change, in CI | Under a minute |
| Model | Random orders of plan, claim, move, loss, restore and proof against the state machine: never two writers | Each change, in CI. Longer before a merge | A minute |
| Host | The runtime against a real libvirt with one small guest, without servers | Before a merge that touches the runtime | A few minutes |
| Lab | One case for each phase, `vm-1` to `vm-9`, in steps that can run alone | At the end of a phase | About 15 minutes for a case |

- **The lab has what is needed.** The case `libvirt` runs guests with nested KVM on three machines already, moves a cirros guest live and keeps its image. The new cases start from it. The lab runner can cut the power of a machine, so a small Redfish server in front of it makes phase 5 a real test. The CSI test plugin gets a block mode.
- **Small guests.** cirros for most steps, as it starts in seconds. One Debian guest for cloud-init, the guest agent and snapshots.
- **A phase begins when the case of the one before is green.** Its open faults are fixed first and not carried along.
- **No full lab for each phase.** Only the new case and those of the parts that were touched. For phases 2, 4 and 8 these are the cases of the scheduler, CSI and drain. One full run comes after phase 5, and one at the end.
- **Stops at each step.** Moves, snapshots and backups have named steps. The tests end the agent, libvirt or the leader at each of them, one after the other and not at random, so a fault can be repeated. A random long run comes once, before the end.

## 16. Calls, all confirmed

1. **Internal runtime inside the allocation** (way C), not a plugin and not a runner of its own.
2. **Both ways to a VM:** a job with `driver = "vm"` for replaceable VMs without persistent disks, and the `VirtualMachine` object for those with a name and disks.
3. **One writer for each disk, and only a proof frees it.** On hardware of one's own a VM stays off after the loss of its node until an operator confirms, up to phase 5. This is safe for data and less available.
4. **A live move with CSI needs `multi-node-multi-writer` block volumes** and lets the guest pause until the servers stored the change. Others move cold.
5. **S3 credentials stay on the servers,** and nodes get signed addresses. `VMStore` is an object of the cluster that only administrators write.
6. **Own backup format** with encrypted chunks for each VM. Nothing is shared between VMs, which costs space.
7. **Deployer:** an optional `storage` block with XFS as the default, which formats only an empty device and has no force option. It is built as a change of its own, before phase 1.
8. **Order:** prototypes first, then the phases as listed. Backup (7) comes before live moves (8).
9. **After a restore of the state of the servers** the VMs are stopped in order and started again, and not taken over while they run, in the first releases.

Added later, confirmed on 2026-12-29:

10. **vCPUs and reserved CPU are two numbers** (section 4). One of `mhz` and `dedicated` is required.
11. **The guest keeps its identity:** instance ID, machine type, MAC and disk serials are fields of `spec`, and the machine type is raised only on request (section 4.1).
12. **No shared directories** between host and guest in the first releases. Environment and files go by the seed disk, `identity` and changes by signal or script are refused (section 4.3).
13. **A network with an outside DHCP server needs the guest agent,** and `macvlan` and `ipvlan` are refused (section 7).
14. **Health by the guest agent** where it is turned on (section 6).
15. **Open for other hypervisors:** the field `hypervisor`, a block for what only QEMU knows, and placement by attribute. Only QEMU is built (section 4.4).
16. **Sources of images are named before** by an administrator, and a VM names only source and image. S3 is one of four types, and lists come from the sources (section 11). The kind `VMImage` is not needed any more.
17. **Live moves** come after the backup (phase 8), and their conditions are kept from phase 1 on. A list says what has to go along (section 8).
18. **Loss of a host:** the servers turn the host off by Redfish and start the VM only after the board says that the power is off. One host at a time (section 9).
19. **Local disks move with a stop** from phase 4 on, by a copy from host to host (section 8).
20. **Snapshots** for local pools and CSI, without memory, with an expiry of 7 days (section 10).
21. **Up to eight cards,** one of them primary, and at most one in the mode `bridge` (section 7).
22. **No data of a VM through the servers,** also not as a fallback. Host to host on the migration network, port 4653 for cold copies, half of the link speed by default (section 8.1).
23. **Nothing copies a local disk without a word:** the rebalancer moves VMs only live, a drain copies only what fits into its deadline, and `drain_on_shutdown` never copies (section 8).
24. **A host is checked from outside before it is turned off,** the delay is 5 minutes, and the majority of the servers is kept (section 9).
25. **Only an operator moves a VM to another datacenter,** with a bandwidth limit of its own (section 8.1). The price: after the loss of a whole datacenter no VM starts in another one by itself.
26. **A registry needs short tokens** for one image. One with a password only is refused as a source (section 11).
27. **The interfaces are cut for Hyper-V from the start:** a common part, and `Hypervisor`, `DiskFormat` and `HostNetwork` below it, without types of libvirt or Linux. The common part is tested on Windows from phase 1 on (section 4.4).
28. **The certificate of a management board is always checked,** by a CA or a fingerprint, and nothing turns this off (section 9). Section 13.2 lists the addresses and how each is protected.
