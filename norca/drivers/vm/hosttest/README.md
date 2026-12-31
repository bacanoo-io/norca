# Host tests of the VM driver

These tests start real VMs with QEMU and libvirt. They have the build tag `vmhost`, so the usual
`go test ./...` does not run them.

| Tests | What they show |
| --- | --- |
| `drivers/vm/qemu` | The contract suite of the hypervisor, the console and `qemu-img`, without the driver |
| `TestHost_*` in this directory | The driver in a process of its own that a test can kill, without servers |
| `TestAgent*` in this directory | One agent that is server and client: images, jobs, plan, update, revert, console |

## How to start them

```sh
export NORCA_VM_TEST_IMAGE=/path/to/cirros-0.6.2-x86_64-disk.img
drivers/vm/hosttest/run.sh container TestContract_Host
drivers/vm/hosttest/run.sh machine 192.0.2.10
```

`machine` needs root over ssh. `NORCA_VM_TEST_SSH` has more options for ssh, such as `-i KEY`.
The host must have libvirt, QEMU, `virsh`, `ip` and `nft`, and no other work: the tests stop,
kill and restart the daemon of libvirt.

| Variable | Value | Without it |
| --- | --- | --- |
| `NORCA_VM_TEST_IMAGE` | The file of a cirros image | Nothing runs |
| `NORCA_VM_TEST_AGENT_IMAGE` | A cloud image (qcow2, UEFI) with cloud-init. With `qemu-guest-agent` in it, the tests also show when a VM is ready | Tests of cloud-init are skipped |
| `NORCA_VM_TEST_AGENT` | The program `norca`, built for the host | `TestAgent*` are skipped |
| `NORCA_VM_TEST_CNI` | A directory with the CNI plugins | `TestAgent*` are skipped |
| `NORCA_VM_TEST_LOGS` | A directory of the host that keeps the logs of the agent and of the driver | The logs go away with the test |
| `NORCA_VM_TEST_CHANGE_CONFIG` | `yes` allows a test to change `/etc/libvirt/qemu.conf` and to put it back | `TestHost_QEMUAsRoot` is skipped |

Images are not in the repository. Compare the checksum of a downloaded image with the one that its
publisher gives.

## What the container needs, and what it cannot show

The container host must have `/dev/kvm` and control groups v2. With v1 the driver refuses to start
a VM, so `run.sh container` ends at once and says it. It turns IPv6 on in the container.

- It has no systemd. The tests that stop or kill the daemon of libvirt, and all that depends on
  slices and scopes, need a machine.
- It has no AppArmor and no SELinux, so a file that QEMU must not open is not noticed.
- Its kernel is that of the container host. If it has no `act_mirred` or `cls_matchall`, the
  network of a VM does not work.

So the container is for the life of a VM, the disks and the console. A machine counts for the rest.

## What a test leaves

Nothing of its own. Each test compares the domains, processes, network cards, nftables tables and files of
the host before and after it, and fails if something is left. Only the empty chains stay that the CNI plugins make once on a host
for `iptables`. The names of the tests begin with
`norca-t19-` or `nt19`. If a test program was killed, look for these names.
