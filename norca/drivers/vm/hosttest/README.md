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
drivers/vm/hosttest/run.sh 192.0.2.10
drivers/vm/hosttest/run.sh 192.0.2.10 TestContract_Host
```

`run.sh` needs root over ssh. `NORCA_VM_TEST_SSH` has more options for ssh, such as `-i KEY`.
The host must have systemd, control groups v2, libvirt, QEMU, `virsh` and `ip`, and **no other work**: the
tests stop, kill and freeze the daemon of libvirt, and take all processors for a time. Only one
run at a time can use a host.

| Variable | Value | Without it |
| --- | --- | --- |
| `NORCA_VM_TEST_IMAGE` | The file of a cirros image | Nothing runs |
| `NORCA_VM_TEST_AGENT_IMAGE` | A cloud image (qcow2, UEFI) with cloud-init. With `qemu-guest-agent` in it, the tests also show when a VM is ready. `TestContract_Host/guest_agent_shuts_down` and `TestRealHost_BIOSImage` need it and fail without it. The cloud image of Rocky Linux 9 has it, that of Debian 12 does not | Tests of cloud-init and of the guest agent are skipped |
| `NORCA_VM_TEST_AGENT` | The program `norca`, built for the host | `TestAgent*` are skipped |
| `NORCA_VM_TEST_CNI` | A directory with the CNI plugins | `TestAgent*` are skipped |
| `NORCA_VM_TEST_LOGS` | A directory of the host that keeps the logs of the agent and of the driver | The logs go away with the test |
| `NORCA_VM_TEST_OTHER_VMS` | `yes` runs the tests on a host that has VMs. These go on, but their tools fail while the daemon is away, and the start of a VM can fail. Do not do it if an agent of Norca on this host has VMs | A host with VMs is refused |
| `NORCA_VM_TEST_CHANGE_CONFIG` | `yes` allows a test to change `/etc/libvirt/qemu.conf` and to put it back | `TestHost_QEMUAsRoot` is skipped |

Images are not in the repository. Compare the checksum of a downloaded image with the one that its
publisher gives.

## What a run leaves

Each test compares the domains, processes, network cards, network namespaces, nftables tables and files of
the host before and after it, and fails if something of its own is left.

You can stop a run with Ctrl+C. `run.sh` then waits until the host is as before, which can take some minutes.
The script `start.sh` does this on the host itself, so it also works if the connection is lost: then the run goes on to
its end first. It ends the agent and the VMs of the run, wakes up the daemon of libvirt and turns on the units that were on.
If a test could change `/etc/libvirt/qemu.conf`, it writes the old file back.

These things stay after each run with `TestAgent*`, because an agent of this host can use them too:

- The chains of the CNI plugins in `iptables` (`CNI-*`, `NOMAD-ADMIN`), without a rule of the tests.
- `/var/lib/cni/networks/nomad`, with the file `lock` and the last address that was given.
- `net.ipv4.ip_forward = 1`, until the next start of the host.
- `/run/norca/vm` and `norcavm.slice`, both empty.

If `start.sh` itself was killed, or the host lost its power, look for this:

- `/etc/libvirt/qemu.conf.norca-t19` is the old `qemu.conf`. While it is there, **QEMU may run as root or
  without AppArmor and SELinux.** Write it back, restart the daemon and delete it. No new run starts before.

  ```sh
  cat /etc/libvirt/qemu.conf.norca-t19 >/etc/libvirt/qemu.conf
  systemctl restart libvirtd.service # or virtqemud.service
  rm /etc/libvirt/qemu.conf.norca-t19
  ```

- If `virsh list` does not answer, the daemon is frozen or off: `systemctl kill -s CONT libvirtd.service`, and
  `systemctl start libvirtd.socket libvirtd-ro.socket libvirtd-admin.socket libvirtd.service`. On some systems the
  name is `virtqemud`.
- `pgrep -af norca-vmtest-` shows the test programs and the agent, which listens on 127.0.0.1:14646. End them.
- Names with `norca-t19-` and `norca-t13-` in `/var/lib`, `/var/lib/libvirt/images`, `/run` and `/run/netns`, links with
  `nt19`, and the VMs whose disk is in such a directory (`virsh dumpxml NAME`).
