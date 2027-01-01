## Unreleased

BREAKING CHANGES:

* server: A follower that refused one request of the leader, as after an error of its disk, gets new entries again. Before, it could stay behind until a restart, although its heartbeats went on. An old leader can no longer confirm itself for a consistent read with answers that are older than the read or that come from servers without a vote. Both are fixes of the Raft library, `v1.8.0-norca.2`.

* server: The process of a leader whose disk does not answer ends by itself: when a write into the Raft store has not returned for 30 seconds, the server closes its connections, logs the error `the agent ends its process now, without a shutdown` with the reason, and exits with code 1. Another server can lead the region then. Before, such a server stayed the leader for as long as the disk hung, and the region took no writes. Run the agent under a service manager that starts it again, such as systemd with `Restart=on-failure`. Tasks on the same node go on. This also happens when the file system of `data_dir` is frozen for more than 30 seconds, as for a snapshot of its volume, and in a region with one server. A server that is not the leader only logs an error, and the time in which the whole machine is paused does not count. An agent with `-dev` does not watch its store. There is no option for it.

* jobs: The options `advertise` of a `check` and `enabled` of a `logs` block are gone, and a job file that sets one is refused. Nothing read them: `logs { enabled = false }` left the collection of the logs on. Use `disabled = true` to turn it off. The fields `ServiceCheck.Advertise` and `LogConfig.Enabled` of the Go client are gone too.

* jobs: The `destination` of a `template` cannot be one of the files that Norca writes into the `secrets` directory itself, such as `secrets/norca_token`, as it was already for the files of a `secret`. Before, the one that was written last stayed.

* jobs: The `env` of a task cannot set the variables that tell a task which one it is and where its files are: `NORCA_ALLOC_DIR`, `NORCA_TASK_DIR`, `NORCA_SECRETS_DIR`, `NORCA_ALLOC_ID`, `NORCA_SHORT_ALLOC_ID`, `NORCA_ALLOC_NAME`, `NORCA_ALLOC_INDEX`, `NORCA_TASK_NAME`, `NORCA_GROUP_NAME`, `NORCA_JOB_ID`, `NORCA_JOB_NAME`, `NORCA_JOB_PARENT_ID` and `NORCA_PARENT_CGROUP`. The servers refuse such a job. Where they cannot see it, as in a template with `env = true`, the task has the value of the client and a task event names the variable. All other `NORCA_` variables can be set as before.

* exec, java: `pid_mode = "host"` and `ipc_mode = "host"` of a job are refused, unless the operator allows them with the new options `allow_host_pid_mode` and `allow_host_ipc_mode` in the configuration of the plugin, or has set the default mode of the plugin to `host`. The nodes that allow it have the attributes `driver.exec.host_pid_mode.enabled` and `driver.exec.host_ipc_mode.enabled` (`driver.java...` for java), and the servers place such a task only there: its group gets a constraint, which `norca job plan` names when no node fits. Before, the operator could not forbid it, and a task with such a mode sees the processes of the host.

* client: Where `root` is refused as the user of a task (`user.checked_drivers`, `user.denylist`), a `user` that is only a number needs a group too, as `user = "1234:1234"`, unless the node has a user with that ID. Before, `exec` and `java` ran such a task with the group of root. When the node has the user, but the passwd file that the task sees does not, those drivers refuse the task for the same reason. `norca job validate`, `plan` and `run` warn about such a user.

* qemu: Where the plugin has `image_paths`, a task needs the new option `format`, and only the formats `raw`, `vdi`, `vhdx` and `vpc` are allowed, as an image of another one can name further files, which `image_paths` does not see. Convert such an image, as with `qemu-img convert -O raw`. Without `image_paths` a task can set `format` too, and QEMU takes the image for that. It finds the format out by itself only when none is given, as before.

* exec2: A task cannot run as `root`, unless the operator allows it: `exec2` is one of the default `user.checked_drivers`, as `exec`, `java` and `qemu` are.

* exec, java: Script checks, and scripts of a `change_mode`, run with the user, the groups and the capabilities of the task. Before, they ran as root in its chroot.

* exec, java: A task that does not run as `root` has only the Linux capabilities that its `cap_add` names, and none without it. A task that opens a port below 1024 needs `cap_add = ["net_bind_service"]`. A task that writes into a volume or a directory of root needs a `user` that may, or other rights on it: before, it could write there as every user.

* qemu: Where the plugin has `image_paths` but no `args_allowlist`, a task with `args` is refused, as an argument can name another image. Set `args_allowlist` to the options that jobs may use. An option on that list is allowed with every value, so one that opens files, as `-drive`, `-blockdev`, `-hda` or `-cdrom`, is a way past `image_paths` again.

* exec, java: A task that the operator lets run as `root` has the capabilities `sys_admin`, `dac_read_search`, `sys_module`, `sys_rawio` and `sys_boot` only when its `cap_add` names them, or `all`, and `allow_caps` of the plugin has them. The same holds for `sys_ptrace` where the task has the PID namespace of the host, by its `pid_mode` or the `default_pid_mode` of the plugin; with one of its own, root keeps it. Without `sys_admin` no mount works in the task. Before, each such task had them, and could reach and change files of the node that it sees read only or not at all, or the node itself. `dac_override`, with which root reads and writes the files of other users in the task, stays, and so do the other capabilities of root. The log of the client names the missing ones when a task starts as root without them. A task of `root` with the PID namespace of the host still reaches much of the node: allow both only to jobs that you trust as the node itself.

* exec, java: The files of the node that a task has by the `chroot_env` of the client are read only, and programs with the setuid or setgid bit give no other rights there. A file of the task itself below such a directory, as a template with the destination `etc/app.conf`, and a mount at a path there that the node does not have fail the task before its start: use a destination outside, as `local/app.conf`, or name another set of paths in `chroot_env`. A `command` of the node that is not executable is not made so.

* rebalancer: The `interval` of the `rebalancer` block must be at least `30s` (default `5m`), and an agent with a shorter one does not start. Before, every time above 0 was taken, and with a very short one the leader looked at the pools without a pause.

* jobs: A job whose ID ends in a request of the HTTP API for a job, such as `db/scale` or `web/versions`, is refused when it is registered, planned, validated or reverted to: a client that sends the `/` of the ID as it is would reach the job before it. The endings are `/evaluate`, `/allocations`, `/evaluations`, `/periodic/force`, `/plan`, `/disruption`, `/summary`, `/dispatch`, `/versions`, `/revert`, `/deployments`, `/deployment`, `/stable`, `/scale`, `/services` and `/submission`. Such a job that is registered already goes on running, and can be read and stopped; register it under another ID to change it.

* autoscaler: A node group always has at least one node, which shows what its machines are. `min` is 1 when it is left out, and a `min` or `max` of 0, of the group or of a window of its `schedule`, is refused. A group that was stored with a 0 stays writable, and the 0 is read as 1. Blocked work buys nodes only in a group that has a ready node. A new group, or one whose nodes are all down, gets its minimum, and the nodes for the work once a node is ready; the event at the group and the reason at the job say so. Work adds no node beside nodes that are down while the operator of the group replaces them one after the other. When something is broken on every node of a group, one more is tried for the work, not all that it would need. Before, a group without a node bought for work on what its spec says, and could be given up for it without a node that shows why.

* autoscaler: The default of `cooldown_on_scale_up` is 2 minutes, or `cooldown` when that is shorter. Before, it was `cooldown` (5 minutes), so a group followed a growing load slowly. A node group waits for its whole `cooldown` as before. A scale down after a scale up always waits for the whole `cooldown`, also when a policy sets a shorter `cooldown_on_scale_up`. Before, such a group could give its instances back after the short time.

* autoscaler: The default of `settle_timeout` is 20 minutes. With 10 minutes a task group was scaled down while the node that it waits for was still to join, which may take `join.deadline` (15 minutes) and 5 minutes more.

* autoscaler: A node group with several nodes too many waits for `unneeded_for` once. The wait goes on while a node is removed and through the cooldown after it, as long as the group has one too many, so the next node goes after the cooldown. Before, each node took the whole wait again.

* deployments: `progress_deadline` does not end while allocations of the task group wait for a node that node scaling has on its way, for one hour at most, and an allocation that is placed later than the others has the whole time from its placement on. Before, a deployment failed because a machine took long. Neither holds once an allocation of the group has failed or become unhealthy in the deployment, and the replacement of a failed allocation gets no new time.

* autoscaler: Work and headroom that got nodes for a node group ask for no others while nodes of the group take longer than `join.slow_after` to join. Before, the group grew by the same number again each few minutes, up to `max`, by nodes that did not come. New work still gets nodes of its own.

* node scaling: `repair.retry_after` of a node group is the time from the replacement of a down node that failed to the next one, when half or more of the nodes are down: from `10m` to `24h`, 1 hour when it is left out.

* node scaling: A node group whose nodes do not join tries again by itself. After `join.max_failures` failures in a row it asks for one node each `join.retry_after`, from `10m` to `24h`, 1 hour when it is left out, and for the rest of its scale when that one joins. Before, it stopped until its template changed or `join.resume_generation` was raised, which both still start it at once. While nothing can join, a group that is short of its scale makes about 20 machines a day with the default. `JoinFailing` names the time of the next try, and has the new reasons `WaitingForJoin` and `RetryDue`.

* autoscaler: A node group whose nodes do not join (`JoinFailing`) is the last choice for blocked work. A group that can take the work gets all of it. When there is none, the scale of the stopped group asks for the nodes that the work needs, where it was not raised before, and its operator tries one at a time. Several stopped groups take turns: the work stays with the one that tries a node until that one has joined or failed, for `join.deadline` and 5 minutes at most, and then goes to the group whose next try comes first, by `status.join` and `join.retry_after`. The replacement of a node that is down is no such try. The headroom does not raise the scale of such a group again and again any more, up to `max`. What the autoscaler asked for and nothing needs any more is taken back.

* autoscaler: A node group whose provider makes no machines keeps the work that it waits with when its pool is full (`max_nodes`) with the nodes that are there. Its missing nodes, which do not count against `max_nodes`, were taken for room that another group gets once they are given up: some of them were taken back, and no group got the work.

* autoscaler: `max_nodes` of a pool counts the nodes of a group in the same way for the checks of the groups as for blocked work. With `max_nodes_counts = "ready"` the checks counted the whole scale of a group of whose nodes fewer than half were ready for two minutes, so the other groups of the pool were not raised into its place.

* autoscaler: `headroom_nodes` of a node group is the number of nodes that stand ready without work beside the work: ready and eligible nodes on which nothing is broken and nothing but system jobs runs. When work takes one, the next is bought, up to `max`; the scale down leaves them, also when it looks for places for the work of other node groups. Before, it was free capacity worth this many nodes, which the free parts of nodes with work could add up to. Broken nodes that stand ready are replaced once, then the group waits until one of its newest nodes is ready. A group with nodes that are lightly used is not lowered below its headroom any more. `headroom_percent` is a share of free capacity as before, and both have to be there when both are set. A group that names a headroom, also in a window only, and has a `scale_down` block gives up nodes that stand ready beyond it, whatever its `utilization_below` says of the rest.

* consul: The default names of the checks that an agent registers for itself in Consul are `Norca Client HTTP Check`, `Norca Server HTTP Check`, `Norca Server Serf Check` and `Norca Server RPC Check`. A monitor that looks for the old names (`Nomad ...`) needs the new ones, or the old ones set with `client_http_check_name`, `server_http_check_name`, `server_serf_check_name` and `server_rpc_check_name` in the `consul` block.

* cli: Messages, logs, events and the comments of `norca job init` name Norca instead of Nomad. A script that looks for a text needs the new one, such as `Norca Service Checks` in `norca alloc status` and `norca alloc checks`. The names of the HTTP headers (`X-Nomad-*`) are the same as before.

* cli: `norca operator api` exits with 1 when the status of the response is 400 or above, and names the status on standard error (`Unexpected response code: 404 Not Found`); with `-verbose` the status line of the response tells it. The body still goes to standard output. Before, it exited with 0 for every status and printed nothing for an error without a body, such as the 404 of a path the API does not have.

* client: A Linux client that runs as root outside dev mode no longer starts when it cannot set up the cgroups in which it runs tasks. It tries for up to 10 seconds, then exits with `client cannot run tasks without its cgroups` and the path, step and cause of the failure. Before, it logged a warning and ran tasks without cpuset management.

* client: The disk a node offers to allocations (`NodeResources.Disk.DiskMB`) is the size of the volume of the alloc dir, and `reserved.disk` is taken from it once. Before, it was the space that was free when the client started, which already lacked the data of the allocations on the node. Nodes with running allocations now offer more disk.

* client: A template whose Consul, Vault or Norca source stays unreachable now fails the task after about five minutes, instead of waiting forever. Without `consul_retry`, `vault_retry` or `nomad_retry` in the `template` block of the client, the template runner tries 12 times, waiting from 250ms up to 1 minute between tries, and then fails the task: the task is not restarted, and the allocation follows the reschedule policy of its group. To keep waiting, set the retry block of the source with unlimited attempts, for example `consul_retry { attempts = 0 }`.

* client: When a client restarts and the network namespace of a group (any network mode but `host`) is gone, the client now releases the network configuration of the lost namespace, creates a new one and restarts the tasks it reattached to, so that they run in it. The task event says `network namespace was recreated`; the restart does not count against the restart policy. A task that cannot be restarted fails, and the allocation is rescheduled. Before, the setup of the new namespace failed with a duplicate address of the alloc and the allocation failed.

* client: A task whose templates all have `change_mode = "noop"` now fails when the template runner stops with an error after the first render, as with other change modes. Before, the task ran on and its templates were no longer updated.

* client: The graceful shutdown of an agent with `drain_on_shutdown` (with `leave_on_interrupt` or `leave_on_terminate`) now lasts as long as the drain: up to the `deadline` and 5 seconds, plus the 5 seconds of the leave. A forced drain waits up to the client's `max_kill_timeout` and 5 seconds; a drain with `deadline = "0"` is waited for without a limit. A second interrupt or terminate signal still ends the wait at once. Give the init system a stop timeout that covers the drain, such as `TimeoutStopSec` in a systemd unit.

* client: A node is eligible again after the restart that follows its own shutdown drain. The client stores a record of the drain before it starts it, and once it is registered again it marks the node eligible, when the last drain of the node is still that drain and no one marked the node ineligible since it started. It keeps a record only when the node was eligible and not draining when the shutdown drain started (it reads the node from the servers first). A node that an operator made ineligible or drained before the shutdown, a drain of an operator after the shutdown drain, an operator's update or cancel of the running shutdown drain, or `norca node eligibility -disable` keeps the node ineligible; the client finds the last among the node events, so it counts until more than ten node events follow it. Before, the node stayed ineligible until an operator marked it eligible. Marking an ineligible node ineligible again now records a node event, so that the client sees the decision.

* csi: The staging and publish paths of a CSI volume on a client have the namespace of the volume in them (`<namespace>/<volume ID>`). Two volumes of the same ID in two namespaces no longer share a path or a usage count on one client. Volumes that were mounted before the upgrade are not found at their new paths: drain the node before the upgrade.

* docker: A task with `ipc_mode`, `pid_mode`, `uts_mode` or `userns_mode` set to `host` is refused unless the docker plugin has `allow_privileged = true`.

* client: The data of a previous allocation (`ephemeral_disk { migrate = true }`) moves to the new allocation through the servers, over the RPC connections the two clients already keep with them, also across datacenters of the region. Clients no longer need to reach the HTTP port of each other, and the client HTTP endpoint `GET /v1/client/allocation/<id>/snapshot` is removed. Only the node of the new allocation can fetch the data: the servers check that the caller is a node with an allocation that replaces and migrates the requested one, and the previous node still checks the migrate token. An interrupted transfer is started again, up to 5 attempts. The previous node must still be up: when the data cannot be moved, the new allocation starts without it and its tasks get a `Previous Data Not Migrated` event with the reason. The client emits `norca.client.allocs.migrate.bytes`, `norca.client.allocs.migrate.duration` and `norca.client.allocs.migrate.failed`. A new allocation whose previous node is gone from the state now reaches its client at once; before, the index of the servers' answer to the client left it out, and the client did not see it until another allocation of the node changed.

* scheduler: A job of the type `system` may not have `colocate` or `separate` rules, required or not, as it may have no `affinity` and no `spread`: it runs on every suitable node. It is refused when it is registered, planned, validated or reverted to. Use a constraint or a node pool to keep it off nodes, or a service job. In a job of the type `sysbatch` these rules are accepted and have no effect, as `affinity` and `spread`: it runs on every suitable node and waits for no neighbour. A warning names the blocks of such a job that have no effect, and where they are, when it is registered, planned or validated. The rules of a service or batch job still hold for the allocations of system and sysbatch jobs.

* scheduler: An enabled rebalancer with unchanged settings starts to drain nodes in larger pools. `min_improvement` (default `0.1`) is now by how much a drain makes the largest free block of CPU or of memory on one node larger, as a share of the drained node, whatever the number of nodes in the pool. Before, it was the drop of the fragmentation of the pool, which kept all but small pools from being drained. Look at the plans with `dry_run = true` before you let it drain, and set `min_improvement` anew when you changed it: the same value means something else. `Improvement` of the plans in the API has the new meaning too, and the events carry it as `ExpectedImprovement`.

* docker: A job mounts neither the directory of the allocation nor the whole directory of a task, its own or another one, with `volumes` or `mount`: such a task is refused. `volumes = ["..:/x"]`, `volumes = [".:/x"]` and a new name next to the directories of the tasks, such as `../shared:/x`, are examples. Name a directory in it instead, such as `local`, `../alloc/shared` or `../<task>/local`. A relative path that leads above the allocation is refused as well; with `volumes.enabled = true` a job still mounts host paths, by their whole name.

* docker: The archive of a task with `load` holds only the image that `image` names, or images without a name. One with another name, or with a second one such as `:latest`, is refused before Docker gets it; write it with `docker save <image>`. The archive is always the image of the task, also when the node has an image of that name; a name with a digest, or an image ID, takes the content that is there already. An archive that Docker before 1.10 has written, without `manifest.json`, is refused.

* docker: Containers are created by the ID of their image. `docker ps` shows the ID instead of the name; the name is in the job.

* docker: `container:<name>` in `network_mode`, `pid_mode`, `ipc_mode`, `uts_mode` and `userns_mode` joins only a container of the same allocation, such as `container:db-${NORCA_ALLOC_ID}`. Another container of the node needs `allow_privileged = true` in the docker plugin. The option is resolved to the ID of the container before the task starts.

* docker: A task gets no `devices` of the host unless the operator allows them: the docker plugin has the new option `allow_devices`, a list of the paths of devices or of directories with devices, such as `allow_devices = ["/dev/ttyUSB0", "/dev/snd"]`. It is empty by default. The path in the job and the device that it leads to must both be in the list or below one of its directories; `/dev` allows every device, which is as much as `allow_privileged = true`, with which all devices are allowed as before. A task with another device fails with the name of the device. Devices of device plugins, such as GPUs, need nothing.

* docker: A `security_opt` that can take a protection of the container away needs `allow_privileged = true` in the docker plugin. Without it a task may have `no-new-privileges`, `apparmor=docker-default` and `seccomp=builtin`, the profile that comes with Docker, and the profiles of `allow_seccomp_profiles`. All others are refused, such as `seccomp=unconfined`, another AppArmor profile, everything with `label`, `systempaths`, and `no-new-privileges=false`.

* docker: On Windows, a task may have a `credentialspec` only when the operator lists it: the docker plugin has the new option `allow_credential_specs`, such as `allow_credential_specs = ["file://web.json", "registry://web"]`. It is empty by default. A credential spec gives the container a domain account, and Active Directory decides by the client which accounts it gives, not by the task. An entry is a file below the `CredentialSpecs` directory of Docker or a value in the registry, without patterns. Everything else, also `raw://`, needs `allow_privileged = true`.

* docker: A task gets a seccomp profile of its own only when the operator allows it: the docker plugin has the new option `allow_seccomp_profiles`, a list of the absolute paths of profiles on the host, such as `allow_seccomp_profiles = ["/etc/norca/seccomp/web.json"]`. It is empty by default. A task names the same path, `seccomp=/etc/norca/seccomp/web.json`. The file and the directories above it belong to root, only root can write to them, and none of them is a link; otherwise the task fails. Every other profile needs `allow_privileged = true`: one in the job itself, as `seccomp={...}`, one from the directory of the task or the shared one, as `seccomp=local/profile.json`, and one elsewhere on the host, which needs `volumes.enabled = true` too. A relative path starts at the directory of the task; it was relative to where the client runs.

* docker: A task with `runtime = "nvidia"`, or the name that `nvidia_runtime` of the docker plugin has, needs a GPU from the scheduler: a `device` block in its `resources`. Without one it fails to start, unless the docker plugin has `allow_privileged = true`. A task with a GPU gets the runtime as before, also when it does not name it.

* docker: The driver itself sets `NVIDIA_VISIBLE_DEVICES` in each container: to the GPUs that the scheduler gave the task, or to `void`, which is no GPU. A value from `env`, a `template` or the image has no effect. A job that got GPUs only because the NVIDIA runtime is the default one of Docker needs a `device` block in its `resources` now. The driver also refuses a mount of the job below `/var/run/nvidia-container-devices`.

* docker: With `allow_privileged = true` in the docker plugin a task may have the NVIDIA runtime without a GPU from the scheduler, for an exporter of the metrics of all GPUs. It names the runtime, `runtime = "nvidia"`, and sets `NVIDIA_VISIBLE_DEVICES` itself, in its `env` or its image. The driver leaves the variable as it is for such a task only. The job does not need `privileged = true`.

* docker: `memory_hard_limit` is not above the memory that the scheduler gave the task: its `memory_max`, or its `memory` when there is no `memory_max` or the cluster has no memory oversubscription (`memory_oversubscription_enabled`). A task with a higher one fails to start, with an error that names both values. Before, a task could take memory that was promised to others. Set `memory_max` in the `resources` of the task to the hard limit.

* api: `Variables().Create` of the Go client only writes a variable that is not there yet. When it is, the error is an `ErrCASConflict`, as from `CheckedCreate`. Before, it replaced the variable. Use `Update` to write a variable whether it is there or not

* jobs: A negative `attempts` in the `reschedule` block is refused, as it is in the `restart` block. Before, it turned rescheduling off without a word. Use `attempts = 0` with `unlimited = false`

SECURITY:

* server: The log line of a failed RPC request names the address of the other side (`remote_addr`). Before, it had the whole connection in it (`connection`), read while the connection worked.
* server: After a restore of the state, each server and each client goes by what the restored state says, whatever they kept in memory before: the ACL policies of a token, the admission policies, the schemas of `crd-schema` Variables, and the schema, the rules, the migration and the limits of an object kind. The connections to the system bus are checked again at once.

* rigger: More is kept out of the errors about an OCI registry. An error names the registry and the kind of what went wrong. It repeats neither a part of an answer nor an address that the registry leads to, and says only that the fault is at such an address. The error of a proxy says that it is the proxy, without the address of it.

* client: A session of `norca alloc exec` or `norca vm console` ends within a minute after its ACL token was deleted or has lost a right that the start of the session needs: the capabilities, or the ACL policies that are bound to the job. When the servers need more than 12 seconds for each check, it ends later, as soon as they have refused the token twice. It ends 2 seconds after the expiry of the token. The command shows the reason and has the exit code 1, the web UI shows the reason too, and the audit record for the end of a console has it. The client that runs the allocation asks the leader every 15 to 30 seconds, and once more before it ends a session because of a refusal, whatever `token_ttl`, `policy_ttl` and `role_ttl` say. While no server answers, a session goes on until its token expires. Only the session ends for sure: a process that the user has started in the background can go on, and with the `docker` driver the command itself. To end them, restart the task with `norca alloc restart`. The log of the client has the `exec_id` of a session that ended with an error. Before, the token counted only at the start of a session.

* core: The log of an agent, and the output of the commands of `norca` and `rigger`, say that a server sent something without a request, but no longer what it sent.

* backup: The temporary file in which `norca operator backup restore-bootstrap` has the decrypted state of the backup is gone when the command ends, in whatever way: by Ctrl-C, a closed terminal, a closed output or a kill. Before, each of these left it in the directory for temporary files. On Linux and macOS the file has no name any more. On Windows its name is there while the command runs, but nobody else can open it, and only a crash or a power loss of the computer can leave it. After an interrupted run of an older version, look for `norca-restore-*.snap` in the directory for temporary files and remove it.

* core: The evaluations that go on with a long rekey of the variables stay in the memory of the leader, as the other evaluations of the servers' own work do, and are not stored.

* client: A file of an allocation with the content type `text/xml` is sent as `text/plain`, as the other types that a browser could run.

* csi: The secrets and the mount flags of a volume stay out of a text that is made of the volume or of a request with it, such as a line of a log.

* acl: More is kept out of what is shown and stored of an auth method with a client secret: the list of the auth methods, which everybody may read, has no `Hash` any more, and neither have the events. The `ModifyIndex` tells of a change.

* namespaces: A namespace that still has secrets, secret engines or external services is not deleted. They stayed on the servers when it was deleted. The service intentions and the network policies of a namespace are now deleted with it. The error says how many of each kind are left, in one message for everything that keeps the namespace, and has the status 409.

* namespaces: `norca namespace delete -purge-secrets`, the parameter `purge_secrets` of `DELETE /v1/namespace/<name>` and `DeleteOpts` of the `api` package delete the secrets of a namespace, with all of their versions, and its secret engines, with their roles and configuration, together with it in one step. The command asks before, unless `-yes` is given. It needs a management token, as each deletion of a namespace. The revocations of the leases are sent to the backends of the engines first. A secret engine with a lease that is not revoked keeps its namespace.

* tenants: The deletion of a tenant waits also for the secrets, the secret engines and the external services of its namespace, and the condition `NamespaceNotEmpty` names them. A tenant never deletes secrets. It no longer waits for the ended operations of Rigger, which go with the namespace.

* releases: An apply, a rollback or an uninstall of a release that would delete the secrets of a namespace with it changes nothing and fails with the status 409, which names the namespaces and says how many secrets and secret engines each has. `--purge-secrets` of `norca rigger stack apply`, `stack destroy`, `install` and `release uninstall` (`PurgeSecrets` in the bodies of the release and Rigger APIs, `purge_secrets` of `DELETE /v1/release/<name>`) deletes them with the namespace, and the release or the operation keeps that it was asked for. A rollback and the restore of a failed atomic apply never delete secrets. A plan shows for each namespace that goes how many secrets go with it, also for a release that a prune uninstalls, whose resources a plan of a stack now lists. `DELETE /v1/release/<name>?dry_run=true` answers what an uninstall would delete.

* clients: The servers check what a node reports about its allocations. It can report an allocation as pending, running, complete or failed, and one that is complete or failed does not run again. A report that does not fit is left out, and the others of the same request are stored. Of the health in a deployment only the health and its time are taken over, and a time in the future is replaced by the time of the servers: it could move the progress deadline of a deployment as far as the clock of the node was wrong.

* acl: A one-time token can be exchanged once, also when two requests for it come at the same time. Both got the ACL token before.

* server: A request with an empty entry in a list, or without a part that it needs, is refused before it is written to the Raft log, and the error names the entry. The same holds for an evaluation whose status does not exist. An entry of this kind that is in the log already is answered with an error when it is applied. Before, some requests that only a caller of the RPC port can make were not checked, and one of them could end the servers of the region.

* network policies: After a restart of a node that cannot reach the servers, its allocations start with the network policies that the client knew last. The client keeps them in its state. Before, an allocation that starts without the servers, such as one of a system job, ran without any rules until the servers answered. If the client does not know the policies of an allocation, the allocation waits for the servers.

* network policies: The rules of an allocation follow its policies in three cases in which they did not. A new allocation waits for its policies before its tasks start, and fails after 5 minutes without them; it could start without rules while the servers did not answer or the server asked was behind. The rules of a policy that was deleted while the client was down are removed when it starts. Rules that could not be written are tried again until they are, each minute at the latest; before, the client waited for the next change of the policies.

* dns: Lookups of names that no service has are limited in the DNS server of the client: 4096 different names at a time, and 1024 of one client address. Such a name keeps no query open at the servers any more. It is asked for again when it is looked up, after 1 second at first and after 30 seconds at most, so a service that is registered for the first time is found within that time. Over the limit, new names are answered with `SERVFAIL` until the others were not asked for during 5 seconds; services that are in use are answered as before.

* network policies: The ingress rules of an allocation hold for the connections that its node forwards to it as well, such as those to its host ports. Before, some connections from other allocations of the same node were taken for traffic of the node itself, which is always allowed. An allocation that needs such a connection is allowed with a peer that selects it, as for a connection to the address of the allocation. The rules for forwarded connections are in the table `inet norca_client` of the network namespace of the node. Allocations that are running get them when their client is restarted with this version.

* network policies: The policies of an allocation hold at each moment while the client replaces their rules, for containers and for virtual machines, in the network namespace of the allocation and in the one of its node. Before, there was a short time during a replacement in which they did not hold for all traffic. A table of rules that another version of the client wrote is replaced in the same way. A connection that was open before the update stays open until it ends, or until its allocation is restarted.

* backup: The new optional block `signing` in the `backup` block of the server configuration signs every backup with a private key (`key_file`). With `trusted_keys` a backup that has no record in the region is only read when one of these keys signed it and nothing was changed; `norca operator backup restore-bootstrap` has the option `-trusted-keys` for it. Without them, a restore from such a backup says that its origin was not checked. The status of the backups warns when a server has no signing key while others have one.

* backup: The approval of a full restore is for the backup that was requested. The request keeps the checksum of the manifest of the backup (`ManifestChecksum`), without its labels and pin, and the approval reads the manifest again: when the backup in the store is another one, the approval is refused with the status 409 and nothing is changed. Reject the request and make a new one. A request is refused too when the manifest in the store is missing or is not the one of the record of the backup.

* backup: Before a backup is browsed or restored, the region, the Norca version, the Raft index and the time in its manifest are compared with those in its state, and a difference is refused. So is a manifest that does not name a region or a version: the checks of both were left out then.

* autoscaler: The headers and the basic authentication of a Prometheus source go only to the scheme, host and port of its `address`. Before, a redirect of that server sent them to every host that it named. Where Prometheus is reached through a redirect to another host, port or scheme, set the `address` to where it leads.

* api, acl, client: The `filter` of a request and the selector of an ACL binding rule have limits: 100,000 bytes, 100 levels of nested parentheses, and a limit for the work of reading it, which a filter with two thousand IDs joined by `or` stays below. Nested parentheses do not multiply that work any more. The `filter` of the Consul-compatible API of a client has them too, and those for regular expressions. More is refused with the status 400; an ACL binding rule that is stored already with such a selector matches no login.

* jobs, api, acl, admission: A regular expression that takes long to read is refused before it is read, also when its size is small: one longer than 50,000 bytes, or with more than about 300 character classes such as `\p{L}`; when it ignores case (`(?i)`), half of that, or with more than a few ranges that go over a large part of Unicode. Ranges such as `[a-z]` make no difference. This holds for jobs, for the `filter` of a request, for the selectors of ACL binding rules, for `matches()` in policies and for the patterns of schemas. All expressions of a job or a filter together may take ten times as much, and a schema counts what its patterns take.

* jobs, api, acl: The regular expressions that the servers compile have a limit: those of the constraints and affinities of a job, also of its devices, of `matches` in the `filter` of a request, and in the selector of an ACL binding rule. The size of one may be 10,000, about its letters with all repeats written out, and that of all of a job, a filter or a selector together 100,000. A large one could take much time and memory of a server. What is larger is refused with an error that names the size and the limit; a list of 100 host names of 15 letters has a size below 2,000. A constraint whose expression comes from the node (`${meta...}`, `${attr...}`) matches no node when that is too large, and a binding rule that is stored with such a selector matches no login.

* admission policies: `request.secrets` has one entry for each file format of a `secret` block, and `file_format` of the entry is that format. Before, it had one entry with the format of the first file, so a rule such as `request.secrets.all(s, s.file_format != "env")` did not see a second file, and the order of the `file` blocks decided. The entries of the `fallback` of a dynamic secret now have the format and the environment variables too, because it is delivered the same way. A policy with such a rule can now refuse a job that it accepted before.

* admission policies: An event of a refused variable, and the answer to its writer, no longer have the text of the error when a rule fails to evaluate: it could quote a value of the variable, also of the stored one. They say which rule failed and what kind of error it was, for example `no such key`. The submitter of a job still gets the whole error; the event of a refused job has the short form.

* admission webhooks: The copy operations in the patch of a mutating or defaulting webhook may copy at most 16 MiB together, the size limit of an answer. A short patch that copied a value into itself several times could use all memory of the leader.

* admission policies: The limits of a CEL rule also hold for one single call, in admission policies and in the rules and migrations of object kinds. Functions such as `distinct`, `sort`, `replace`, `join`, `format`, `matches`, `lists.range` and `sets.contains`, and comparisons of whole lists and maps, could take any time and memory for large lists or strings, although a rule has a limit for its cost and 2 seconds. A call that is too much is now refused before it is made, with an error that names the function. No function was taken away, and rules on jobs of ordinary size work as before. `merge` and `omit` of migrations are fast for large maps, and the result of a migration may not be larger than an object.

* object kinds, releases, variables: The work of checking something against a JSON Schema has a limit: for a schema of an object kind when it is written, and for each object, release and `crd/` variable that is checked. Before, a small schema that refers to itself often could keep the leader busy without an end, or take all its memory. A schema that needs too much work is refused with `the schema is too complex`, and one nested deeper than 128 levels is refused too; ordinary schemas are far from both. An object kind that is stored with such a schema can still be read and replaced, and its objects can be read and deleted. Texts of errors that quote a schema or a document are cut.

* exec, java: A task no longer sees the configuration of the agent, whatever `chroot_env` and the modes of the files are: the directories given with `-config`, and those of the files given with it, are empty for it. A directory that other programs use too, as `/etc` itself or `/etc/default`, is not hidden. The agent warns at its start when a file of its configuration in such a directory has a secret, as a token of Consul or Vault or the `encrypt` key, whatever the mode of the file is: a task that runs as `root` can read it. Move such a file to a directory of its own, as `/etc/norca.d`.

* qemu: The driver sends the shutdown only to a monitor that is a socket in the directory of the task, and no longer follows a link there.

* exec, exec2, java, raw_exec, qemu: The log and the error of a failed start no longer have the arguments of a task, which may have secrets in them, but only their number.

* docker: The log of the client no longer has the arguments of a task and the values of its `labels`, which may have secrets in them, but only the number of the arguments and the names of the labels.

* raw_exec, qemu: The cgroup of a task comes from the client, and no longer from environment variables of the task, which a job could change.

* qemu: `image_paths` and `args_allowlist` can no longer be passed by other values of a job. The `accelerator` is one that QEMU knows, a comma in a value does not begin another option, a relative `image_path` is checked where QEMU looks for it (the task directory), and it is always a file and never a protocol. With `args_allowlist` set, `args` cannot name a disk without an option. With one of the two set, QEMU gets no environment variables of the job, only those that the client sets (`NORCA_...`), and the log of the client names the others.

* client: The files that the client makes for a task without a `user` of the `exec2` driver belong to the dynamic user of the task from its first start on. Before, the workload identity token (`identity { file = true }`) was readable by all users of the node after the first start, and the socket of the task API was open to all of them.

* exec2: A task that the operator lets run as root has no Linux capabilities, and can open only the devices that each container has, as `/dev/null`.

* raw_exec, qemu: A task with a `user` has the groups of that user only. Before, it was in the group of root too. A task that could read or write something only by this group cannot do so any more.

* client: Where `root` is refused as the user of a task (`user.checked_drivers`, `user.denylist`), a job cannot name its group either, as in `user = "nobody:root"` or `"nobody:0"`, nor another group that has the ID 0 on the node. A `user` without a name before the colon, as `":www"`, counts as `root`, which it is for the drivers. `exec` and `java` also refuse a user or a group that has the group of root only by a passwd or group file which the task brings. The groups that a user has on the node by itself stay as they are.

* client: A user of `user.denylist` is refused however a job writes it: by the name, the ID, or with a group, and each user with the ID 0 counts as `root`. Before, the text was compared, so another way to write it passed. The drivers `exec` and `java` also refuse a name that has the ID of root in a passwd file which the task brings.

* exec, java: A task with a user other than `root` has no Linux capabilities that its job did not ask for. Before, it had the whole default set of `allow_caps`. `cap_drop` has no effect for such a task any more, as there is nothing to drop.

* exec, java: What a task sees of its node are read-only mounts in its own mount namespace. Before, they were hard links to the files of the node, or copies, in the directory of the task. With the default `chroot_env` a task starts faster, and takes no disk space for them.

* exec2: The programs that build the sandbox of a task are found in the `PATH` of the agent and run with a fixed environment, and the directories that are unveiled for each task come from its configuration on the client. The environment of the task is used for its command only, once the sandbox is on. Before, variables in the `env` of a job had a part in both. A task with `logs { disabled = true }` starts, and an empty variable is set instead of missing.

* api: The Go client and the CLI do not follow a redirect to another host, or from `https` to `http`, with a request that has a token or another secret in its headers. The error names the target, which is the address to use then.

* acl: A policy with a key that its block does not have, with a value given twice in one block, or with a block without its label is refused when it is written, with the name of the key and the block. A block in JSON that has nothing but blocks inside is refused too, because it can't be read as it is written: add `"capabilities": []` to it, or write the policy in HCL. Before, a misspelled key was passed over, and the policy granted something other than what it says. Policies that are stored already keep working; a policy of this kind is refused when it is written again, also when it is restored from a backup.

* agent: The host data of an agent (`GET /v1/agent/host`, and the `agent-host.json` of `norca operator debug`) has the names of all environment variables, and the values of a few that are harmless and useful only: `GODEBUG`, `GOGC`, `GOMAXPROCS`, `GOMEMLIMIT`, `HOME`, `LANG`, `PATH`, `TZ`, `SSL_CERT_DIR` and `SSL_CERT_FILE`. The others are `<redacted>`. Before, only variables with some known names were redacted, so a secret in another one was shown.

* logs: The user and the password of the URLs of the configuration are removed from error texts also when the password has an `@` that is not escaped. When a configured URL can't be parsed, the whole text is replaced by a short one.

* jobs: The `address` of a service can't be a link-local address, and a loopback address only in a group with the network of the host. A literal address is refused when the job is registered or planned. For host names and interpolated values the client looks at the address that it connects to, and the check fails with the reason.

* jobs: Admission policies see every secret that an embedded template of a job reads, however the call is written: with the path in backquotes or parentheses, or from a pipeline. A call whose path is not a constant text, or a template that does not parse, has the new field `computed` set in `request.secrets`, with an empty `path`, `provider` and `effective_provider`, so a rule that asks for a path or a provider refuses the job. Before, only a path in double quotes right behind the function was seen.

* acl: A client refuses an ACL token as soon as a server refuses it. Before, it could go on with what it had in its cache. While no server answers, a known token keeps the rights that it had at the last answer, without those of policies and roles that were deleted before.

* bus: A connection to the system bus whose token is malformed is refused. Before, it could end the server. A panic in the authentication of a connection, of a client, a reader of the change streams or a leaf node, refuses that connection now, and the server logs it with its stack.

* event stream, bus: The events of an ACL auth method no longer have the client secret of the identity provider: `OIDCClientSecret` is empty in them. The events are stored on the servers when the bus exports them.

* bus: The events of the link CA of a region (`MTLSLinkCA`) are for tokens with the right `operator:read` on the bus too, as in the event stream. They have no key in them.

* event stream: A subscription to all namespaces (`namespace=*`) gets the events of the namespaces that its token may read, and a `deny` rule of a namespace holds. The right is checked for each event of every topic. Before, it was checked for the subscription only.

* api: The prefix search and the list of the CSI volumes show for all namespaces (`namespace=*`) only what lies in the namespaces that the token may read, and so does the fuzzy search for evaluations, deployments and volumes. Before, the answer could name objects of other namespaces.

* event stream: An open event stream follows the rights of its token. It ends when the token loses the right to its topics, whether by a change of a policy, of a role or of the token itself, and no event after the change is sent with the rights from before. Before, a change could be missed. A stream also ends at the moment its token expires, not with the next event.

* bus: Without ACLs, a client of the system bus needs a certificate of the CA when the agents use TLS for RPC (`tls { rpc = true }`), as a client of the RPC port does. The clients of Norca have one. Before, the certificate was only asked for. With ACLs nothing changes: a reader logs in with its token.

* bus: The system bus takes at most `limits.rpc_max_conns_per_client` connections of clients from one address, 100 by default, as the RPC port does. Connections of the server to its own bus no longer count against `bus.max_connections`, whose default is 20000 now. Before, the connections of clients could keep out the server itself.

* csi: The capability `csi-write-volume` is needed in the namespace of each volume that is registered or created. Before, it was checked for the namespace of the request only, and a volume could name another one.

* csi: A client node claims a volume only for an allocation of its own whose job asks for that volume in those modes, and releases only its own claims. It cannot read a volume with its node secret ID otherwise. Before, the servers took such requests for every allocation and volume, and the answer to a claim has the secrets of the volume.

* csi: Only the fields that a user sets are taken from a volume that is registered or created, and one with empty entries is refused. Before, its claims and allocations were stored too, and some of them could end the leader.

* jobs: The capability of the caller is checked before anything is done with the job when a job is registered, planned or validated (`submit-job`, for the validation `read-job`). A caller without it gets status 403 at once. Before, the servers mutated and validated the job first and answered with its errors, so anybody who reached the API could have them do that work.

* jobs: The validation of `reschedule` takes the same time for every number of `attempts`. Before, a very large number kept a server busy or took all its memory.

* jobs: A negative `attempts` or `delay` of a `restart` block is refused, for a group and for a task. Before, such a delay ended the client that ran the task when the task failed. A client that has a stored job with one restarts the task without a delay.

* server: What a client node sends is checked before it is stored, also when it holds a valid certificate. A node with empty entries in its resources, a host network without an address or a network that is not a single address is refused, and so are empty node events and allocation updates with empty entries. Before, such data could end the leader or keep the schedulers from placing work.

* server: With ACLs enabled a client node writes only events of its own (`Node.EmitEvents`), and nobody else writes any.

* server: A job with an empty entry in one of its lists is refused with the place of the entry when it comes over RPC. A panic while an RPC request is handled ends that request with an error, and the server logs it with its stack. Before, it ended the server.

* bus: When a reload of the TLS configuration distrusts a CA, the connections of the system bus that were being made at that moment are closed too, and so are the routes to servers whose address came from another server. Before, such a connection with a certificate of the distrusted CA could stay open.

* api: The JSON of an allocation, in the answers of the HTTP API and in the event stream, has only the fields that are meant for it, in the release builds too.

* jobs: The agent parses a job file (`/v1/jobs/parse`) and a file of external services (`/v1/service/external/parse`) in a process of its own, with at most 512 MiB of memory and 10 seconds, and four at a time. Before, a small file could end the agent or take all its memory, and the right to read a namespace was enough to send one. A file that needs more is refused with status 400, a request of more than 8 MiB with status 413, and with status 429 one that waits too long for its turn. The limits are `parse_max_memory`, `parse_max_time`, `parse_max_concurrent` and `parse_max_request_size` in the `limits` block of the agent. On systems other than Linux a process may take more memory for a moment.

* acl: A policy whose blocks and lists are nested deeper than 100 levels is refused. Before, a very deep one ended the server that read it, also in the plan of a release by a user who may not write policies.

* acl: A JWT auth method without `BoundAudiences` refuses a login token that names an audience, with an error that tells what to set. Such a token was made for a certain application. Before, the method took the tokens of every application of the same provider. A token without an audience is accepted as before.

* acl: Numbers in the claims of a login keep all their digits in `value` and `list`, for the selectors and the bind names of the binding rules. Before, numbers above 2^53 were rounded, so two users with long numeric IDs could get the rights of each other. A fraction stays as it is, such as `0.9`; before, it lost its digits after the point.

* jobs: The numbers of a job have largest values, so their sums stay in range: `cpu` 67108864 MHz, `cores` 65535, `memory` and `memory_max` 268435456 MB, the `size` of `ephemeral_disk` 1073741824 MB, the `count` of a `device` 65536, `mbits` of a `network` 67108864, `max_files` and `max_file_size` of a `logs` block 1073741824, and 100000 for the `count` of a group, `min` and `max` of its `scaling` block, its `canary` count and the count of `norca job scale`. A job with a larger value, a negative `mbits`, or a negative `cpu` beside `cores` is refused, also when a server fills the value in, and so is a quota whose `task_defaults` are larger. A `scaling` block that wrote a larger `max` to mean no limit needs a lower one. Allocations, jobs and nodes that are already in the state with other values are counted within the limits, and a node that does not report the MHz of its cores takes no task with `cores`. Before, a job could ask for so much that the sum wrapped to a small or negative number: it passed the quota of its namespace, lowered the usage the quota showed, and was placed on any node. A usage that went wrong this way is counted again when a server restores a snapshot.

* client: The checks that the client runs for a service ask that service only. A `path` of an HTTP check that names a host is refused when the job is registered, and fails the check when an interpolation makes it one. A redirect is followed within the service, also from `http` to `https`; one to another host or port is the answer to the check itself, which counts as healthy like any status below 400.

* client: The client that receives the data of a previous allocation (`ephemeral_disk { migrate = true }`) writes it only into the data dir and the task local dirs of the new allocation: an entry with another name, an absolute name, or one that leaves the alloc dir fails the migration, writes go through an `os.Root` so a symlink of the snapshot cannot lead them out, setuid, setgid and sticky bits are dropped, and the error message of the previous node is read up to 64 KiB. Before, a node that sent a crafted snapshot could write files as root anywhere on the receiving node. A data or local dir that is a symlink is no longer moved into a new allocation either.

* scaling: `GET /v1/scaling/policy/:policy_id` answers with a policy only when the token has the rights in the namespace of the policy (`read-scaling-policy`, or `list-jobs` and `read-job`), and with 404 otherwise. Before, the rights were checked in the namespace of the request only, so a token with the rights in any namespace could read a policy of another one, with its queries and bounds, when it knew the ID. `norca scaling policy info` with `-namespace '*'` now shows the last evaluation of the policy too.

* client: The tokens, certificates, sockets, log files and log pipes of a task, and the directories that the client makes for it, are read and written only where they belong: a link that a task puts in place of one leads neither to the host nor to another task any more. A log file or pipe that is something else is made again, with an error in the log of the client. The same holds for the files of a `template` block: its source, its destination, and what the function `file` reads. A mount or an image of a docker or qemu task that a link leads out of the directories of the task is refused. A task without isolation that runs as root (`raw_exec`) can do what root can, as before.

* jobs: A task can't have the name of a directory that the client uses itself (`alloc`, `.containers`, `.templates`), nor a name of dots only. The servers refuse such a job, and the client such a task.

* client: Following a file or the logs of an allocation (`norca alloc fs -f`, `norca alloc logs -f`) ends when the file can no longer be reached. Before, some errors of the file system at that moment ended the client.

* csi: Every CSI volume has directories of its own below those of its namespace on a client, and every plugin below those of its type, whatever the ID is. A volume or a plugin whose ID has an empty, `.` or `..` element between its slashes, such as `a//b`, is refused when it is registered or created, and when the job of the plugin is registered. Other IDs with a `/` are allowed as before.

* client: Reading the logs of an allocation (`norca alloc logs`) takes no more than its share of the client when a file with the name of a log can not be read. Such a file is left out and the follow goes on with the next one; without `-f` the command ends. Before, the client listed the directory without a pause, or sent a log again.

* docker: The directories of an allocation that the driver mounts into each container (`alloc`, `local`, `secrets`) and the `/etc/hosts` that it makes for a group network are mounted only when they are what the client made: a link in the place of one fails the start of the task.

* docker: What a job mounts from the directory of its allocation is what was checked, also when another task of the group changes the directory while the container starts. A client on Linux that runs as root gives Docker a mount of its own for each such source, in the directory of the allocation, and takes it back once the container runs. `docker inspect` shows this path (`.docker-mounts-<task>`) as the source, and `docker cp` does not work with a container that has one: use `norca alloc fs` or `docker exec`.

* docker: An image that a task loads from an archive (`load`) is the image of that task only. Docker gets the archive without its names, so it gives no name to an image and takes none from another, and a task without `load` pulls its image. The archive is a regular file in the directory of the task or the shared one.

* docker: The client reads a seccomp profile only from a regular file of at most 1 MiB, and the error for one that is not valid JSON has nothing of the file in it.

FEATURES:

* vm: The new task driver `vm` runs a virtual machine (VM) as the task of a job, with KVM and the QEMU and libvirt of a Linux node. The driver is built in and off by default: `plugin "vm" { config { enabled = true, pool "local" { path = "/var/lib/norca-vms" } } }`, with each block on lines of its own, turns it on. The images come from the new object kind `VMStore`, which an administrator writes: each image has an `https` address and a checksum, for all namespaces or for some, and a list `blocked` names images that no VM may start from. The servers write the checksum into the job, so a job version always starts the same image, and a node loads it once into its cache. The root disk is new at each start and goes away with the allocation. The task takes `image`, `root_size`, `vcpus`, `firmware`, `agent`, `user_data` and others; the environment and the files of the task are on a second disk that cloud-init reads. `resources.memory` includes what QEMU needs itself, so the guest sees less. The VM needs the network mode `bridge` or `cni/<name>` of its group and takes over the address of the allocation, so ports, checks and network policies hold for it as for a container. With `agent = true` an allocation is healthy only when the guest agent answers. A VM goes on while the agent or libvirt restarts, and one that ends in that time gets its reason later; an end without a known reason counts as a failure. `norca vm console <allocation>` opens the serial console, with the new capability `vm-console` of a namespace, which no shorthand contains. A node whose agent has no such block gets no new attribute. On a node with cgroups v2 and systemd, VMs and other tasks share the CPU by what their jobs reserve.

* backup: `norca operator backup restore-bootstrap -copy-to <dir>` copies a whole backup from its store into a directory and checks it, without a cluster: the checksums of all objects, the signature with `-trusted-keys`, the region, the Norca version and the age identity. It contacts no server and restores nothing. The copy is encrypted as the backup is, only the user can read it, and the restore takes it with `-from file:///...`. The directory must be new or empty. One that exists must belong to the user and be closed to the writes of others, which Windows does not check. Its group may write to it if that is the primary group of the user and has the name of the user, as many systems make one for each user. On Linux a directory that others may write to by an access control list (ACL) is refused. After an error or an interrupt the directory is as it was before. Files that others put there meanwhile are neither replaced nor removed, and when the path leads to another directory by then, as after a mount, nothing is changed there and the copy fails. If a file of the run can't be removed, the message names what to delete before the next run. The output, with `-json` in JSON format, names the jobs that keep data in `ephemeral_disk` with `sticky` or `migrate`, as no backup has this data, and it ends with a line that has the ID of the backup alone. A backup without a keyring gets a warning, as its Variables can't be decrypted after a restore, and `HasKeyring` in the JSON is false. Without `-trusted-keys`, a store that refuses to give the signature gets a warning too, and the copy has no signature then. `-region` is required and names the region that the backup must be of.

* client: Tasks of the `exec2` driver without a `user` can read the data that their allocation takes over (`ephemeral_disk` with `sticky` or `migrate`). The dynamic user of a task goes to the next allocation together with the data: after an update, a rollback, a reschedule and a drain that stays on the node, the task has the same ID as before. On another node the task has another ID, and its files get that one. The users of tasks that a version of the job no longer has go along too, so after a rollback such a task can use its files in the shared `alloc/data` again. Before, each allocation got new users, as in the original version, and a file that only its owner may read was lost for the next version of the task. An allocation now has the users of all its tasks before the first one starts, and keeps them until its directory is removed, so `dynamic_user_min` and `dynamic_user_max` must leave room for the ended allocations that are not yet collected. When no ID is free, the allocation fails and says so. Running jobs need no change: a task without files of its own sees no difference, and a task with a `user` keeps that one. A second allocation that replaces the same one gets neither the data nor the users, with an event that says so. `norca operator client-state` shows the users of each allocation.

* clocks: The leader warns when the clock of a client or of a server differs from its own by more than one second. For a client it writes a node event when that begins and when it is over, which `norca node status`, the UI and the event stream show, and the client logs both too. The new command `norca operator autopilot health` shows the health of the servers and whose clock differs (`ClockAhead` and `ClockDiffers` in `/v1/operator/autopilot/health`). When most clients differ in the same direction, the leader says once that its own clock seems to be off, and writes no event for each of them. The metrics are `norca.server.clock.nodes_differing`, `norca.server.clock.node_difference_max_seconds`, `norca.server.clock.servers_differing` and `norca.server.clock.server_difference_max_seconds`, and `norca.cluster.clock_*` in the metrics store. Norca corrects no clock and refuses nothing: keep the clocks of all servers and clients synchronized.

* ui: the page of a batch job shows for each task group how much of its work is done, and the button "Run again" does all of its work again. The page of an allocation says why its work runs again, and a placement failure says when the room is held by allocations that may not be preempted. "Run again" keeps the counts that `job scale` has set. It is not there for a job that a periodic job launched or that was dispatched.

* job: finished work of a batch job stays done in a new version that updates the allocations of its group in place. `norca job run -rerun` makes a new version that does all work again, and `norca job plan` shows how many instances stay done and how many run again. The servers remember it as long as the job is there, also when it is stopped: `norca job stop` and then `norca job run` go on with the rest. It ends when the job is purged or garbage collected.

* jobs: `norca job status` says for each group of a batch job how much of its work is done, "2 of 3", and how much was interrupted, or failed, and does not run again. The API has it as `Work` in the summary of a job. An allocation that does the work of its place once more says why in its description, for example "runs again, allocation 8d3c1a2b was preempted".

* jobs: `preemptible = false` in a `group` says that a job of a higher priority may not preempt its allocations, whatever the other job needs: CPU, memory, disk, cores, ports or devices. It is for jobs of every type. A placement that finds no room for it says on how many nodes the room is held by such allocations. An admission rule can read `Preemptible` of each group and so say who may set it. The default is `true`, and a change of it restarts nothing.

* jobs: `interrupted = "fail"` in the `reschedule` block of a batch job says that work that was started and then stopped, preempted or lost before its end is not done again. Work that failed and has no attempt left does not start again in a new version of the job either, and a new version that leaves the tasks alone does not stop what runs. The place stays held until the tasks change, or one asks for the work: `norca job eval -force-reschedule` runs what was interrupted or failed again, and `norca job run -rerun` runs everything. `norca job plan` and `norca job status` count such work, and the description of the allocation has the reason. An allocation that its client surely never started is placed again. The default `"rerun"` is what every batch job does without the setting. In a sysbatch job it has no effect, which the registration says as a warning.

* jobs: `kill_exit_done = true` in a `task` of a batch or sysbatch job says that exit code 0 after the kill signal means that the work is done. An allocation that a drain, a preemption or a lost node stops while it finishes its work is then not run again. A task that was killed by force, that ran out of memory, whose exit code its driver could not learn, or that never started has not done its work. Without the setting nothing changes: a stopped task runs again whatever its exit code is.

* autoscaler: A node that no provider made can stand by for node groups: it names them in its meta, `norca.scale_standby = "workers, batch"`, in the `meta` of the client or with `norca node meta apply`, which needs `node:write`. While it is ready and eligible, in the node pool and datacenter of a group, it counts for the `min` of the group and first for its headroom, so the group buys no node for them. It counts in full for each group that it names; once work takes it, each group buys what its own settings ask for. It is not a node of the group: it does not count for `max`, and it is never drained, replaced or removed. Blocked work buys one node when only such nodes stand by, in one group, and the rest once that is ready, as the machines of the provider can be others. This is so too for work that such a node refuses by a check, as one for a device, a driver, an attribute or a host volume: when the node of the group refuses it as well, no other one is added for it. When that node is broken or does not join, the group gets no other one for any work for 24 hours, or until its template changes; an entry of `status.noPlaceFor` with `all` keeps that. Work that no new node helps adds none: it names a node, waits for a CSI volume or for its quota, or has a required `colocate` rule. When the node goes, the group buys its minimum; when it is back, that node goes again by the `scale_down` block, at the earliest after an hour in which the node was there without a break. An event names the groups that do not exist, or whose node pool or datacenter is another one. For this `replicas` of a node group may be below `min`: the autoscaler raises it to what `min` asks for beside these nodes.

* autoscaler: A window of the `schedule` of a node group can set `headroom_nodes` and `headroom_percent`, so that more or fewer nodes stand ready at given times. While the window is active its value takes the place of the one of the group, also a smaller one; of overlapping windows the largest holds.

* client: The data of a previous allocation (`ephemeral_disk { migrate = true }`) can move directly from the previous client to the new one when both are in the same datacenter. Every client with `tls { rpc = true }` opens a listener (`client.alloc_migrate.port`, default 4651) that serves only the snapshot of an allocation and requires a client certificate of the region; it publishes the node attribute `norca.alloc_migrate.address`. The new client chooses the path with `client.alloc_migrate.mode`: `auto` (default) copies directly inside the datacenter and uses the server relay for the rest of the migration when the connection cannot be made, when the previous node answers busy, forbidden or not found, or when it is in another datacenter, `direct` never uses the relay, `relay` always does. The listener sends 4 snapshots at a time; a further request, once its certificate and tokens are checked, waits up to one minute for a free transfer, in the order the requests came, and only then gets the busy answer. In `auto` the fallback to the relay can therefore come up to one minute later when the previous client is busy. In `direct` a busy previous client (the busy answer, which it gives after the wait or at once after the TLS handshake when it already holds 64 connections in all, or a connection it closes in the TLS handshake because the new client already holds 16 connections to it, 4 transfers and 12 waiting requests) is asked again for about 15 minutes from the first attempt (an attempt still waiting for a transfer can end up to a minute later), while the new allocation waits to start; these retries do not count against the 5 attempts, and when the previous client stays busy that long the data is not migrated. Stopping or destroying the new allocation, or shutting down its client, ends a migration that waits. There is never a direct path between datacenters. The previous node must still be up on both paths. The metrics `norca.client.allocs.migrate.bytes`, `.duration` and `.failed` get the label `path` (`direct` or `relay`). The port of every client must be open to the other clients of its datacenter (default 4651).

* client: A client that survived a restore-bootstrap, or whose local state is otherwise of another cluster history than the servers' state, resyncs by itself (`client.auto_resync`, on by default when the client's RPC uses TLS, off without TLS): the servers mark its node `initializing` and its allocations lost, the client drops its local state and allocations, follows the new cluster and registers again. `norca node status` shows the open resync mark (the reason, when it was requested and the cluster history), the API returns it as `Node.Resync`, and the UI shows a `resyncing` badge on the client page. With `auto_resync = false` the node is only marked and the operator follows the manual procedure of the documentation.

* jobs: A job can ask for an approval gate (`gate { approval = true }`): the deployment of each submitted version waits in `pending`, with nothing of the version placed, until an operator approves it with `norca deployment run` or rejects it with `norca deployment fail`, which returns the job to the version that ran before. The decision, who made it and when are recorded in the deployment and its events. Reverts, scaling, automatic reverts and the registration of a spec that equals a stable version are not gated. A release operation of Rigger ends at the gate with the `Ready` condition `Unknown` / `AwaitingApproval`, and a pack with a gated job and a post-install or post-upgrade hook is refused.

* cli: `norca alloc move <allocation>` (`PUT /v1/allocation/:alloc_id/move`, `POST` accepted too, `api.Allocations().Move`, needs `alloc-lifecycle` in the namespace) moves one running allocation to a node (`-node`), to a datacenter (`-datacenter`) or to another node of its datacenter. The servers check first, with the checks of the scheduler, that the replacement can be placed, and refuse the move otherwise with a kind and a reason; the allocation then keeps running. The disruption budget is checked when the move is written, also with `-force`, which accepts only a change of the job version, a loss of data and a restart of batch work. `-dry-run` only checks. The rebalancer is not needed for it. The target is a wish, not a reservation: when it is taken by the time the scheduler places the replacement, another node gets it, and when no node has room any more, the allocation is stopped and its replacement waits until there is room. The command follows the move and exits 0 when the replacement is on the target, 2 for a refusal and 1 otherwise, also when the outcome is unknown. Each decided request publishes `RebalanceAllocMoved`, `RebalanceSkipped` or `RebalancePlanned` on the `Rebalance` topic, and the audit log records `Alloc.Move` (`move_alloc_id`, `node_id`, `datacenter`, `dry_run`, `force`).

* jobs: A task group can opt in to the rebalancer with `migrate { rebalance = true }` (off by default, on the job or on the group, inherited from the job), and `rebalance_scope` sets where its replacements may go: unset or `"region"` follows the server's `scope`; `"datacenter"` narrows it to the datacenter of the drained node; any other value is refused. A drain the rebalancer started sets the datacenter of the node as a placement hint (`DesiredTransition.MigrateDatacenter`) on the migrating allocations, and the scheduler places the replacement only on a node of it; only the servers write a hint (`Alloc.UpdateDesiredTransition` refuses it), a drain of an operator never gets one, an allocation that is marked to move already keeps the hint it has, and a hinted placement of a drain that is blocked leaves the allocation stopped, as in any drain. Registration warns, and never refuses, about a group that opts in with `count = 1` and no disruption budget, or with host volumes or a sticky ephemeral disk that does not migrate. `norca job status` lists the groups that opted in.

* scheduler: The rebalancer is a subsystem of the leader that drains the least used node of a fragmented node pool, so that the free capacity gathers on fewer nodes. It is off by default: set `enabled = true` in the new `rebalancer` block of the server configuration, which can be reloaded with `SIGHUP`. Every `interval` (5 minutes) it measures the fragmentation of each node pool in each datacenter and, above `fragmentation_threshold`, starts a drain without a deadline that leaves the system jobs, under the identity `rebalancer` (policy `node { policy = "write" }`). It never drains a protected node (`norca.rebalance.protect = "true"` in its meta), a node in its `node_cooldown`, a node with an allocation of a job that did not opt in or that is tied to the node, a pool of fewer than `min_pool_nodes` nodes or one that uses the spread algorithm, or a pool a node group covers. `max_concurrent_drains`, `max_candidate_utilization`, `max_target_utilization` and `min_improvement` (by how much a drain has to make the largest free block of CPU or of memory on one node larger, as a share of the drained node; default `0.1`) bound the drains, `drain_timeout` and `cancel_on_blocked_evals` cancel a drain that runs too long or blocks an evaluation, and `after_drain` and `scope` set the eligibility of the node afterwards and where work may move. `dry_run = true` decides and logs without writing anything. The decisions are published as `RebalancePlanned`, `RebalanceSkipped`, `RebalanceStarted`, `RebalanceCanceled` and `RebalanceRestored` events on the `Rebalance` topic (reading it needs `node:read`), and as the metrics `norca.rebalancer.fragmentation`, `norca.rebalancer.drains_started`, `norca.rebalancer.drains_canceled`, `norca.rebalancer.drains_restored` and `norca.rebalancer.reconcile`. An operator who updates a drain the rebalancer started takes it over.

* scheduler: `trigger = "blocked"` in the `rebalancer` block drains a node only when work that waits for room, a task group of a service or batch job with a blocked evaluation, would fit on that node after the drain, by every check of the scheduler. Work that fits on any node of the region already gets no drain. The default `"fragmentation"` drains to make a larger free block, also when nothing waits. With `"blocked"`, `fragmentation_threshold` and `min_improvement` are not used, all other limits hold, and `after_drain` must be `"eligible"`. The work with the highest priority comes first, then the one that waits longest, and work is never moved for blocked work of a lower priority (the same priority is allowed). A work that got a drain gets no second one while that drain runs and until the longer of `node_cooldown` and `drain_timeout` has passed since its start; when an operator cancels the drain, the rebalancer can choose another node for the same work. Nothing is reserved for the work. `norca operator rebalancer status` and the API (`BlockedWork`, `BlockedWorkDropped`, `BlockedWorkChecked` of the last pass) show each blocked work with its state (`planned`, `held`, `fits_now`, `fits_drained`, `no_fit` or `not_checked`) and the reason. The plans, the `RebalancePlanned` and `RebalanceStarted` events (`BlockedWork`) and the meta of the drain (`norca.rebalance.blocked_work`) name the work.

* scheduler: `norca operator rebalancer status` (`GET /v1/operator/rebalancer`, `api.Operator.RebalancerStatus`) shows the status of the rebalancer, answered by the leader and readable with `operator:read`: its mode (`off`, `supervising`, `dry_run` or `active`), the live configuration, and the last pass with its time, duration and error, the fragmentation of every node pool in every datacenter, the plans, the running rebalance drains, the nodes in their cooldown and the skips with their kind and reason (`-verbose` shows every skip, `-json` the JSON). The request does not block: it ignores the index of a blocking query, so a client polls it.

* scheduler: `norca operator rebalancer move -node <id>` (`PUT /v1/operator/rebalancer/move`, `POST` accepted too, `api.Operator.RebalancerMove`, needs `node:write`) moves the work off one node by hand with a rebalance drain of the leader's rebalancer, also with `enabled = false`. The move applies the checks of a pass to the node (ready, eligible, not draining, not protected, no active deployment, no sysbatch or pinned allocation, every moving group opted in), `max_concurrent_drains`, no other draining node in the unit, and the simulation with `max_target_utilization`; it skips the cooldown, `fragmentation_threshold`, `max_candidate_utilization`, the acceptance (`min_improvement`, `max_score_loss`, and that the largest free block of CPU or of memory does not shrink), the `trigger` and the skips of a whole unit. `-scope datacenter|region` overrides the configured scope, `-dry-run` returns the plan without a drain, and under `dry_run = true` a move that is not a dry run is refused. The drain carries the meta `norca.rebalance.requested_by` (the caller's accessor ID, `anonymous` without one), and the rebalancer supervises and restores it like a drain of its loop. The command exits 0 for a start or a dry run, 2 for a refusal (with its kind and reason) and 1 for an error; a move whose write times out exits 1 with an unknown outcome, and a retry can then be refused with `node_draining` while the drain runs. Each refusal, dry run and start publishes `Rebalance` events with `RequestedBy`; a request that fails with an error publishes none. The audit log records `Operator.RebalancerMove` (`node_id`, `scope`, `dry_run`), and the drain as the `Node.UpdateDrain` of `rebalancer`.

* scheduler: The rebalancer checks the targets of a drain as the scheduler checks a placement: constraints, static ports, devices, volumes, `distinct_hosts`, `distinct_property`, `separate` and `colocate` rules and quotas, on the state with the moves of the plan so far. An allocation with static ports, devices, a `distinct_hosts` or `distinct_property` constraint, a required `separate` or `colocate` rule or a CSI volume with a returned topology no longer keeps its node out by itself; the node is skipped with `no_fit`, and the most frequent reasons, only when no other node meets them. Host volumes, a sticky ephemeral disk that does not migrate, a CSI volume with a single-node access mode or the write claim of a `multi-node-single-writer` volume, a CSI volume with requested topologies only and the client status `unknown` still do. A pass has a limited number of scheduler checks, 200000 for all units (a node pool in a datacenter) and at most 100000 for one; the candidates it does not get to are skipped with `simulation_limit` and have their turn in the next passes, which begin with the first unit that got too few. Right before a drain starts the state is read again, and the drain does not start when the node, its allocations or their jobs changed (`start_changed`). A manual move that waits stops a pass that is still planning.

* scheduler: `max_score_loss` in the `rebalancer` block (default `0.5`) limits what one allocation may lose, by a drain the rebalancer plans, of the score the scheduler gives it for its own preferences: affinities, spreads, preferred `separate` and `colocate` rules, and not sharing a node with others of its group. A drain over the limit is skipped with `score_loss`; `1000000` allows every loss in practice. A manual move shows the loss and is never refused for it. The plans of the status, the result of a move and the `RebalancePlanned` and `RebalanceStarted` events carry the change of the score (`ScoreChange` or `ExpectedScoreChange`, `MaxScoreLoss`), each move `ScoreBefore` and `ScoreAfter`, and `norca operator rebalancer status` and `move` show them.

* scheduler: The rebalancer reports the allocations its drains moved to another datacenter: as `DatacenterChanges` in the status (`Moved To Another Datacenter` in `norca operator rebalancer status`) while the drain runs and for the longer of one hour and two intervals after it, and once as the event `RebalanceDatacenterChanged` on the `Rebalance` topic. Only the direct replacement counts; one that a blocked evaluation places later is not reported.

* ui: The Servers page has a rebalancer card with the status of the rebalancer of the region (hidden without `operator:read`), loaded with the page and on its Refresh button, with the score change of each plan and the allocations moved to another datacenter. With `trigger = "blocked"` the card also shows the blocked work with its state, its reason, its node and until when it is held, and the work each plan makes room for. The client page shows who started a drain and why (the rebalancer with its reason, the node itself for its shutdown drain, or the caller) and the last drain of a node that does not drain, and the placement panel of a job shows per group whether the rebalancer may move it.

* ui: The page of a node group shows its standby: how many nodes are wanted, how many stand ready without work, and the static nodes that count for the group, for a token that reads nodes. It shows the windows of the `schedule`, how nodes that stay down are repaired, and what the reasons of `RepairHeld` mean. The page of a node names the groups that it stands by for (`norca.scale_standby`). The editor of a node group takes `min` and `max` from 1 and `repair.retry_after` from `10m` to `24h`, says why, and explains the scale fields.

* mtls: The link root of region links can be rotated without an interruption. `norca mtls link-ca trust <next-root.pem>` (`PUT /v1/mtls/link-ca/trust`, `api.MTLS.LinkCATrust`) makes a region trust the next link root: it enters the link bundle of the region at once and signs nothing. An install of an intermediate the next root signed switches the region to it, and the old root stays in the link bundle as the previous root until `norca mtls link-ca trust -remove-previous` removes it; `-remove-next` gives up a rotation before the switch. An intermediate of a root that is neither the root nor the next root of the region is refused with a 409 that names both. For a compromised root, `norca mtls link-ca install -replace-root` (`ReplaceRoot`, `api.MTLS.LinkCAInstallOpts`) installs an intermediate of any root and drops every other root from the link bundle at once: the links with the regions that still use the old root fail until they move too. `norca mtls link-ca status` shows the next and the previous root, the changes publish `MTLSLinkCATrustUpdated` events on the `MTLSLinkCA` topic, and a link certificate now lasts at most 24 hours whatever `leaf_cert_ttl` says, so the leaves of an old root are known to be gone a day after the switch.

* scheduler: A `device` request can take its instances from several device models with `mixed_models = true`, when no single model has enough free instances. The models with the best affinity score are used first, then the ones with more free instances. Without the option, a request that only several models together could meet is not placed, and the placement failure says that `mixed_models` would allow it. The option needs a device name of a type or of a vendor and type.

IMPROVEMENTS:

* api: `Operator().AutopilotServerHealth` returns the health of the servers also when one of them is not healthy, with `Healthy` false. Before, it returned an error, as the servers answer with the status 429 then, and `norca operator debug` captured no health.

* autoscaler: A scaling policy of a task group can have 20 checks. A job with more in one policy is refused at registration and plan. A policy that is stored already goes on.

* autoscaler: `namespaces = ["ops", "team-*"]` in an `apm` block of the server configuration says which namespaces may use the source in their scaling policies, as names or patterns. A job of another namespace that names it is refused at registration and plan, and a policy that is stored already does not ask it: the check has failed, and its status says why. Without the setting every namespace may use the source, and an empty list is refused. A block `apm "norca"` with only `namespaces` in it does the same for the values of the whole cluster. The usage of task groups (`nomad-apm`) stays open to all. A reload of the configuration takes the setting over.

* docker: The docker plugin has the new option `verify_image_access`, off by default. With it each start of a task asks the registry, with the credentials of the task or those that the plugin finds for it, whether it gives the image, also when the image is on the node already. The task runs the very image that the registry has for the name at that moment, so a tag that has moved brings the new image. Without access the task fails for good; when the registry is away or does not answer in 30 seconds, the restart policy applies. An image given by its ID is refused. The archive of a task with `load` is not asked about, and always used.

* docker: The docker plugin has the new option `allow_log_drivers`, a list of the log drivers that a task may choose with `logging`, such as `allow_log_drivers = ["json-file", "local", "journald"]`. Without it every driver is allowed, as before. With it a task that names another one, or gives options without `type`, fails with an error that has the allowed names. The `logging` of the plugin itself, for tasks without one, needs no entry.

* agent: An agent does not start when fewer than 256 MiB are free on the disk of its server or client state, and names the directory. While it runs it warns below 1 GiB, once and then every hour. The new gauge `norca.agent.state_disk.free_bytes` has the free bytes, with the label `part` (`server` or `client`). A dev agent does not check.

* servers: The Raft store frees the space of deleted entries that are larger than 4 KB soon after a snapshot. Before, almost all of it stayed on the disk. With entries of 20 KB the disk use at its peak is half of what it was. Appends wait for a moment meanwhile, at most 41 ms in our measurement; the new summary `norca.badger.raft.reclaim_blocked` has these times.

* metrics: The metrics store has a new storage layer. A point in memory takes about 18 bytes instead of 100, an interval of 50,000 series is written in 8 ms instead of 42 ms, and a query of one series over 14 days reads only this series from disk, in 1.5 ms instead of 176 ms. Metrics that were stored in the old format (the directories `p-*` and `wal` of `tsdb` and `tsdb-hosts`) are not read: they stay where they are, with a warning in the log, until you remove them.

* metrics: `norca.server.metrics_store.wal_errors`, `flush_errors`, `damaged_files` and `remove_errors` count the errors of the metrics store that it goes on after, with the label `database` (`main` or `hosts`).

* jobs: A failed allocation of a `system` job is tried again on its node by itself: after 30 seconds the first time, and after twice the wait before each further time, up to an hour. Before, the node stayed without the job until something else evaluated it, such as `norca job eval` or a change of the node; both place the new allocation at once now as before, and so does a new version of the job. `norca alloc status` shows the time of the next try. A `sysbatch` job is not tried again.

* jobs: A `system` or `sysbatch` job gets a warning for what it accepts without effect: a `distinct_hosts` constraint, the fields of `update` that need a deployment (`canary`, `auto_promote`, `auto_revert`, the health fields) in a `system` job, and `reschedule` in a `sysbatch` job. A field with its default value gives none.

* api: `GET /v1/node/:node_id/drain/plan` (`api.Nodes().DrainPlan`) answers which allocations of a node would have no other place if the node were drained, with the checks of the scheduler: `Unplaced` with the allocation, its job, the `Kind` (`no_place`, or `version_held` for a job that waits for a promotion or an approval) and the reason. A drain stops such allocations at its deadline all the same. The request changes nothing and reserves nothing. It needs `node:read`; an allocation is named only to a token with `read-job` in its namespace, the others are counted in `Hidden`. The work that is still on nodes that drain already, or that leave the load balancers for it, gets its places first, so nodes that go together are not promised the same ones. A server makes two of these answers at a time; a few more requests wait up to 5 seconds for their turn, and the others are refused with 429. One takes at most about 10 seconds, and `Unchecked` counts the allocations it did not get to.

* cli: `norca node status -verbose` shows the last drain of the node: its status, its start and last change, `Started By` (its accessor), `Requested By` for a manual move of the rebalancer, `Counted Start` for a node's own shutdown drain that followed another drain, and its meta.

* cli: `norca object get` of a `NodeGroup` shows how many static nodes stand by for it, for a token that reads nodes.

* cli: `norca object apply` and `norca object delete` print the warnings of the servers, also with a dry run, such as those of an admission policy, or that running VMs have an image that is blocked now. Before, nobody saw them. The HTTP API gives them in the header `X-Nomad-Warnings`, as for a variable, and the `api` package in `WriteMeta.Warnings`.

* jobs: A task can wait for a service of the built-in catalog with a `service_lookup` block (`service`, `namespace`, `datacenters`, `tag`, `min`, `timeout`, `exclude_self`, `scheme`, `port`, `separator`): before it starts, and before its `template` blocks render, the task waits until the service has `min` healthy instances (default 1, up to `timeout`, default `5m`), then reads the addresses as `${service.<label>.addresses}`, `${service.<label>.address}` and `${service.<label>.count}` in its `env`, `config` and `args`; a `template` reads them through an `env` variable set to a reference. While it waits the task shows `Service` events (`waiting for <service>: <n> of <min> healthy`); on timeout the task fails with `<service>: <n> of <min> healthy within <timeout>` and follows its restart policy. In HCL job files the functions `service_addresses()` and `service_address()` add the lookup and return its reference. A lookup that could never be met, such as a service of the task's own group that the task itself provides, is refused at validation.

* mtls: The certificate authorities of the native mTLS recover from a restore that kept a root key in the keyring list but lost the key on every server. `norca mtls ca rotate` replaces a workload CA whose key can't be decrypted (a prepared CA with such a key is dropped, not activated), and the clients re-issue their workload certificates. `norca mtls link-ca request -force` (`?force=true`, `api.MTLS.LinkCARequestOpts`) drops a link CA intermediate whose key the leader can't decrypt and requests a new one, which the same link root signs; the reply says when an intermediate was dropped, and the region keeps naming its link root in `norca mtls link-ca status`, so the deployer never makes a new root for it. The refusals of `norca operator root keyring remove`, and the warnings of the leader, name these commands while the keyring of the leader lacks the key.

* mtls: A running task with a link certificate gets a changed link bundle (`link-bundle.pem`) at once, with the change mode of its services for a new root: the client follows the link root of the region with the blocking query of the trust bundle, instead of rewriting the file only when the task renews its link certificate. The index of `GET /v1/mtls/roots` also changes with the link CA of the region.

* rigger: The `error_message` of a `rule`, a `check` and a test `assert` is an expression evaluated with its condition when the condition is false, so it can name the value that is wrong: `"${p} is not a DNS label"`, `format("count is %d", var.count)`. A rule's message reads `var.<name>` only. A message that reads a sensitive value is not shown, one that can't be evaluated is replaced by a text that says so, and a message that reads nothing is still checked when the module is loaded.

* scaling: A check of the built-in autoscaler says with `metric_scope` what its value is about. `"instance"`, the default, is a load per instance and is laid on the count that was asked for, as before. `"group"` is a value about the whole group (a latency, the length of a queue, a total) and is used as measured, with every strategy, also when no instance runs. Before, a latency was lowered in proportion while instances were starting, so a `threshold` check on it did not scale up when it should. With `"group"` a check raises the count again after each cooldown until enough instances run; `max` and the cooldown bound it. The key is for a query to another source and for `app.<name>`: the other built-in metrics and the source `norca` refuse it, because their scope is known. It is a key of the `check` block, not of its `strategy`, of the checks of a `NodeGroup`, and `MetricScope` in the API. Upgrade all servers before a job uses the key.

* scheduler: The rebalancer cancels a running rebalance drain at its next pass when the node got protected (`norca.rebalance.protect = "true"`), with the reason `node protected: norca.rebalance.protect = "true"`; protection comes before a blocked evaluation and `drain_timeout`.

* scheduler: `node_cooldown` of the rebalancer counts after the last drain of the rebalancer or of an operator (a token, the node scaler, a workload identity, or no identity with ACLs off), a rebalance drain an operator took over included, and not after a node's own shutdown drain. The servers mark a node's own drain (`drain_on_shutdown`) with the accessor `node:<node ID>` in its `LastDrain`, with ACLs on and off, by the node's secret; no caller can set the mark, and it is given only when the node is not draining or drains under its own mark. That drain neither starts nor ends a cooldown: `LastDrain.CountedStartedAt` carries the start of the counted drain before it. The status lists a node in its cooldown also while the counted drain runs.

* scheduler: The `RebalanceSkipped` events of a pass are published again only when the kind of the skip changes for a pool, datacenter and node, not when only the numbers in its reason change. `RebalanceSkipped` and `RebalanceCanceled` carry `ReasonKind`, the stable kind of the reason (such as `utilization`, `cooldown` or `drain_timeout`).

* scheduler: With `enabled = false` the rebalancer still supervises and restores the drains it started, by a pass before it was disabled or by a manual move, until none is left, and then stops. A new leader and a reload into `enabled = false` look for such drains once, and `norca operator rebalancer status` shows the mode `supervising` while they run.

* rebalancer: The text of `unit_draining` names the draining node by its name instead of its ID.

* scheduler: A plan that places allocations no longer goes through the failures of all blocked evaluations on the leader, to find those that wait for a neighbour by a `colocate` rule. With 1000 of them that name 9000 nodes each it took 0.14 seconds for each plan.

* autoscaling: A check of the built-in autoscaler has the new option `query_max_age`: how old the newest point of its query may be, counted from the end of the range of the query. The default is 5 minutes, and at least 3 evaluation intervals. An older point is no value, which `on_error` handles: a source that has stopped does not scale the group on its last value again after each cooldown. A source that writes less often than every 5 minutes has to set it.

* audit: The record of a refused `norca alloc move` or `norca operator rebalancer move` has the kind of the refusal as `refused`, such as `refused=not_opted_in`. Its `result` stays `success`: the request was answered.

BUG FIXES:

* server: The allocations of a node that is down are replaced also if the leader ends in the moment in which it marks the node. Before, nobody evaluated their jobs, and they had no replacement until something else happened to the job. The same is true for a disconnected or removed node, and for system jobs on a node that becomes ready or eligible. Each new leader looks for such work once, so it also finds what an earlier one left.

* server: A server cannot vote twice in one term of Raft any more, and an old leader writes no entry with the term of the new one. Before, a heartbeat of a new leader changed the term beside the main loop of Raft, and if it came at a bad moment, two servers could keep different states. It was very rare, and nothing noticed it. A cluster is safe from it when all of its servers have this version.

* scheduler: A job no longer stays without an evaluation after a change of the leader in a rare case. Its work waited for a node, a node came, and another evaluation of the job placed everything first. So the evaluation that had waited was cancelled, but a leader still had it in its queue. Then the job was changed and got a lower priority: the leader kept the evaluation with the higher priority, which was the cancelled one, and dropped the one of the change. A new leader took up neither, and the job had too few allocations until its next change. Now the leader keeps the evaluation of the change, whatever the priorities are.

* server: After a pause of the evaluation broker (`norca operator scheduler set-config -pause-eval-broker=true`) the leader goes on to mark evaluations that failed too often as failed, and to make a later one for their job. Before, it stopped that at the pause until another server was the leader. Such an evaluation held up each later one of its job.

* server: Evaluations that the leader does not need any more are cancelled in the state also if it drops some of its own, such as those of the garbage collection, at the same time. Before, up to 728 of them stayed `pending` until the next change of the leader, with the warning `eval cancel failed` in the log of the server.

* scheduler: A change of a job whose work waited for a node no longer waits about 20 seconds in a rare case. It needed a node that came just before another evaluation of the job placed everything, and then a change that asked for more than there was room for. The evaluation that had waited was cancelled already, but a server still worked on it, tried it three times with the error `evaluation not blocked`, and held up the evaluation of the change meanwhile. Now it is done at the first time, and the evaluation of the change goes on.

* scheduler: The replacement of an allocation that was lost with `stop_after_client_disconnect` starts 15 seconds later for each step of the stop on the client: the leader, the other tasks and the sidecars. So it starts 15 to 45 seconds later. That is the time that a client gives a killed process for its end with the drivers exec, java and qemu. Before, the servers counted only the times of the job, and with a busy host two allocations could run for some seconds. Jobs without `stop_after_client_disconnect` are replaced as before. Still not covered are a host that stands still for longer, a process that waits for a dead disk, and a container that needs more than 15 seconds for its end: for Docker the client waits up to 5 minutes.

* server: On a busy leader, a client whose heartbeat came in the moment in which the leader gave its node up could be told to go on until its next heartbeat, while its allocations were replaced. So for that time two of one allocation could run. A client that had just come back could also lose its node again at once. Now such a heartbeat is refused, as the others in that moment, and the client sends another one. That is mostly after a second or two, and after 15 to 30 seconds when it was the first one since the client started.

* server: A client that registered in the moment in which the leader gave its node up, for example because an attribute changed, could make the node ready again in the state, while its allocations were replaced. Now a registration never changes the status of a node, and the next heartbeat brings it back.

* rigger: Runs that share a cache no longer disturb each other at a git repository. Before, a run that read the repository while another one fetched it could find no version of a module, or end with the error that the directory `is in the way and is no repository`, and a fetch that was killed could leave it so. Of several runs that fetched at the same time, one could fail. Now a fetch changes only what the origin changed, and the runs that fetch one repository take turns, with a lock in the directory `locks` of the cache. They wait for each other also when the origin can't be reached. A repository in the cache that can't be opened is cloned again. A fetch also works after the origin replaced the branch or tag `a/b` by `a`.

* server: A server that got a snapshot from the leader takes new entries again after a change of the leader. Before, it could refuse all of them for a long time in a young region, while its heartbeats went on, and it did not count for the majority. A server also no longer applies an entry that the leader has not compared, or one that a lost leader left behind: a server that gets a snapshot now deletes the entries of its log that do not belong to it. A log that an older version left, and that has the last entry of a later snapshot of the server itself, cannot be told from a right one. It stays until it is compacted. This is a fix of the Raft library, `v1.8.0-norca.3`.

* server: A confirmed write could be lost. A server that had just started and could not write to its disk could take an older snapshot of the leader, forget entries that it had confirmed, and then help to elect a leader without them. A server that had been running for longer could stay behind until its data were deleted. Now a server keeps its newer state. One case is left: until the leader has told a server that just started what is committed, it still takes the older snapshot. For this, about as many writes to its disk have to fail one after the other as `raft_trailing_logs` says, by default 10240, and fewer if the leader itself got a snapshot a short time ago. This is a fix of the Raft library, `v1.8.0-norca.3`.

* ui: When a read after a change fails once, the lists of objects, of certificates and of installed packages and the page of an object keep what they show, with a line above it that says so. They try again by themselves, after about one second at first and later about every 30 seconds. Before, the list was empty or an error stood in its place until the next change.

* ui: A condition of an object that the UI does not know, such as one that your own controller sets, is shown neutral. Before, it was green when it was `True` and red when it was `False`, so a problem such as `DiskPressure` looked good.

* ui: After a sign-out or a sign-in in one tab of the browser, the other tabs with the UI load their page again with the token of that tab, or show the sign-in page. After the next sign-in each tab comes back to its own page. Before, they went on with the old token until they were loaded again. This ends a shell in the window of exec too, without a question, because no session of the old token goes on after a sign-out. A text that is not saved in another tab is lost.

* ui: A dialog that asks for a confirmation stays open while its request runs. Before, the Escape key, the cross and a click beside the dialog closed it, and an error of the request was not seen. The first focus is on Cancel, or on the field to type in, and no longer on the cross. After a request that failed, the focus goes back to the button that was pressed, so that the keyboard still works. When a request takes longer than some seconds, the dialog says that it still runs. The dialogs that start a backup, restore a version of a job, upgrade a package, and save a secret, a registry, an endpoint or an object in the editor stay open in the same way.

* ui: The terminal of exec shows a character that comes in two parts, such as an accented letter or a line of a frame in a large output. Before, it showed two or more replacement characters instead. The same is true for a log or a file that is followed.

* ui: The page of an object asks the servers only for the objects that the object owns: at once after a change that you make on the page, and after an event of the object at most every ten seconds. Before, it read all objects of all kinds in all namespaces after each event of the object, which was slow in a region with many objects.

* ui: The counts and the scaling events in the tab "Scaling" of a job follow the changes without a reload of the page. Before, they stayed as they were when the tab was opened.

* ui: The lists of objects, of certificates and of installed packages follow the changes in the region without a reload of the page. The tab "Events" of a job has the events of its deployments, evaluations and allocations too. Before, the UI got these events and dropped them, so a list stayed as it was when it was opened. When many events come at once, a list is read again about once a second.

* client: `cgroup_parent` can be a name without a slash at its beginning on a node with cgroups v1 too, such as `norca.slice`. It is a cgroup below the top there, as on cgroups v2. Before, the client did not start with it (`client cannot run tasks without its cgroups`). So the nodes of the Docker node provider of `norca-provider` did not start on such a host.

* acl: A server that has just started does not refuse a token or a workload identity that is newer than its last snapshot, when a client looks up the rights of a user. Before, a call that came while the server was not the leader yet waited, and then got `Permission denied`, although the token was good.

* client: An allocation with a `bridge` or `cni` network keeps its address when the client is killed soon after the allocation started. Before, the client saved the address only once a minute. If it was killed before that, a VM did not start again (`the allocation has no network of its own`), and a container started again without the name of the host in its hosts file and without the DNS servers of the CNI network.

* cli: `norca job restart` has at most 16 connections to the agent with `-reschedule`, and at most 50 without it, whatever the batch size is. Before, a large batch could need more than the agent takes from one client address (`http_max_conns_per_client`), and the restart ended with the error 429 in the middle. A request that the agent refuses with 429 is now repeated. It fails when the agent has taken no request of the command for 5 minutes, and about 30 minutes after its first refusal in any case. While the agent refuses requests, the command sends them one after another, up to 2 seconds apart. So for a large batch it can take much longer than 5 minutes until the command gives up.

* agent: A client that has more connections than `http_max_conns_per_client` now gets the error 429 as the answer to its request. Before, an agent without TLS wrote it as soon as the connection was open. Many HTTP clients take an answer that comes before the request for a broken connection, so they reported some other error, or a connection that was reset.

* client: The network namespace of an allocation that ends soon after its start is removed. Before, the client still had a file of it open, so the namespace could stay on the host until the host restarted, with every driver and a `bridge` or `cni` network.

* client: A node keeps its computed class when its agent restarts. The attribute `os.signals` had the names of the signals in another order after each start, and so could the devices of the node, so the class changed although nothing on the node had. Each restart of a node ran the blocked evaluations again, also those of jobs that this node cannot take. The names and the devices are sorted now. The class of each node changes once with the update.

* scheduler: Equal nodes are of one computed class. The address in the attribute `nomad.advertise.address` was a part of the class, so every node had a class of its own: the scheduler checked the constraints of a job on each node, and each new node ran the blocked evaluations again, also when equal nodes could not take their work. The address does not count any more, and a constraint on it is checked on each node.

* scheduler: Equal machines are of one computed class also when they measure another frequency or a little more memory, and when node scaling made them. The attributes `memory.totalbytes`, `cpu.totalcompute` and `cpu.frequency` (with `.power` and `.efficiency`), and the meta `norca.instance`, `norca.request`, `norca.created_at` and `norca.cert_expires` were a part of the class. So each machine of a node group had a class of its own, and an agent that measured another frequency at its start ran all blocked evaluations again. These values do not count any more, and a constraint on one of them is checked on each node. Work that waits for such a value runs again when a node changes, and not when an allocation ends in a class of which no node has the value; this holds for constraints on `unique.` attributes too. The class of a node changes once, when it registers after the update.

* autoscaler: A node group gets no new node for work with a constraint that names one node or one machine (such as `${node.unique.name}` or `${meta.norca.instance}` with `=`), also when that node is there and has no room. Until now the group got nodes that the work could not use, until it was given up for the work. A value that many nodes can have, such as `${attr.unique.cgroup.version}`, names no node: work with a constraint on it gets nodes, also the first one of an empty group.

* autoscaler: Work with `distinct_hosts` or `distinct_property` and a constraint on a value in which equal machines differ, such as `cpu.frequency`, gets nodes when some nodes of the group meet the constraint. Until now it could be held for work that no new node takes.

* scheduler: A job of which a part waits for room is placed when there is room, also when the first plan of its evaluation was refused because other work had taken the nodes. The blocked evaluation was written before the plan, with what the first try had found, and stayed so when a later try failed for another reason. So the end of an allocation could leave the job waiting until a node changed. It is written after the last try now, and none is left when the last try places everything. An evaluation that ran out of tries is woken by a change in any class. A system job for which the servers refused every plan waits in such an evaluation too, and is tried again each minute. It waited in none before, until a node changed or the job was registered again.

* scheduler: A job that waits for the end of a network policy is placed when the policy is deleted, also when a part of its allocations was placed before. Until now it could wait until something else ran its evaluation again.

* autoscaler: A node group is not left out any more because its first node lacks the host volume that a job asks for, when another node of the group has it.

* autoscaler: A node group whose nodes cannot enforce a required network policy gets no new nodes for the work that the policy selects. Until now it could, when another task group of the job fits these nodes.

* backup: Every server of a cluster that `norca operator backup restore-bootstrap` built can read its Consul KV. Before, only the server that the backup was restored into could: the values were encrypted with the root key of that server from before the restore, the other servers never got this key, and the Consul KV was lost with that server. The same is repaired after a full restore and after `norca operator snapshot restore` in a running region, when the root key was rotated since the backup and values of the Consul KV stay that were written after it. The leader writes the root keys that such values need into the restored state, as inactive keys: `norca operator root keyring list` shows them until nothing uses them any more, as after a rotation with `-full`.

* bus: The Consul KV of a single server can be read by every server after others joined, also when a value was encrypted with a root key that the region does not have, as after a restore of its state. The server encrypts such a value with the active root key when it carries it over to the bus of the region. Before, it copied the value as it was, and only itself could read it.

* backup: `norca operator backup restore-bootstrap`, also with `-copy-to`, and the preview of a full restore say what a backup without a keyring means for the Consul KV: its encrypted values cannot be decrypted. Before, they named the Variables only.

* releases: A dry run of a release, as `norca rigger stack plan` and a GitOps binding that only plans send it, stores nothing in the cluster. Before, the first one of a cluster, and the first one after an update of the servers, registered the built-in object kinds of the releases, also with a token that may only read.

* keyring: After two rotations of the root key in a short time, the old keys can be removed at once. The leader encrypts the private key of the certificate authority of the native mTLS with the new root key after each rotation. It missed a rotation that came while it did so for the one before, and `norca operator root keyring remove` refused the old key for up to one minute.

* client: On cgroups v2 with systemd, the tasks of `exec`, `exec2` and `java` keep their memory limit when a container of Docker on the same node ends. When the last container ended, or Docker was started again, systemd turned the controllers off in the cgroup that the client shares with Docker (`nomad.slice`), and every other task there lost its limits of memory and swap, its share of the CPU and its cores until its next start. Only the cores were written again. The client now keeps an empty cgroup `norca.hold` there, which holds the controllers on, also while the agent is off. When something removes that cgroup, the client makes it again, and a warning in its log names the running tasks that lost their limits meanwhile. A task that has lost its memory limit before the update does not get it back while it runs: the new agent names it in a warning, `a running task has lost its memory limit`, and a restart of the task sets the limits again.

* driver/qemu: A VM with `accelerator = "kvm"` starts on a node with cgroups v2 whose client runs as root. The cgroup of the task did not allow the device `/dev/kvm`, so QEMU ended with `Could not access KVM kernel module: Operation not permitted`, and with `kvm:tcg` it ran without KVM.

* client: An agent outside every cloud starts in a few seconds. It asked the metadata services of four clouds one after the other and waited up to 20 seconds for answers that never come. The servers could count the node as down in that time, so a restart of the agent stopped its tasks and started them again. All are asked at the same time now, and the start waits 3 seconds at most. One that answers later still counts.

* cli: `norca job stop` ends with exit code 0 when it stops a job whose deployment still runs. The stop cancels the deployment, and the command took that for its own failure and ended with 1.

* driver/raw_exec: The memory of a task no longer has that of the executor, the process of Norca that starts it and waits for it. A task of 64 MiB showed about 150 MiB in `norca alloc status -stats`, in the metrics and in the history.

* autoscaler: A node group is not lowered for a node whose machine is deleted already. Until its heartbeat is missed such a node looks ready and empty, so it was taken for one more node that may go: the operator refused, and no node of the group could go for the next 10 minutes. No work was stopped by it.

* client: On cgroups v2, a task of a stopped allocation could stay `running` for ever when the agent started again before the allocation had ended, as while a `poststop` task ran: the client waited for a cgroup that nobody made. The allocation never ended, its resources stayed taken, and the agent did not shut down in time.

* server: When a write into the Raft store fails, as on a disk error, the store shows none of its entries, and deletes them before the next write. Before, some of them could stay in the store although Raft counted them as not written. After a later write and a restart, such a server could have old entries at the end of its log, and vote for a server that lacked committed ones.

* server: A server that loses the leadership and gets it back at once does not answer reads before its state has caught up again. Before, a read could miss writes that another server had taken as the leader in between, also a consistent one (`?consistent`).

* rigger: A task template may wait for a service that its own group registers when another group of the job registers the service too, without a wait for it. Norca takes such a job, but Rigger refused it.

* docker: `norca alloc exec` into a container always ends with the exit code of its command. Now and then, a session whose input was still open at the end ended with the error `failed to start exec: io: read/write on closed pipe` instead.

* client, docker: The output of a container goes on after a restart of the client, also when the processes that collect it were replaced before. Before, `logmon` and the Docker logger ended with the first line that they logged after the client that started them was gone. A Docker logger that could not hand over a line for a moment then collected nothing more until the container ended.

* docker: When the process that collects the output of a container ends while the container runs, the driver starts another one at once and the task gets an event. No output is missing, as Docker keeps it. Before, the output was lost until the client or the task started again. On Windows only the event is new.

* client: When the process that collects the output of a task (`logmon`) ends while the task runs, the client starts another one at once and the task gets an event. Before, the output was lost until the task started again, and a task that wrote got an error or a signal. On Windows no other process can take the place: there only the event is new.

* jobs: Servers on Windows warn too about a task of `exec` or `java` whose `user` is only a number.

* api: The text of `CSISecrets` has the names of the secrets, not their values, so these do not get into a log.

* drivers: An external driver that adds a text to an error of a start keeps whether the start can be tried again. Before, the task failed for good.

* autopilot: `standby_failover_after` counts from the moment when a voter became unhealthy, and `server_stabilization_time` from the moment when a server became healthy. Before, both counted from the moment when the leader saw the server first, so a standby replaced a voter after an outage of a few seconds, and a server that was just back got its vote at once. `StableSince` in the health of autopilot was wrong in the same way.

* autopilot: With `target_voters`, `cleanup_dead_servers` leaves a voter in the Raft configuration for `standby_failover_after` in every case. Before, it could take the voter out at once when it ran in the seconds between the failure and the next look at the health of the servers.

* autopilot: `operator autopilot set-config`, the API and a release refuse a negative `last_contact_threshold` and `server_stabilization_time`, as the configuration of the agent does. With such a limit no server is healthy.

* cli: When the OIDC provider refuses a login, the page in the browser says so, and `norca login` ends with the reason of the provider. Before, the page said that the login succeeded, and the command showed an error about a missing code. A callback address with the port 0 works.

* telemetry: A reload of the agent (`SIGHUP`) reads the client certificate and the key of the OTLP export (`cert_file` and `key_file`) again. Before, a renewed certificate needed a restart, and nothing said so. With a file that cannot be read, the export keeps the certificate it has, and the log has the error.

* telemetry: An error in a log line that cannot be read, such as a nil pointer of an error type, no longer ends the agent when the logs go to OTLP.

* client: `force = false` and `ignore_system_jobs = false` in `drain_on_shutdown` replace a `true` of an earlier configuration file. Before, they were ignored.

* consul: `ssl = false` in the `consul` block wins over `CONSUL_HTTP_SSL=true` in the environment of the agent. With `ssl = true`, the client certificate, the CA directory and the server name of the environment (`CONSUL_CLIENT_CERT`, `CONSUL_CLIENT_KEY`, `CONSUL_CAPATH`, `CONSUL_TLS_SERVER_NAME`) are used where the block does not set them. Before, they were dropped.

* agent: A wrong value of `last_contact_threshold`, `max_trailing_logs`, `server_stabilization_time`, `min_quorum`, `target_voters`, `standby_failover_after` and `standby_cooldown` of the `autopilot` block, and of `timeout` of the `consul` block, is refused at the start with the name of the setting. With a negative limit no server was healthy, and none became a voter. `server_stabilization_time = "0s"` is now taken: it was ignored, and 10 seconds were used. A `min_quorum` or `target_voters` of 0 in a later file replaces the value of an earlier one. Leave out `last_contact_threshold`, `max_trailing_logs` and `timeout` for their defaults, instead of a 0.

* agent: The host data of a node, which `norca operator debug` collects, waits 5 seconds at most for the usage of the disks, and a mount that does not answer is left out. A mount of a file server that is gone held the request for ever.

* client: On Windows, the end of a task whose process never opened its log pipe does not wait for ever for it.

* client: The output of the process that downloads the artifacts of a task is logged whole. A line of more than 64 KB ended it, and the rest was missing in the log and in the error.

* client: A range of cores that ends before it starts, such as `cores = "7-4"` in the `reserved` block, is refused. Before, it reserved nothing, without a word.

* client: The log says when the file of a task with its identity token or its certificate could not be given to the user of the task and is therefore readable for all users of the node: a warning when the client runs as root and the node knows the user, else a line at the level `debug`. Before, nothing said so.

* client: An event of a file in a stream of the file system API, such as `file deleted` or `file truncated`, comes once. The client sent it a second time, in a frame without data.

* connect: `disabled = true` in the `logs` block of a `sidecar_task` takes effect.

* jobs: A task may wait with `service_lookup` for a service that its own group registers when another group of the job brings the service up: one that registers it and does not wait for it itself, or that has it as a group service without checks. Before, such a job was refused.

* services: While old and new instances of a service run side by side, its `discovery` settings are those of the instance that was registered last. Before, each change of the health of an old instance brought the old settings back.

* jobs: The plan of a job shows `shutdown_delay`, `stop_after_client_disconnect`, `max_client_disconnect` and `preemptible` of a group that is new or removed, and the `connect_timeout` of a gateway that is.

* csi: The expected number of controllers and nodes of a plugin is the sum of all groups of its job. Before, only the last group counted. While two versions of a plugin run side by side, what the plugin can do no longer changes from request to request: it needs all of its healthy controllers for that, and volumes are attached and detached as long as one of them does it.

* volumes: The servers refuse a CSI volume with an access mode or an attachment mode that does not exist, or with a `capacity_min` above its `capacity_max`, and a job with such a mode in its `volume` block. No plugin and no job could use them. The example of `norca volume init` had such a mode, `single-node-reader`; it is `single-node-reader-only`.

* services: A TCP check of an external service needs a port from 1 to 65535, or the name of one, and the `timeout` of a check cannot be negative. Such a check failed each time.

* keyring: The servers refuse a root key with an algorithm that they do not know, or with key material that has not 32 bytes. They also refuse other key material for a root key that they have, with the status 409: what was encrypted with that key could not be read again.

* acl: An update that sets an expiration time for a token without one gets the error "cannot update expiration time". Before, it was an internal error. The zero time (`0001-01-01T00:00:00Z`) as the expiration time is the same as none: the token takes its TTL, or keeps the time that it has.

* acl: An auth method without what each login needs is refused when it is written: every method needs a config, one of the type `OIDC` needs `OIDCDiscoveryURL` and `OIDCClientID`, and one of the type `JWT` needs `JWTValidationPubKeys`, `JWKSURL` or `OIDCDiscoveryURL`. Before, it was stored, and the logins with it failed. An auth method without a `MaxTokenTTL` that was read from the API can be sent back to it.

* autopilot: A server that has not heard from the leader since its start is unhealthy. It was shown with a last contact of `0s`, as if it had heard from it right now, and could count as healthy.

* jobs: The validation refuses values that never worked: an `affinity` or a `spread` with a target such as `${attr.kernel.name`, which never matches a node, a port of a task that is mapped (`to`) to a number above 65535, a port label that one task has twice, a numeric port of a service with `address_mode = "driver"` that is not between 1 and 65535, and a negative `timeout` of a `change_script` or time of a `wait` block. Two services of a task are no longer refused as duplicates because the name and the port of each, written one after the other, give the same text.

* jobs: A job that is registered again without a change no longer gets a new version. A periodic job with a `time_zone` got one after the clocks there had changed, and a job that was sent to the HTTP API got one when it had an empty list, such as `"Constraints": []`, or a scaling policy without a target.

* exec, java, raw_exec, qemu: A task whose executor does not answer any more, but still runs, is stopped nevertheless: one minute after the `kill_timeout` the client kills the executor and stops the processes of the task. Before, the stop waited for ever, and the allocation never ended.

* cli: `norca job status -verbose` no longer crashes when an allocation waits to be rescheduled and its group is not in the current version of the job. It shows `<none>` as the policy.

* event stream: The deletion of evaluations, allocations and deployments has events, `EvaluationDeleted`, `AllocationDeleted` and `DeploymentDeleted`, also when the garbage collection deletes them. A consumer that keeps a copy of them never learned that they are gone. The payload of the first two has only the fields that tell which object it was, since the garbage collection deletes thousands at once. The web UI does not show these events among the latest events and the notifications.

* acl: A one-time token can be exchanged after the servers restarted. The tokens were missing in the snapshots, so a server that started from one and became the leader refused them.

* scheduler: A plan that updates several deployments updates all that are still active. When the first of them had ended or was deleted since the plan was made, the others were left as they were, without a word in the log.

* jobs: The numbers of the children of a periodic or parameterized job do not get below 0. A job that was purged and registered again while a child ran counted the end of a child that it did not have.

* event stream: The bootstrap of the ACL system publishes the event `ACLTokenUpserted` for the first management token, and for a new one after a reset of the bootstrap. The secret of the token is not in the event.

* jobs: The version of a job is counted by the servers only. A client of the RPC interface could send one with a registration, and a very high one was followed by version 0. The HTTP API never passed it on.

* acl: One request can take the default from an auth method and give it to another one. Before, it was refused, because the old default was still there when the request was checked. A request with two new default methods is refused: both were stored, and which of them a login took depended on their names.

* certificates: A certificate is held for at least a tenth of its validity before it is renewed. With a `renew_before` just below the validity, or an issuer that suggests to renew at once, a new certificate was issued every ten seconds, each time with a new version of the secret and, at an external issuer, a new order. A `renew_before` above nine tenths of `validity` is refused.

* objects: `max_objects_per_namespace` of an object kind holds for objects that are created at the same time. Each create counted the objects before the others were stored, so several could go past the limit together. The limit also no longer costs more time with the number of the objects that are there.

* namespaces: Nothing new is written into a namespace that is deleted at the same moment. A custom object, a stack of Rigger, a secret, a secret engine, a network policy, an intention, a variable or an external service that was checked before the deletion and written after it was left in the namespace that was gone, and appeared again when a namespace of that name was created. Such a write is refused now, and the services of an allocation in a deleted namespace are left out. An object that is there can always be changed, so a controller can take away its finalizer.

* event stream: When an external service loses the node that runs its checks, because the node is down or marked for a resync, the event has the type `ServiceRegistration`, since the service is still there. Before, it had `ServiceDeregistration` or `NodeResyncRequired`, and a consumer that keeps a catalog could drop an endpoint that works.

* event stream: `*` beside another key of a topic stands for all keys. A subscription with `topic=Job&topic=Job:web` got only the events of the job `web`, and one that named the same topic twice got none.

* event stream: A subscription that is made at the moment a server restores a snapshot ends, so that the client subscribes again. Before, it could stay open without ever getting an event.

* jobs: Rebuilding the summaries of the jobs (`PUT /v1/system/reconcile/summaries`) counts for a periodic or parameterized job only its own children. Before, it counted those of a job with the same ID in another namespace too.

* csi: The list of the volumes of a plugin (`GET /v1/volumes?type=csi&plugin_id=<id>`) wakes a reader that waits for a change, has only the volumes whose ID begins with the `prefix`, and works for all namespaces (`namespace=*`). Before, the reader waited until its time was over, volumes with another prefix were in the list, and the list of all namespaces was empty.

* csi: A reader that waits for a change of CSI plugins (`GET /v1/plugins` and `/v1/plugin/csi/<id>` with an `index`) learns that a plugin lost a node because an allocation ended, and that a plugin was deleted. Before, it slept on until its time was over.

* jobs: Two jobs of a namespace whose IDs differ only in upper and lower case, such as `Web` and `web`, have versions, sources and evaluations of their own. Before, one overwrote the versions of the other, so a revert could take the wrong specification, and a finished evaluation of one cancelled the blocked evaluation of the other. In the same way, the variables of the namespaces `Dev` and `dev` are counted apart for their quotas.

* evaluations: `norca eval delete -filter`, and `DELETE /v1/evaluations` with a filter, delete all evaluations that match and say how many are gone. Before, more than 728 of them were deleted in part, while the answer had the number of all. A reader that waits for a change of the evaluations learns of the deletion, and the jobs get their new status with it.

* api: A list over all namespaces that is read in pages (`per_page`) has each element once and comes to an end, also when the name of one namespace is the name of another with `-` and more behind it, such as `dev` and `dev-eu`. Before, it could give the same pages again and again and leave out a namespace. Lists of jobs, volumes, variables, secrets, secret engines and network policies were affected.

* deployments: All servers store the same progress deadline for a deployment that is promoted or goes on after a pause: it counts from the time of the request. Before, each server counted from its own clock when it applied the change, again after a restart, so a new leader could let a deployment without progress run much longer than its `progress_deadline`. The event of a node that is marked as ineligible after rejected plans has the time of the plan now, for the same reason.

* dns: Names have no case: `Web.service.norca` and `web.service.norca` find the service `Web`, and also `web` when both exist. The same holds for the namespace, a tag and a datacenter in a name, and for the entries of `namespaces` in the `dns` block. A service, namespace or tag with a capital letter could not be found before. The API, templates and the Consul-compatible API ask for the exact name as before.

* network policies: `ports` can name a port whose label has a dash, such as `my-port/tcp`. It was read as a range of ports and refused.

* network policies: An IPv4 prefix in the form of an IPv6 one, such as `::ffff:10.0.0.0/104`, is refused in `cidr` and `except`. It was accepted and matched nothing, also in a rule that denies.

* external services: A client follows its external services after the servers were restored from a snapshot or built anew. It kept the services and checks from before until the servers had passed the index of that time, or the client was restarted.

* dns: A service with thousands of instances is resolved. The answer over TCP was larger than a DNS message can be, and none was sent. An answer has 1000 records at most now, a random part of the instances, and fewer when the names are long.

* client: A client whose DNS server starts and whose Consul-compatible API does not, such as for a port in use, exits with the error. It could hang without a message.

* network policies: Rules with many address prefixes and ports are applied. The client wrote one nftables rule for each pair of a prefix and a port, and a policy with more than about 150 of them, such as `0.0.0.0/0` without four networks on three ports, failed with `no buffer space available` or `message too long`. Now each rule of a policy is one nftables rule for each address family and protocol, with sets for the addresses and ports. A policy may have 16384 address prefixes in all, `cidr` and `except` together; one with more is refused when it is written.

* network policies: Health checks and other connections of the node to an address of its own, such as a check of a host port of an allocation in bridge mode, reach an allocation whose ingress is restricted, as documented. Before, only connections that came from the gateway of the allocation did, so the checks of its service failed.

* backup: A backup that lacks a root key that its state still needs, or the key of the secret store, has the status `partial` instead of `complete`. The backup and the status of the schedule name the IDs of the missing keys and what they are needed for, and so does a restore. Such a backup is no success for the status and the age metric, counts as a failure in the metrics, sends the event `BackupFailed` instead of `BackupCompleted`, and pushes no backup with all its keys out of the retention.

* secrets: The rotation of the audit file only deletes files that it has rotated itself, not other files with a similar name beside it. The file is rotated by age also when the server starts more often than `audit_rotate_duration`.

* backup: With `prefer_observer`, a backup contains everything that was written before it was requested: the observer waits until its state is as new as the request, or the leader takes the backup.

* backup: A manifest in a store that lacks entries, or that names objects which are not those of its backup, is refused. Before, reading it could end the server.

* backup: While every destination is down, the records of failed backups are limited to `keep_failed`. A backup that is not in the table of the region is looked for on the next destination when the first one can not be reached.

* operator framework: The collector of the dependents of a deleted object looks at the current state before every deletion. Before, it could delete the dependents of an owner that was created again during a pass, stop a job that had no such owner any more, and go on after the server had lost the leadership.

* backup: A restore stops before it changes anything when the store lacks an object that the backup had, such as its keyring. Before, it went on as if the backup had been taken without a keyring, and the restored Variables, secrets and workload identities could not be read.

* backup: A directory destination that does not answer, such as a network mount whose server is gone, does not stop the backups and deletions on the other destinations any more. Its calls end with the time limit of the backup, and it counts as failed until it answers again.

* backup: One leader with a clock that is ahead does not stop the scheduled backups any more until that time comes. A backup that is dated in the future counts neither for the schedule nor for the age metric nor against the newer backups in the retention, and `norca operator backup list` names it.

* backup: What a backup uploaded is removed also when the leader changes or the time of the backup runs out. A new leader removes the objects of a backup that has neither a manifest nor a record, on the destinations that allow pruning; before, they stayed in the store for ever.

* backup: Expired and deleted backups are removed from an S3 destination whose prefix is the root of the bucket (`prefix = "/"`), and incomplete uploads are aborted there; before, both did nothing and reported success. Uploads of other users of the bucket are left alone.

* backup: A deletion that was stopped half way, by an error of a store or a change of the leader, is finished by the next run of the retention. Before, it could fail for ever when a directory was one of the destinations. While a backup is being deleted its status is `deleting`, and it can not be pinned, labeled or restored; before, a pin was confirmed for a backup that was then gone, or the record came back without the backup.

* drain: The drain of a node ends at its deadline only when all allocations that are left are marked to stop, and the leader tries a write again that failed, after a pause that grows from one second to 30. Before, a node could be reported as drained while its allocations ran on, and the drain of an empty node could go on for ever when the write of its end failed once. A forced drain does not wait any more for the deadline of another node.

* deployments: The leader tries again, after a pause that grows from one second to 30, when a write or a query for a deployment fails. Before, a deployment whose failure could not be written once was watched no longer: it stayed `running` after its `progress_deadline`, without `auto_revert`, until another server became the leader. An evaluation or an automatic promotion that could not be written was lost in the same way.

* backup: A backup is not deleted while a restore of it waits for approval or runs, neither by the retention nor by `norca operator backup delete`, which names the restore. The backup that a full restore takes before it starts runs no retention. Before, the retention after that backup could delete the one that was being restored, and the restore failed.

* deployments: The leader no longer crashes when an allocation of a task group is replaced that the version of the job which waits for its approval does not have. The allocations of the version that runs get the workload identities of the tasks of that version; before, they got those of the version that waits.

* deployments: The leader no longer crashes when a job is registered without a task group, or with the group renamed, while a deployment of the version before is watched by a server that has just become the leader. The deployment is judged by the version of the job that it is for, also by the reschedule policy of that version.

* autoscaler: A point that is not a finite number, such as a ratio in a moment without requests, does not fail the query of a check any more when the source has a newer value. Before, the check had no result until the point had left the query window.

* autoscaler: The checks of a node group with `enforce = false` record what they would do once in a cooldown. Before, they wrote an event of the object at each evaluation.

* autoscaler: A policy whose load asks for more than the quota of its namespace has publishes a `ScalingQuotaCapped` event when the ceiling changes and once an hour. Before, it published an event and wrote a log line at each evaluation.

* autoscaler: The maximum of application values and reported values that are all negative is the largest of them. Before, it was 0.

* autoscaler: Application values and reported values are taken again as soon as a clock of the leader that was ahead is set back. Before, they were left out until the wrong time had come, and scale downs were held for as long.

* autoscaler: An evaluation does not scale any more after its run has ended, with the leadership or by a new configuration.

* autoscaler: A scaling policy that is changed while its sources are asked does not scale by the version from before, for example above a new maximum. It is evaluated again with the new version.

* autoscaler: The CPU and memory usage of a task group in the report of a client counts with at most what the node of the client has. Before, one node with a wrong value could raise every group that it ran an allocation of to the maximum of its policy.

* autoscaler: The start and end times that a client tells of its tasks are used only within the time from the creation of the allocation to its last change, by the clock of the servers. Before, a client with a wrong clock changed how many instances were taken to have run, and a group could be lowered at full load or raised without one.

* autoscaler: A scaling event that was written while the clock of the leader was ahead does not hold the group or the node group for longer than its cooldown or suspension. Before, nothing was scaled there until the time of the event had come, also under later leaders.

* autoscaler: An answer of Prometheus with an empty entry is an error of the check, and so is every panic in a source, a strategy or an external plugin; the server logs its stack, but not its value, which could hold a secret. Before, it ended the server.

* autoscaler: An answer of Prometheus is read up to 2 MiB, and a query of a scaling policy that gives a larger one fails with an error that says so. Before, the server took answers of every size into memory. The query asks Prometheus for two series at most, one more than a check takes.

* autoscaler: A source or an external strategy that answers slowly delays only the policies that use it. Before, enough of them held all evaluations of the server, and no policy was scaled in time, whatever its source. The policies wait and run by the sources and external strategies of their checks now, each such set with up to `eval_workers` evaluations at once. An evaluation asks them for a minute, or for its `evaluation_interval` when that is longer; the checks that are left have failed then, as with a source that gives an error. A policy that waits for longer than its interval is held for `waiting` in its status, the log names the sources, and the metric `norca.autoscaler.evaluate.wait` tells for how long the policies wait.

* autoscaler: An external plugin (`plugin_dir`) whose process stands still is killed after three calls without an answer and started again. Before, the scaling of all policies stopped until the leader changed. The plugins start beside the autoscaler, so one that starts slowly delays only its own policies, and a start has one minute in all. The server waits for the end of its plugin processes when it shuts down, for 20 seconds at most, and after a change of the leader or of the configuration a new set of them starts when the old one has ended.

* client: A driver or device plugin, a log collector (`logmon`) or a Docker logger whose process stands still is killed five seconds after it was asked to end. Before, the client waited for its answer without a limit: the stop of the task, or the shutdown of the client, did not end.

* api: A job that is refused gets the status 400 instead of 500 when it is registered, planned or reverted: by the validation, by the checks of its node pool, namespace, quota (also when it is exceeded only by the counts that the job keeps), Vault or Consul token, or by a step that completes it. So do requests for a dispatch, a scaling, a forced launch or an evaluation that can't be done for that job. A job or a version that does not exist gives 404, and a check-and-set (`-check-index`, `EnforcePriorVersion`) that fails 409. A mutating webhook that denies a job gives 403, as an admission policy and a validating webhook do. The status is the same whichever server receives the request. Errors of the servers, of a webhook or Vault that can't be reached among them, stay 500.

* cli: `norca job revert` prints the warnings that the servers give for the job, as `norca job run` does. A revert that is refused is no longer reported as an error of reading the versions of the job.

* jobs: The forced launch of a periodic job that is stopped, or whose `periodic` block is not enabled, says so.

* api: A filter that asks whether a number, or a value that is not set, `is empty` gives the status 400 and says why, instead of 500. Filters can use `is nil` and `is not nil`.

* api: A filter that is not valid gives the status 400 instead of 500 when evaluations are counted or deleted. A `matches` in a filter or in the selector of an ACL binding rule whose regular expression does not compile is refused at once; before, a list without elements passed over it, and such a rule was stored.

* admission: A job that was scaled up can be updated after a policy or a quota was tightened, without scaling it down first. The admission policies, the validating webhooks and a quota that is enforced at submission see the counts that a job keeps (`-preserve-counts`, or an enabled scaling policy) and that will be stored; before, they saw those of the job file. What a policy or the quota refuses only because of a kept count is a warning, if the running version does not meet it either and no group asks for more than in that version: no new group, no higher count, and no more for an allocation. Otherwise the job is refused, and the message says where the count comes from, what is asked for, whether the running version meets the limit, and the ways out; for `norca job revert`, it names those of a revert. No admission policy refuses to scale a group down; a rule that is not met gives a warning. Webhooks decide themselves in both cases. `norca job plan` has `-preserve-counts` and gives the same answers.

* jobs: A job that says it was dispatched and has no `parameterized` block gets the error of the validation instead of an internal error.

* object kinds: The dry run of a migration reports the objects whose migrated status the framework refuses, or that are too large after the migration. Before, the kind was accepted and the migration of these objects then failed, or stored an object that no later write accepted. `norca object-kind lint` checks the status and the size of its samples as the servers do, and no longer ends with a panic for an empty sample.

* seal: Two unseal shares that arrive at the same time no longer give an error for a server that they unsealed, and none of them stays behind for the next unseal.

* seal: The recovery of a restored secret store with old shares works also if one or two of the shares entered belong to another key. Before, one wrong share made the recovery impossible, and nothing said so. `norca operator unseal -recover` says what to do when all old shares are entered and do not fit.

* secrets: A `file` of a `secret` block cannot take the place of a file that Norca writes itself: `api.sock`, for each task; `mtls` in a group with an `mtls` service, `envoy` of its Envoy task, and the files of Consul Connect. A file below such a name, for example `secrets/norca_token/x`, is refused too. Only `norca_token` and `vault_token` themselves were refused before, and the task failed at its start or had no task API, with an error that did not name the cause.

* secrets: A role of a secret engine that is `null`, and a `max_ttl` above 100 years, are refused. An engine with an empty role was stored and could not create a credential, and the leases of a role with a very long `ttl` had an end outside the range of the clock, so they counted as expired from the start.

* secrets: An operator of a secret engine that takes a call and does not answer no longer holds up the revocations of the other engines, nor the end of leases. The leader calls the operators beside each other, and those that failed before have places of their own.

* secrets: The credential of an operator with an end after the year 2262, which operators send for "no end", gets a lease up to `max_ttl`. Its lease had ended the moment it was made, so the credential was never revoked. A credential that has ended already, or a reference longer than 1 KiB, is an error now. Revocations name a credential by its reference and also by its lease ID, so that a credential whose answer was lost is revoked too.

* admission webhooks: A job with a whole number in the `config` of a task gets no new version, evaluation and deployment any more each time it is registered without a change while a mutating webhook patches it. The patch can also no longer set fields that only the servers write, such as `Stable` and `Version`.

* admission policies: Each policy has 2 seconds of its own, and all policies of a request 6 seconds together. Before, all shared the 2 seconds, so one slow policy, even one that only warns, let the `deny` policies after it refuse every job. When the time of all is over, the message names the policy that took the longest.

* object kinds: The default values of a schema are filled in where the schema applies. The schema of `additionalProperties` no longer fills in properties that a pattern of `patternProperties` covers, nor that of `items` the first items, which `prefixItems` covers: a correct object could be refused after that. The defaults of `patternProperties` and `prefixItems` are filled in too, and so are those of properties beside a `$ref`, of a `$ref` to an `$anchor` or an `$id`, or with an escaped name such as `#/$defs/a%20b`, and those in deeply nested objects. Before, they were left out without a word. Filling in the defaults has a limit for its work as well.

* qemu, java: A program that hangs when it is asked for its version no longer stops the fingerprint for good.

* java: The end of a task that took more memory than its limit is reported as an OOM kill, as with `exec`.

* exec, java, raw_exec: `alloc exec` without a terminal gets the exit code when the command ends. Before, it came only after the next input or the end of the input.

* raw_exec, qemu: With `logs { disabled = true }` the end of a task is seen when its main process ends. Before, the task counted as running until each process that it had started ended.

* exec, java, raw_exec, qemu: When the executor of a task is gone, because it crashed or was killed, the processes of the task are stopped before the task starts again. Before, they went on beside the next run, and nothing stopped them any more.

* raw_exec, exec, java: A script check or a `change_script` that runs into its timeout ends together with what it started, and is reported as timed out. Before, a check of `raw_exec` went on as long as a process that the script had started, and that process stayed.

* exec, java: A script check or a `change_script` that runs into its timeout no longer ends the supervision of its task. Before, the task counted as failed and was started again, while its first process went on.

* client: An allocation that takes the data of its predecessor on the same node (`ephemeral_disk` with `sticky` or `migrate`) waits until all tasks of that have ended there, the poststop tasks too. Before, it looked at the status alone: an allocation that the servers had marked as lost, or that had failed while a poststop task still ran, lost its files to the new one while it still used them. The new allocation can be stopped while it waits; before, it stayed until the old one had ended.

* client: The data of a previous allocation on another node (`ephemeral_disk { migrate = true }`) arrives also when the client ends during the migration, or after it and before the first task. After its start the client migrates again; before, the rest of the first migration was in the way, and the allocation started without the data.

* client: The user of a task of the `exec2` driver without a `user` is given to no other task as long as files of it can be on the node, that is until the directory of its allocation is removed. Before, it was free when the task had ended, and each start of the client began with `dynamic_user_min` again, so a new task could get the user that files of another allocation belong to, or, after restarts of the client, that another running task had. When processes of a task may be left, because they could not be stopped, its user stays in use until the machine starts again.

* exec2: A task has the `oom_score_adj` of its configuration from its start, 0 by default. Before, a task without one had the value of the agent, so it was protected from the end by the kernel when the agent was, and one with a value got it after its command had started.

* exec2: `norca alloc signal` and `kill_signal` take each signal that the node has. An unknown one is an error of `alloc signal`, and a stop uses `SIGINT` instead and logs it. Before, nothing was sent. The exit code of a command that ends by a signal is 128 and the signal, and 127 of one that cannot be run.

* exec2: After a restart of the client a task that ran is known by its process and the start of it, and one that has ended by an exit status of this very run, which the task cannot write. Before, another process with the same ID, as after a restart of the machine, could be taken for the task and stopped, and a task that had run before got the status of the earlier run while it went on. A task that has ended without a status is started again.

* server: A panic in a background loop of the leader ends one pass of that loop, not the server. Such a pass reads the state, so the next leader met the same panic, and one after the other the servers of the region stopped. The panic is in the log with its stack and without its value, counts in the metric `norca.server.leader.pass_panics` with the label `loop`, and is the error of the pass where a status shows one, as that of the rebalancer or of a scaling policy. The loop tries again after its interval; a scheduled backup that panicked is recorded as failed, with `Panicked` in its record, and the next one is taken at the next time of the schedule. It holds for the rebalancer, the autoscaler, the periodic jobs, the deployments, the node drains, the volume watcher, the garbage collector of objects, the built-in operators, the certificate authority, the watchers of secrets, the drift checks of releases, the backups, the events on the system bus and the gauges of the leader. The process still ends when an entry of the Raft log or a plan of the scheduler cannot be applied.

* rebalancer: `norca operator rebalancer status` shows no pass from an earlier term of the leader. Before, a server that became the leader again showed its last pass from that time, which could be weeks old, until its next pass.

* rebalancer: With `trigger = "blocked"` the drain for one work no longer counts for another one. Works whose job and group names gave the same text (job `etl/daily` group `web`, job `etl` group `daily/web`), and a job that was removed and registered again with the same ID, were taken for one. The meta `norca.rebalance.blocked_work` of a drain now has the names escaped as in a URL and the create index of the job behind the version: `default/etl%2Fdaily/web@0.1234`.

* rebalancer: The running drains are supervised and the nodes restored first in a pass, and also when the state of the jobs cannot be read or the planning fails. Before, one failed read stopped a pass before its first cancel, so a drain could run past `drain_timeout`. The status names the errors of failed cancels and restores also when the pass ends early. A start, a cancel or a restore whose answer came too late has its event and counts in the metrics once the state shows that it applied; before, such a write never had an event.

* rebalancer: A pass over a large node pool takes seconds, not a minute. With 10000 nodes in one pool and datacenter, of which the scheduler accepts none for a drain, it took 65 seconds and allocated 20 GB; now it takes 5 seconds and 1.5 GB. The candidates that are left when a pool has used up its scheduler checks are no longer compared with every other node, and the comparisons of CPU and memory count as checks too. Such a candidate always has the skip kind `simulation_limit` now, and the text says that a later pass simulates the node and that `norca operator rebalancer move -dry-run` does it at once.

* rebalancer: A node whose client shuts down with `drain_on_shutdown` during its rebalance drain, or after it and before its restore, is eligible again after the restart, by `after_drain`. Before, neither the rebalancer nor the client restored it, and it stayed ineligible until an operator marked it eligible. The rebalancer waits until the client is back and the node is ready, and shows the node with the new skip kind `restore_client_away` until then. An operator who changes the drain or the eligibility meanwhile has the last word. `LastDrain` of the nodes API has `ClientAway`.

* rebalancer: A node is eligible again after its rebalance drain whatever the clocks of the servers say, and also when newer node events replaced those of the drain. Before, a node whose drain began while the clock of the leader was ahead, or that had ten newer events before its restore, stayed ineligible until an operator marked it eligible. The state now keeps whether the rebalancer may restore a node (`RebalanceRestore` of the last drain in the nodes API), and any other change of the drain or of the eligibility ends that: also a node that the servers made ineligible during the drain because its plans were rejected stays so. The skip kind `restore_no_completion` is gone.

* api: Reading a network policy whose name ends in `/status` through the HTTP API answers that there is none; before, it answered with the status of the policy named by the rest.

* api: The methods of `Event` in the Go client that return the object of an event (`Job`, `Node`, `Allocation` and the others) return what a read of the object returns. Before, many fields were left empty without an error, the drain strategy of a node and most blocks of a job among them, times in nanoseconds were rounded, and `AutopilotConfig` always failed.

* api: `Nodes.MonitorDrain` of the Go client ends its two queries with its context. Before, each went on for as long as it waited for a change, five minutes by default.

* api: `Allocations.GC`, `Nodes.GC` and `Nodes.GcAlloc` of the Go client no longer return an error after a garbage collection that worked, and `Allocations.GC` uses its options (region, token, context).

* api: `Allocations.Stop` of the Go client sends the parameters of its options. `alloc stop -no-shutdown-delay` and `job restart -no-shutdown-delay` waited for the `shutdown_delay` all the same.

* api: The reader of a stream (`FrameReader`), which `alloc fs -f`, `alloc fs -tail`, `alloc logs` and `monitor` use, returns everything that was received before the stream ended, and then the error if there was one. Before, the end of a short file could be missing, and a broken stream could look like one that ended.

* api: `AllocFS.Stream`, `AllocFS.Logs` and `Agent.Monitor` of the Go client end when the caller stops them or ends their context, also while nobody reads them or no data comes, and close their channel then. Before, a goroutine and a connection stayed for each such call. The error of a log stream that breaks wraps the cause.

* api: `Allocations.Exec` of the Go client ends with its context also while the connection is being set up, and it waits at most 45 seconds for a node or a server that accepts the connection and does not answer. The error of a refused `alloc exec` has the answer of the server as text; before, it was a list of numbers.

* api: The Go client and the CLI expect the name `client.<region>.norca` in the certificate of a node that they connect to directly, as for `alloc fs`, `alloc logs` and `alloc exec`. Before, they expected the name of the agent (`tls_server_name`) or the address, so the connection failed and each of these calls went through the servers after a failed try.

* api: A redirect that would turn a write into a read (status 301, 302 or 303, as from a proxy that sends `http` to `https`) is an error in the Go client and the CLI, and the error names the target. Before, a job that was stopped through such an address ran on, and the command reported success.

* api: The Go client closes the answer to every request. After `Variables.Delete` and `CheckedDelete`, `Operator.Metrics` and the profiles of `Agent`, and after an answer whose compression is damaged, the connection stayed open and was not used again. An error of the client whose answer cannot be read has the text of its status, and a snapshot with a digest that the client does not know gives an error instead of a crash.

* api: `ConfigureTLS` returns an error for an HTTP client whose transport is not an `*http.Transport`, and makes the TLS configuration of a transport that has none. Before, both ended in a crash.

* api: `Rigger.SetSelected` of the Go client reads the registry with the options of the call (region, token, headers). Before, it read it from the region of the client and without the token, and wrote it to the region of the call. `Rigger.SyncRegistry` returns the registry with its new `ModifyIndex`, which was 0, so that `SetSelected` can follow it.

* api, csi: The secrets in the header `X-Nomad-CSI-Secrets` are percent-encoded: the Go client and the CLI do it, and the agent decodes them. Before, a value with a comma was cut there. Who sets the header without the Go client writes `%2C` for a comma and `%25` for a percent sign. An entry that cannot be read gives the status 400; it was left out without a word.

* api: `CSIVolumes.PluginList` of the Go client returns the volumes of the plugin. Before, it returned those whose ID begins with the ID of the plugin. `CSIVolumes.ListSnapshots` sends the secrets that it is given, and neither it nor `ListExternal` crashes without options.

* api, cli: A job with a `null` in a list or a map gives the status 400 with the place, as in `invalid job: empty entry: TaskGroups[0]`, when it is registered, planned or validated, or is part of a release. The request ended in a crash of its handler, and `norca job validate` of a JSON file crashed.

* api: The event stream of the Go client for a topic without keys has all events of the topic. Before, the topic was missing in the request, and without another one it had the events of all topics.

* api: The path of a field of an object can have a `]` in the quoted value of a filter, and text right after a `]` is an error. Before, the path was cut there, and the text was taken as the name of a field.

* api: The Go client has the fields of the answers that it left out: `AutoPromote` and `EvalPriority` of a deployment, `NodePool` in the list of the jobs, `HostVolumes` in the list of the nodes, `DesiredTransition` in the list of the allocations and all of its fields, `Delay` and `NewSeries` of a reschedule, the reserved cores of an allocation and a node, `Provider`, `ProviderVersion`, the jobs and more capabilities of a CSI plugin, `DeletionApproved` of an object, `LinkBundlePEM` of the mTLS roots, and the job, version and index of a job submission. `CSIVolumeRegisterRequest` has `ExpectedModifyIndex`.

* api: `Resources.Merge` of the Go client takes over `cores` and `memory_max`, and the copy of a Consul gateway has its `mesh` block and does not crash without a `connect_timeout`. The methods that read a job (`LookupTaskGroup`, `Stub`, `RescheduleInfo`, `PeriodicConfig.Next` and others) take one in which parts are missing.

* api: `Allocations.Exec` of the Go client ends with an error when the output of the command cannot be written; it was lost without a word. An input or output that is nil is empty or is dropped, and no longer a crash.

* api: No call of the Go client changes the `QueryOptions` or `WriteOptions` that it gets, so a program can use one value for several calls, also at the same time. Before, the prefix, path or node of one call stayed in the options and went with the next ones, and the secrets of a CSI volume too. `Client.ACLOIDC()` returns a value that works.

* exec: An exec session ends with the connection of its user, with and without a terminal. It went on in the agent, the client and the driver until the task ended, with the command that it had started. The end of the input alone still does not end the command.

* jobs: Two services of a task or a group whose names and ports give the same ID are refused, such as `web` with the port `http-admin` and `web-http` with the port `admin`. Before, the second took the place of the first in the catalog.

* jobs: The `meta`, `canary_meta` and `address` of a service with the `consul` provider are checked against the rules of Consul when the job is registered or planned, and the error names the service and the field. Before, the job was taken, and Consul refused the service on the client. Interpolated values are still left to the client.

* jobs: A `restart` block of a task is validated as that of the group is: an unknown `mode`, an `interval` below 5 seconds, `mode = "delay"` with no `attempts`, and more attempts than fit into the interval are refused. Before, only a negative value was, and the task could be restarted without an end.

* jobs: A group with more than one `network` block is refused; put all ports into one block. Before, the job was accepted, but only the first block was used, so the ports of the others did not exist.

* jobs: A service of a group with two checks of the same name is refused, as a service of a task is. This includes two checks without a name, which get the same default name.

* jobs: `norca job plan` shows another order of the `template` blocks of a task (`TemplateOrder`), as it does for artifacts. Another order of the mount flags of a volume or of the cipher suites of a gateway is no change any more, neither in the plan nor for the version of the job: they have no order.

* jobs: Another order of the arguments of a check is a change of the check. Before, the check went on with the old arguments.

* jobs: Constraints and affinities on attributes of devices compare numbers with units exactly, also very large ones and those of different units. A value that is not a number (`NaN`) is compared as a text, and a device plugin that reports one gets an error.

* client: The log names both files when two files in `plugin_dir` have the same version of a plugin, and has a warning for a `plugin` block whose plugin does not exist.

* client: While Consul can't be reached, the client logs one error for the checks that restart tasks, and no longer a warning for each of them every few seconds. The checks that the client runs itself go on to restart their tasks from the first moment of an outage.

* client: The variables of an `env` block are interpolated with what the task has without the block, such as `PATH` and the `NORCA_` variables, and never with each other. Before, a reference to another variable of the same block worked or not from one start of the task to the next. The same holds for `meta`, and keys of `meta` that give one environment variable give the same value at each start. `job run`, `job plan` and `job validate` warn about both.

* client: The checks of Norca services ask the service itself. With `HTTP_PROXY` or `HTTPS_PROXY` in the environment of the agent they went through the proxy, which got their headers, and whose answer decided whether a service was healthy.

* client: A TCP check of a Norca service closes its connection. It stayed open until the garbage collector found it, on a quiet client for minutes, so checks with a short interval could use up the connections of a service.

* client: The `/etc/hosts` file of an allocation gets the new address and hostname when its network is made again, for example after a restart of the machine. Before, the hostname of its containers resolved to the old address, which another allocation may have. Lines that tasks have added stay.

* client: A service with `address_mode = "driver"`, or `auto` where the driver advertises its address, is registered with the port number of a port that has no `to`. Before, it was registered with port 0.

* client: After an update of a job in place exactly the checks of its new version can restart a task. Before, a check whose interval, timeout or path had changed was looked for on and on, with a warning each second in the log of the client, and a check whose `check_restart` block was removed went on restarting the task.

* client: A Norca service whose registration or removal the servers did not answer is sent again until they have it. Before, a task that started or restarted while the servers were away ran on without its services in the catalog, and an allocation with services of its group failed; that hit running allocations when their client restarted in this time. An old removal that was tried again could also take the new registration of a restarted task away. The start and the stop of a task no longer wait for the registration of another one, and a registration that the servers refuse holds up no others.

* checks: When a task starts again, its checks begin again. The results of its checks without a `role` are now reset as well, as those of the roles were before: a service gets no traffic until the new process has passed each check once, and the allocation counts as healthy only then. The counters of `success_before_passing` and `failures_before_critical` start again too, and the answer to a request that was on its way does not count for the new process. The same holds after a restart of the machine, where a service could look ready before its tasks ran. A check of a group service belongs to the task that it or its service names in `task`; without one it begins again with every task that has no `lifecycle`.

* checks: A full disk no longer stops the checks of an allocation, and a status that could not be saved is saved with the next result. Before, a check whose first result could not be saved never ran, and the client went on with an old status after its next start.

* checks: A check that an update removed is not restored at the next start of the client, and a check whose stored result cannot be read runs again without costing the results of all others.

* deployments: With `min_healthy_time = 0` in the `update` or `migrate` block, an allocation is healthy as soon as all its tasks run and each of its checks has passed once. Before, the client kept a processor busy while it waited.

* deployments: An allocation that the servers stop before its health is known, because its job was changed or the allocation moved, is no longer reported as unhealthy when one of its tasks ends before the others. This could fail or revert a deployment that was fine.

* deployments: A check of a Norca service that has no result yet, or whose result was lost, no longer counts as passed. An allocation could become healthy before its checks had run.

* deployments: `min_healthy_time` is counted from the moment when all tasks run and all checks pass, whatever comes last, and begins again when a task starts again, also when the clock of the node was set back. An answer that Consul could not give no longer counts as a passing check, and Consul being slow no longer keeps the client from seeing a failed task.

* deployments: The event of an allocation that did not become healthy names the checks that did not pass, with their service and the reason. Before, it said that the task had not run for long enough or that checks were not registered.

* deployments: An update that the servers sent before they knew that a task runs no longer makes the client forget that it does, which could make a healthy allocation unhealthy at its `healthy_deadline`. The health of an allocation is stored together with its deployment, so a client that restarts in the middle of an update does not take over the health of the deployment before.

* client: When the client state cannot be opened, the error names the files and says what to do.

* agent: A damaged file of the client state or of the Raft log gives an error that names it. Before, a cut table ended the agent, and a cut manifest could open an empty store, without an error.

* client: A client with `state_store = "boltdb"` whose first start was interrupted no longer refuses its state file at every later start.

* client: The state of allocations that the client has deleted no longer stays on the disk for ever. A value that was written after the deletion gave an error at each start of the client, and check results of such allocations were sent to the servers.

* client: The tasks of an allocation whose state the client has lost, or cannot read, no longer run twice. Such a client stops what is left of the old processes first, and then starts the allocation again on the same node with its data, as after a restart of the machine. When the driver cannot be sure that nothing is left, the allocation is reported as failed, and an event of the task names the directory to look for. An allocation of which nobody saw the end is never reported as complete, also when its job was stopped in the meantime. Before, the client started a second process beside the first, which nobody stopped any more. The drivers `docker` and `exec2`, and `exec`, `java`, `raw_exec` and `qemu` on Linux with cgroups v2, can always tell. The last four can on Linux with cgroups v1 only while the process that runs the task, or its saved container, is there. Drivers in a plugin of their own cannot. When the driver cannot tell, but the directory of the allocation is gone too and the machine was started at least a minute after the last that the servers know of its tasks, nothing can be left, and the allocation starts again on the node, as after the reset of a client by hand with a restart of the host. This trusts the clock of the machine. When the directory of the allocation is gone and a main task is to start again, prestart tasks that had ended run again before it, except sidecars, because the files that they made for it are gone as well. What they did outside of the allocation is done a second time then, for example a migration of a database, so they have to allow that. While the directory is there, a prestart task that had ended doesn't run again.

* client: When a part of the stored state of an allocation cannot be read at a start of the client, the log names the allocation and the part, and the state stays as it is. Before, the client deleted the state of such an allocation, with what it needs to find its running tasks again, or kept goroutines that waited for ever.

* client: The client keeps the whole allocation in its state when it reconnects to the servers after a time as disconnected or unknown. Before, it stored it without its job, so the next restart of the client could not restore it, and its tasks were left without a client that looks after them. A disk that is full at that moment no longer keeps the client from telling the servers of the allocation.

* client: A reload of the agent takes the CNI networks of the node from the files that are in `cni_config_dir` then. Before, a reload added the networks to the node a second time, and one whose file was gone stayed until the agent was restarted. The node has all CNI networks in its `NodeNetworks` now, not only the last one.

* api: Reading a file of an allocation that does not exist (`/v1/client/fs/cat`, `/v1/client/fs/readat`) gives the status 404, and a wrong request 400. Before, the status was 200 with the error as the content.

* agent: The host data of an agent on Windows has the size and the free space of the disks. Before, the two were exchanged.

* secrets: A read of a secret while it is written returns one of its versions. Before, it could fail with a version that is not found.

* releases: A hook job whose `pack.hook_weight` is no whole number, such as `first` or `1.5`, is refused. It counted as 0, so the hooks could run in another order than written.

* releases: The resources of a release have at most 8 MiB before they are compressed. An apply with more is refused with the size and the limit, before anything is written. Before, a release above 64 MiB was applied, but no server could read its revision, so it could not be changed or removed. `norca release uninstall` removes a release with a revision that can't be read by the list of its resources, without its hooks, and warns of what may be left.

* objects: An object kind whose `scale` paths can never be used, such as `spec.items[0].count` or `spec.`, is refused. Before, its author learned of it at the first scaling, which failed or wrote a field without a name. An observed generation that is no whole number, or too large, counts as not reported.

* objects: An integer above 2^53 in the spec or the status of an object keeps all its digits, up to 64 bits, from the file or the request through the servers, their webhooks, rules, migrations and default values to the events and the controllers. Before, it was rounded: `9007199254740993` was stored as `9007199254740992`. For users of the Go client: the numbers in `Spec` and `Status` of an `api.CustomObject` that was read, also from an event, have the type `json.Number` instead of `float64`. Code with a type assertion such as `obj.Spec["size"].(float64)` needs a change, for example to `json.Number` and its method `Int64`; decoding the spec into a struct through JSON works as before.

* objects: An unknown name in an object file in JSON, such as `Sepc`, and anything after the object are errors, as they are in HCL. Before, they were ignored, and the object was stored without its spec.

* csi: A comma in the `capacity_min` or `capacity_max` of a volume file must stand between thousands. `1,5GB` was 15 GB; it is an error now.

* namespaces: A namespace file with an unknown key is refused, with the name of the key, and so are a second `capabilities` or `node_pool_config` block and one that is not a block. Before, a typing mistake such as `disable_task_drivers` was dropped, and the namespace had no such restriction.

* jobspec: A value without quotes in `env`, `meta`, `canary_meta`, `tagged_addresses` and the `options` and `headers` of an `artifact` of an HCL 1 job file is the text that is written there. Before, `0123` became `83`, `1.10` became `1.1` and `true` became `1`. A key that is written twice in one block is an error.

* variables: `norca var put` stores the items of an HCL file as they are written there, also without quotes: `0123` was stored as `83`, `1.10` as `1.1` and `true` as `1`. An item that is written twice, or that is not a string, a number or a bool, is an error.

* jobspec: A mistake in the `vault` block of a task group, and a second one, is an error. Before, an argument with a typing mistake was dropped, and the group ran without what it asked for.

* jobspec: The `weight` of an `affinity` must be a whole number from -100 to 100, and in HCL 1 the `weight` and `percent` of a `spread` must be whole numbers that fit too. Before, another number was cut to fit: a weight of 200 was stored as -56, so the job avoided the nodes that it should prefer.

* jobspec: The `locals` of a job file can refer to each other in any order and number. A file with more than about 100 that build on each other failed by chance with `This object does not have an attribute named ...`, and `try(local.a, "x")` was by chance `x` although `local.a` had a value. Locals that need each other in a circle are an error that names the circle.

* jobspec: The short forms `set_contains_all`, `set_contains_any`, `is_set` and `is_not_set` of a `constraint` work, in HCL 1 too. The last two take the attribute itself, as in `is_set = "${attr.driver.docker}"`. Before, HCL 2 took them and made an empty constraint of them, which the servers refused with `Operator "=" requires an RTarget`.

* jobspec: What the parser of a job file cannot keep is an error: an attribute and a block of the same name in the `config` of a task, a number there that is too large, such as `1e400`, and `-var name` without a value. In HCL 1 also an unknown key in `csi_plugin`, `scaling` and `kill_exit_done` in a `sidecar_task`, and a `count` that is not a whole number. Before, a part was dropped or changed without a word. A `static` port below 0 is refused by the servers; it became a dynamic port. A job file in the JSON form of HCL 2 can begin with a line break or a tab.

* jobspec: An empty list as the `config` of a Connect proxy in an HCL 1 job file is an error. Before, the parser crashed.

* jobspec: A mistake in one `volume` block of an HCL 1 job file is an error. Before, the group lost all its volumes without a word.

* jobspec: A null among the objects of a list in the `config` of a task no longer panics while an HCL 2 job file is parsed.

* jobspec: The text around a reference that is resolved on the node, such as `${attr.kernel.name}`, stays as it is in the job file. A `}` after such a reference, as in `{"port": ${NOMAD_PORT_http}}`, was doubled, and in the JSON form of HCL 2 a reference after an escaped character came out as other text.

* controllers: `webhook.ListenAndServeTLS` reads the files of its certificate again every minute, so a renewed certificate is used without a restart of the webhook. Before, the servers could not call the webhook any more once the certificate of its start had expired.

* controllers: `webhook.Serve` and `ListenAndServeTLS` of the SDK close a connection whose request is not complete after 2 minutes, and one without a request after the same time. Before, only the headers had a limit, of 10 seconds, and a client that sent nothing more kept its connection for ever.

* controllers: An operator of dynamic secrets that uses the SDK (`controller/secrets`) writes the reason of a failed request to its log, with the default logger of `log/slog`. The answer to the servers says nothing, as before, and the reason was nowhere. An `Issue` that returns no credential and no error is a failure now. `secrets.Serve` leaves no goroutine behind when it cannot listen.

* controllers: The client of a test agent (`envtest`) and the variables of `Agent.Env` take no settings from the environment of the developer, such as `NORCA_NAMESPACE` or `NORCA_CACERT`, which are for another cluster. `envtest.StartT` ends its agent before `go test` ends the test program for its time limit; the agent stayed behind before. A failed start leaves no directory behind, and its error has the end of the log.

* controllers: A defaulting webhook of the SDK (`webhook.Defaulting`) sends a patch of the fields of the spec that it changed. Before, it replaced the whole spec, and an integer above 2^53 in a field that it did not touch lost digits. The function finds the numbers of the spec as `json.Number` instead of `float64`. A spec that the function leaves without a JSON form is a failure of the webhook, and no longer replaces the spec with nothing.

* controllers: `AdoptJobs` keeps a change of a job that is made at the same time, such as a new count or a new version. Before, the job was registered as it was read, and the change was lost.

* controllers: A server that takes a request and never answers it no longer stops a controller for ever. An attempt of the leader election takes half of the renew deadline at most, so a leader has the time for a second one. The other requests of the SDK, and the subscription to the events, end after 2 minutes, a blocking query after the time that the servers may take for it and 2 minutes.

* controllers: A controller with `OwnsJobs` whose token may not subscribe to the event stream learns of the changes of its jobs by polling, as it does for its objects. Before, only the periodic resynchronization showed them.

* controllers: A controller reconciles the owner of each job that it finds, also when the object was deleted while no controller ran. Before, nothing cleaned up the jobs of such an object of the Variables storage.

* controllers: A change that is made while an `EventSource`, or another source without an index, subscribes to the events is no longer lost: every object is reconciled once the subscription stands.

* drain: A drain keeps the CSI plugins of the node until the volumes that its allocations used are released, at most until its deadline. Before, the plugins were stopped as soon as the tasks of the last allocation had ended, also while a volume was still being unmounted. Then the volume could stay claimed, and its job could not start elsewhere. System jobs that are no plugins are stopped as before, and a forced drain waits for nothing. While a drain waits, the node has the event `Node drain waits for volumes to be released`, with the plugins, the number of the volumes and the allocations, and `norca node drain -monitor` shows it. A drain without a deadline waits for a volume without a limit, as it does for an allocation; give the drain a deadline, or force it, to end that.

* client: The drain of `drain_on_shutdown` with `ignore_system_jobs` waits for the volumes whose CSI plugin is a system job too, at most until its deadline: the plugin ends with the client. Other drains with `ignore_system_jobs` leave such a plugin running and do not wait for it.

* client: A task runs once also when the client was killed while it started it. The client saves that it is about to start the task before the driver starts it. When it finds this without a running task after a restart, it stops the process or the container that was left, with the `kill_signal` and the `kill_timeout` of the task, and starts the task after that. The new task event `Start Interrupted` tells it, and it does not count against the restart policy. Before, the process stayed without a client that watched it, beside the second one. The drivers `raw_exec`, `exec`, `exec2`, `java`, `qemu` and `docker` can look for what was left; with another driver the client logs a warning and starts the task as before.

* client: A task whose start cannot be saved in the client state, because the disk is full for example, is not started: the event `Setup Failure` names the cause, and the restart policy decides on the next try. Before, the task was started, and the client did not know it after a restart.

* client: The log line of the client about an exec session names the task that is entered and, apart from it, the workload that asked: `caller_namespace`, `caller_job_id`, `caller_alloc_id` and `caller_task`. Before, `task` was in the line twice, and with JSON logs only one of the two was left.

* autoscaler: The log line that names what holds a node group has the keys of the other log lines: `node_name`, `alloc_id` and `job_id` instead of `node`, `allocation` and `job`.

* build: A pre-release calls itself by its whole version, such as `0.3.0-rc.1`: in `norca version`, in the node attribute `norca.version` and the version of the servers, in its SBOMs and in the backups that it takes. Before, each of them said `0.3.0`, as the final version does. A `version` constraint on `norca.version` that names no pre-release does not match a node that runs one; `semver` does.

* backups: A server that runs a pre-release refuses to restore a backup that a later pre-release of its version, or the final version, took, as it does for a later version.

* build: The container image has the CA certificates of Mozilla, so Norca reaches HTTPS servers with a public certificate from it, and the Linux binaries have the time zones, so a periodic job with a `time_zone` is accepted where the system has none, as in the image. Before, both failed in the image.

* build: The release binaries no longer contain the packages that only the tests of Norca need. The libraries that only those use, such as gofakeit, are gone from the binaries, the SBOMs and the third-party notices.

* cli: `alloc logs -f` without a flag for the stream ends when both streams have ended, as when the agent stops. Before, it went on for good and used a whole CPU.

* cli: `operator debug` no longer ends with a panic when the event stream ends before the capture does.

* cli: `norca operator debug` waits for the profiles, the logs and the events that it still captures before it writes the list of the files and the archive. Before, the last profiles could be missing there. A server that does not answer to a request for a profile holds the command for some seconds after the capture at most, and an interrupt ends such a request.

* cli: `norca operator debug` captures the event stream also on Windows. It made the directory for it at a wrong path, which Windows refused. On Linux the capture got empty directories that did not belong there.

* jobs: A new version of a job that is registered without its source has none. Before, a job that a client had read, changed and registered again got the source of the version it had read, so the UI and `/v1/job/:id/submission` showed a source that was not the one of the job. A revert, by hand or by a failed deployment, and a stop keep the source of their version.

* api: Every endpoint, the Task API and the Consul API of the clients answer a token that is not valid, not known or expired, and the workload identity of an ended allocation, with status 403. Before, many answered 500, and the agent logged each such request as an error.

* api: `/v1/agent/monitor` answers a refused token with status 403. Before, a server answered 200 with an empty body. A refused `alloc exec` closes its websocket with code 1008 (policy violation) in every case. Before, it was 1011 when a server refused it.

* bus: The keys of the Consul KV of a single server are kept until they are in the bucket of the region. Before, they could be deleted when a second server could not be reached, was removed, and was joined again, or when the first server stopped while the second one joined. A server that is started alone after a failed join gets its keys back by itself. The store of the bus from before the join stays in `<data_dir>/bus.standalone` (with a number behind it when there is more than one) until its keys are on two servers and the next join.

* bus: A server starts also when its bus needs long to open its store, for example a big one after a crash. Before, the server ended with an error after 10 seconds, at every start again. Until the bus runs, what needs it answers with an error that says so, and `norca operator bus status` shows the new `State` (`starting`, `running` or `failed`) with the reason. A restart of the bus that fails when a second server joins is tried again.

* bus: The bus works again by itself after the disk was full: it notices the streams that stopped after a failed write, `norca operator bus status` shows the state `degraded` with the streams, and the bus is restarted once the disk takes writes again. Before, these streams, or all of JetStream in a region with several servers, stood still until the server was restarted, and the bus looked healthy.

* metrics: The runs of a periodic or dispatched job are recorded in the metrics store as their parent job: the usage is averaged and the allocations are added up over the runs. Before, each run had series of its own for the whole `retention`, so a job that runs every minute filled `max_series` in about a day, and nothing new was recorded after that, neither other jobs nor nodes. The history and the summary of a run (`/v1/metrics/history`, `/v1/metrics/summary` and the page of the task group in the UI) are those of its job, which `JobID` in the answer names. A scaling policy still gets no usage from runs.

* metrics: `max_series` limits the series of the jobs only. The nodes, the datacenters and node pools, the quotas and the servers have a limit of their own, 160,000 series, with room for 10,000 nodes. `norca operator metrics-store status` shows it as `Cluster Series` and counts what did not fit in `Dropped Cluster Series`. A server logs a warning, at most once an hour, when it refuses new series. A region with thousands of nodes stores the history of all of them now, and its servers need the memory for it.

* metrics: The metrics store records again when the clock of a server was ahead for a while. Before, it dropped the metrics of the present until the time that the clock had shown, also after a restart, and nothing said so. The server now sets the times that lie in the future back, at its start and while it runs, and logs a warning. The clock of another server no longer matters for the time of a report either.

* metrics: The usage report of a node counts in the average of a task group, and for its scaling policy, with no more than the node can have measured of the allocations that it ran. Before, the number of measurements was taken as the node said it, and negative values were taken too, so one node could decide the average of a group. A value of the node itself that is not a finite number is left out.

* bus: An event that is larger than `bus.max_payload` is published without its payload, with the header `Norca-Omitted` and the size of the event in its place, and the events after it follow. Before, it held up the export of all events, the admin events too, and events were lost.

* bus: `bus.events.max_age` can be shorter than 2 minutes. A server with such an age started, and JetStream refused the streams, so no event was exported. An age below `100ms`, which JetStream never takes, is refused at the start.

* plugins: A plugin whose configuration schema or task schema lacks a part, such as a default without a value, gives an error. Before, it ended the agent. The error at the start of the agent names the plugin. A block without a name in a schema is an error too.

* exec, java: A task on cgroups v2 uses no swap above its memory limit, as on cgroups v1 and with the docker driver. Before, a machine with swap let it go on in swap without a limit.

* artifact: git does not read `~/.gitconfig` and `~/.config/git/config` of the user who runs the client (git 2.32 and later). Before, every git artifact failed when there was such a file and the kernel has landlock. Credentials, a proxy and other settings of git for artifacts belong in `/etc/gitconfig`.

* artifact: The download of an artifact over `http` or `https` does not read `~/.netrc` of the user who runs the client. Before, it failed when there was such a file and the kernel has landlock. Give the credentials in the `headers` of the artifact. With `set_environment_variables = "NETRC"` the file that the variable of the client names is read, when the isolation of the file system is off.

* artifact: A git repository without a `ref` can be downloaded into a directory that exists, such as the default destination `local/`. Before, the task failed with `empty string is not a valid pathspec`.

* artifact: The files of an artifact are in its destination only once the download is complete. Before, a failed download left its files there, and the next try could fail because of them. What is in the destination stays, and a file of the same name is replaced, also when only a part of an archive or repository (`//<directory>`) or a directory of an S3 bucket is downloaded. Before, these removed all files in the destination.

* artifact: The client writes an artifact through no link that leads out of the directories of the task, also on a kernel without landlock and with `disable_filesystem_isolation`. A link in the place of a file is replaced by the file.

* raw_exec: On cgroups v2 a task runs in the cgroup of its own name. Before, a task whose name begins with certain letters, such as `API`, ran in a cgroup of another name, and one whose name has only such letters, such as `STORE`, did not start.

* csi: A volume stays claimed until the client of the allocation that used it has unmounted it, or its node is down or removed. Before, the claim was released as soon as the allocation had to stop, or when the unmount failed, so another allocation could write to the volume while the first one still did.

* csi: The controller plugin detaches a volume from a node only when no other allocation has it mounted there. Before, an allocation that was stopping or whose unmount had failed was not counted.

* csi: The servers try a release that failed again by themselves, after one second at first and after one minute at most. Before, it waited for the next garbage collection of the volume claims.

* csi: The servers release the volumes of a node within seconds after it is down. Before, a volume for one writer stayed claimed until the next garbage collection of the volume claims, up to 5 minutes later and up to 10 for a new volume, and the replacement of the lost allocation waited as long.

* csi: A client that stops while it tries to unmount a volume no longer reports the volume as unmounted.

* csi: A volume that is registered again keeps its claims, also one that was made in the meantime.

* scheduler: A job is not placed on a CSI volume that does not allow its `access_mode` and `attachment_mode`, and the plan and the evaluation name the reason. The servers refuse such a claim too. Before, the job was placed and could use the volume in a mode that it was not registered for. A writer is not placed on another node than the reader of a volume of one node either.

* plan: `job plan` shows each change in a list whose entries have the same name or destination: artifacts of the same destination, service checks of the same name, upstreams and ingress services of the same name, and an equal block such as a constraint that is there once more. Before, it compared only the last of them, and the job was marked as edited without a field.

* plan: `job plan` shows another order of the artifacts of a task (`ArtifactOrder`), and each argument of a `change_script` by its place (`Args[0]`), so another order or an argument that is there twice is in the plan.

* connect: A change of the `meta`, the exposed paths, `disable_default_tcp_check` or the `mesh_gateway` mode of an upstream of a sidecar, which updates the allocation in place, reaches Consul. Before, the running allocations kept the old settings. After a start of the agent, services with a `connect` block are registered in Consul once more.

* acl: An update of a token that does not name its expiration time or TTL keeps it. Before, the token was valid for good after such an update.

* acl: Every update of a role, an auth method or a binding rule is written. Before, an update was dropped, with a success as the answer, when the joined texts of its fields were the same as before. The `Hash` of ACL policies, tokens, roles, auth methods and binding rules has another value now.

* acl: An auth method with two claims that have the same target in `ClaimMappings`, or in `ListClaimMappings`, is refused when it is written, and the error names them. Before, each login took the value of one of them at random.

* acl: An update of a binding rule keeps the selector and the description that it does not name. Before, it cleared them, and a rule without a selector matches every login. `PUT /v1/acl/binding-rule/:id?replace=true` (`ACLBindingRules.Replace` in the Go client) writes the rule as it is sent, so an empty field is cleared.

* acl: The type of a binding rule can be changed to `management`: the bind name of the old type is dropped. Before, the update was refused.

* acl: While the identity provider of an auth method does not answer, its logins share one request to it, which ends after 30 seconds, and a login fails with an error after one minute at most. Before, each login kept a connection of the server open until the provider answered. An answer of more than 1 MiB is refused.

* acl: The servers keep the keys of the provider of a JWT auth method for up to 5 minutes, and read them again at most every 5 seconds for a token of a key that they do not know. They ask the provider nothing for a login token that is no JSON Web Token. Before, every login made one or two requests. A change of the method takes effect at once.

* acl: A JWT auth method with OIDC discovery uses all certificates of `DiscoveryCaPem`. Before, it used the first only.

* cli: `acl binding-rule update` uses a flag that is given with an empty value, so `-selector ""` and `-description ""` clear the field.

* services: Two services of a group with a check of the same name and settings each have a check of their own. Before, only the check of the first one ran, and its result counted for both, in the deployment and in the catalog.

* services: A change of a check that updates the allocation in place, such as a new `header`, `body`, `tls_skip_verify`, `success_before_passing` or `failures_before_critical`, or a new `address` of its service, is used by the client at once. Before, the check ran on with its old settings until the allocation was replaced or the agent was started again. The last result stays until the check has run with its new settings.

* services: The `type` of a check may be written in capitals. Before, a check of the type `HTTP` was accepted and run as a TCP check, so it passed as soon as the port was open. A client fails a check whose type it does not know.

* client: An update of an allocation no longer ends the client when a result of a check without a running check was restored from its disk.

* agent: A write to the Raft log or to the client state on a full disk returns an error, and the agent goes on when there is space again. Before, it ended the agent, and the next start ended the same way. On Windows a write is on the disk when it is confirmed.

* servers: The Raft log is cut quickly after a restore that left a large gap in its indexes. Before, this took minutes.

* servers: Negative sizes in the `badger` configuration are refused, and so is a `value_log_file_size_mb` below 64 for a server or 16 for a client.

* servers: A snapshot that did not fit on the disk gives its space back at once.

* metrics: The metrics store loses no points when a server is killed or stopped, whatever it was writing. Before, points were lost after two crashes in a row and when a recovered partition was written to disk, and a crash between two steps of a write stored them twice. A power loss costs about the points of the last minute: the write-ahead log is synced to the disk once a minute.

* metrics: The metrics store goes on when its disk is full or cannot be written: the points stay in memory and are written once there is room again. Before, it wrote nothing until the server was started again. At most two partitions wait in memory beside the two that take points.

* metrics: A server whose metrics store cannot be opened starts without it, with an error in its log, and does its other work. Before, it did not start. Until the next start, `/v1/metrics/history`, `/v1/metrics/series` and `/v1/metrics/summary` answer with 503 on this server, and `norca operator metrics-store status` (`Error` in `/v1/operator/metrics-store`) names the reason. While such a server leads, a scaling check that needs the store (a `query_window` above `metrics_window`, or `source = "norca"`) fails and is handled by its `on_error`, instead of taking the last minutes for the whole window. A wrong `metrics_store` block still stops the start.

* metrics: A damaged or cut file of the metrics store no longer stops the server from starting. The file is renamed to `*.damaged`, with a warning, and the points in the other files are there.

* metrics: A query of the metrics store while points were written could miss points or change stored ones, and each query of a series that does not exist took memory for good. A label of 128 bytes or more was not found any more once it was on disk.

* servers: A heartbeat that reaches the leader in the moment in which it gives the node up gets an error, and the client sends another one after a second or two. Before, it could be answered with a new time while the node was marked `down`, so the node went on with its allocations for that time while they were replaced.

* controllers: A controller whose objects did not change for a while listed them and subscribed to the event stream without a pause, as fast as the servers answered, after a server started again, after a restore, or once the newer events of the topic had left the buffer. The `410 Gone` of `/v1/event/stream` with `exact=true` now names, in `X-Norca-Index`, the index up to which events may be missing. The controller subscribes anew without an index and lists once more when the subscription stands, and waits longer and longer when it is refused again. In the Go client the error is an `EventIndexGoneError`. After a restore, the stream also takes an index above the gap in the log at once.

* api: An escaped `/` (`%2F`) in the ID or the name of an object stays part of it in every request. Before, the agent read it as the end of the name, so a request for the release `web/rollback` or the volume `db/delete` was carried out as an action on `web` or `db`, and a job such as `db/services` could not be read or stopped. A job ID whose `/` is not escaped works as before.

* rigger: `rigger stack plan` shows the warnings of the servers, the lines of what changes in a job, and which changes the servers would refuse or did not check, and it exits with 1 when they would refuse one. Before, the client dropped these fields and the plan looked good. The types of the `api` module now have every field that the servers send of a plan, a revision and a module.

* backup: Keys of the Consul KV that are not UTF-8 are restored. Before, a backup changed them without a warning, and with one such key no key of the Consul KV could be restored. A backup that was made before this change still has the changed keys: make a new one.

* consul_compat: A key of the Consul KV that is too long for a request to NATS, about 3800 bytes with its namespace, its path and three bytes for each escaped character, is refused with status 400. Before, NATS closed the connection, and the KV answered with errors until the agent was started again. A connection that NATS has closed is now replaced by the next request.

* api: The path of a variable is escaped in every request, so a `#`, `?` or `%` in it stays part of the path. Before, the rest of the path was cut off or read as a parameter, and the call reached another variable. This is also true for `norca var`.

* secrets: The leader sets the built-in secret store up with one Raft entry when it is used for the first time. Before, it wrote four, one after the other: when the leader was lost in between, the store counted as initialized, but no server could ever unseal it, and the region had no secret store.

* keyring: A rewrap to `shares` begins when whoever asked for it confirms that the shares arrived; until then the seal of before stays in force, and the next rewrap replaces it. `norca operator keyring rewrap` confirms by itself once it has printed the shares. When it ends with an error or is stopped, run it again. Who calls the API sends the `RewrapID` of the answer to `PUT /v1/operator/keyring/rewrap/confirm`, with the same rights. `norca operator seal-status` shows a rewrap that waits, `Unconfirmed` in the API. Before, the rewrap could go on although nobody had got its shares, because the leader or the connection was lost: a new region answered `is in progress` to every further rewrap and never got a key, and a region with keys moved to the new shares and could not be unsealed any more once its servers restarted.

* server: A server that comes back with its data directory under a new name, such as a container or VM with a new host name and its old volume, stays in the Raft configuration. Before, the leader took it out because its old name had left or failed, often within a second and again at each look at the members, once a minute and after a change of the leader. The region then ran with fewer servers than it seemed to, down to the leader alone. When the address stayed the same, other servers could also lose the way to it, and answered with `No cluster leader` when it was the leader. When it fails under its new name, it stays too, as any other failed server does, until autopilot removes it, within `min_quorum` and with `cleanup_dead_servers`, or `norca server force-leave` does. The names in `norca operator raft list-peers` are those of the live servers.

* client: A session such as `alloc logs`, `alloc exec` or `alloc fs` no longer ends in the middle when the client talks to another server meanwhile and an earlier session went over the same connection: the client took the connection for an unused one and closed it after 5 minutes. A connection that failed is closed once its last session ends.

* client: With `state_store = "boltdb"`, a value whose write failed, such as on a full disk, is written when the client stores it again. Before, the second write was left out and reported as done, so the client could find an older state after a restart. The same happened to writes that shared a transaction with one that failed.

* telemetry: The export of the logs over OTLP uses no CPU while it waits for a collector that does not answer. Before, it kept a whole CPU busy as soon as more than a batch of lines waited. The OpenTelemetry modules are updated to 1.47.0.

* tls: After a reload of the TLS configuration, no connection to a server goes on with the old certificate, or without TLS, because it was being made at that moment.

* tls: A reload of the configuration (`SIGHUP`) applies a change of `verify_server_hostname`, `verify_https_client`, `tls_min_version`, `tls_cipher_suites` and `rpc_upgrade_mode`. Before, it was dropped without a word when nothing else in the `tls` block had changed, and the old setting stayed in force until a restart. The HTTP listener accepts connections all the time during the reload; a change of its settings closes the open HTTP connections, so running event streams and blocking queries end.

* http: With `verify_https_client`, a reload of the configuration checks the client certificate of each open HTTP connection again, with the new `ca_file` and `distrusted_ca_file`. A connection that would be refused now is closed, also one of an `exec` session; the others go on. Before, open connections stayed whatever the reload brought. A change of another `tls` setting closes the connections from before an earlier reload too.

* agent: A reload whose configuration can not be used, such as one with a certificate that does not match its key, changes nothing, and the error says why. Before, the certificate and the log level could already be the new ones.

* jobs: `count = 0` in a group of a `system` job gets a warning, in the answers of the API too: it counts as 1, as before, and the job runs on every suitable node. Before, nothing said so.

* rpc: A connection between two servers is free again when a streaming request that went through it has ended, such as logs, `alloc exec`, `monitor`, events or a snapshot. Before, it counted as in use for good: it was not closed when it was idle, and could stay open until the server stopped. When the connection was broken, streaming requests failed on it until another request replaced it; now the next one gets a new connection.

* rpc: A connection to a server that takes it and then stands still, such as a frozen process or a machine that swaps, fails after 10 seconds in the TLS handshake, as one that is not taken does. A client then starts with its other servers, a running one goes on with the next server, and the servers do so between each other, also for Raft. Before, the caller waited until that server went on: a client with it in its `servers` list did not start, and one that was connected to it stopped its heartbeats.

* server: A node gets the event `Node drain complete` once at the end of its drain, and none after the drain was canceled. When the last allocations of two jobs ended shortly after each other, some nodes got it twice.

* jobs: `norca job validate` and `norca job plan` refuse the `scaling` block of a `system` job, as `norca job run` does. So do the servers when a job is registered without the HTTP API.

* scheduler: When a running allocation above the count stands in for one of two lower indexes that wait, the lowest one gets the next free node, unless each allocation has a volume of its own. Before, the one that was lost last got it, and the lower index stayed missing.

* scheduler: A replacement of a lost allocation that waited for a node names the allocation that it replaces, as one that is placed at once does. Before, it had no previous allocation when a later evaluation placed it.

* scheduler: With `delay_function = "fibonacci"`, the delays after a run longer than `max_delay` are those of a new series from the first one on. Before, the second delay was the third one of the series, when the allocation had failed once or twice before the long run.

* scheduler: When a group with a volume for each allocation (`per_alloc`) has many volumes that no node with room reaches, by their topology, one evaluation places all allocations that fit. Before, it tried 50 of the others, and one that fits could wait for a later evaluation.

* scheduler: A job with a volume for each allocation (`per_alloc`) that waits for a CSI volume in use is evaluated when the volume is given back, also when another allocation of the group failed first for a reason that names no volume, as a topology or a plugin that is missing. Before, it waited until something else changed.

* scheduler: At an approval gate, a lost allocation that had no room for its replacement gets it when a node has room, also when the job was stopped and started again, or lost the group and got it again, before an evaluation ran. Before, one allocation was missing until the approval. When an evaluation did find the job stopped, nothing of it starts, also after many more versions.

* scheduler: At an approval gate, a lost allocation of an older version is replaced with the version that runs, when that was rolled out to its end. Before, after the group was scaled down and up again, the older version started once more.

* scheduler: The servers keep the version of a job that runs as long as later versions wait for the promotion of their canaries or for their approval, also when more of these are registered than `job_tracked_versions` allows, 6 by default. Before, that version was forgotten if it was never marked stable: a lost allocation of it was replaced with the newest version, without a promotion, and ran beside the new one when its client came back.

* scheduler: While the canaries of a version are not promoted, also after its deployment failed, each new allocation that is no canary has the newest version that was rolled out before it, whether a scaling added it or it replaces another one. Before, the version that nobody promoted was started in three cases: for what a scaling added to a group whose running version has no `update` block, after the deployment of the new one had failed; for a replacement, when the running version had lost its `update` block; and for a replacement, when the `update` block is that of the job and the deployment of the running version was garbage collected. And in a group without an `update` block, of which a part still ran an older version, a lost allocation of that part started that older version again.

* scheduler: After the rollout of a version failed that has no canaries, or whose canaries were promoted, an allocation that is lost, drained, preempted, rescheduled or added by a scaling gets the last version that served the task group, as after failed canaries. Before, it got the version that failed, so that version went on to spread to healthy places. An allocation of the failed deployment that fails is now replaced too, with the version that served, also with `norca job eval -force-reschedule`. Allocations that run are left as they are. The current version is used as before when no older one is known to have served. While the canaries of a later version wait, or have failed, the places do not get the version that failed before it either. `norca alloc move` and the rebalancer do not move the allocations of such a group until the next version of the job is registered, as after failed canaries. A new version or a revert goes to all places as before.

* core: After the rollout of a version with a higher count failed, a drain and the disruption budget go by the count of the version that serves, or by the places that are filled when these are more. Before, they went by the count of the failed version, which the scheduler does not fill, and a drain could wait until its deadline.

* core: The servers keep the version of a job that served as long as the rollouts of later versions fail, also when more of these are registered than `job_tracked_versions` allows. A failed deployment is not garbage collected while its version is the current one of the job, or while an allocation of its version runs. Before, once it was collected (after `deployment_gc_threshold`, or by `norca system gc`), the next evaluation of the job rolled the version that had failed out again. To try the same version again, change the job, a value in `meta` for example.

* scheduler: When the canaries of a version have failed, an allocation that had no room when the version before was rolled out is placed as soon as a node has room, with that version. Before, it stayed missing until the next version of the job was registered.

* scheduler: The allocations of a version without an `update` block do not become part of the deployment of the version before, neither new ones, when that still ran, nor those that are updated in place. That deployment is cancelled when it still runs, as before.

* scheduler: The placement score of a canary in a group that was scaled to 0 is a number. Before, it was minus infinity on a node that ran an allocation of the group.

* scheduler: While canaries wait for their promotion, a lost allocation is no longer replaced with a version that was rejected at its approval gate, or that still waited there when the next one came.

* scheduler: A failed allocation that has its replacement is stopped also when the servers refused that stop, because the plan had no room for something else on the same node. Before, it kept the desired status `run`: until the next evaluation after the end of the work in a batch job, for good in a service job.

* scheduler: With `interrupted = "fail"` in the `reschedule` block of a batch job, work that failed because of another task is tried again also when its own task restarted often before it was stopped. And work that ended with success in the `shutdown_delay` of its task counts as ended by itself, so that a `poststop` task that fails after it makes the allocation a failed one. Before, both counted as interrupted, and the work was not done again.

* scheduler: `norca job plan` of a system job whose new version has no room names as many updates as `max_parallel` allows at a time, as for a service job. The others are ignored until their turn. Before, it named one for each node without room.

* autoscaler: A node whose work failed and waits for its reschedule delay no longer counts as one without work when the servers look for a node that may go. The node stays when that work has no other place. The answer of `/v1/node/:node_id/drain/plan` names such allocations too.

* jobs: a job that a periodic job launched, or that was dispatched, keeps its parent when it is registered again, as "Start job" of the web UI does. It lost it, and with it the ACL policies that the parent asks for. A dispatched job that is sent without its payload data is refused, with what to do instead.

* api: a registration with `DryRunCapacity` and `PreserveCounts`, or with `ResetCounts`, tells which groups find no room for the counts that it stores. It told it for other counts.

* client: An allocation with `stop_after_client_disconnect` of which one task has failed is stopped in time while another task runs on, after a restart of the client for example. Before, the client took it for ended and no longer watched it.

* client: The time of `stop_after_client_disconnect` counts from the heartbeat that was due and did not get through, no longer from the last one that did. A client sends its heartbeats 10 to 20 seconds apart, and 200 to 400 seconds with 10,000 clients in the region. When the time was shorter than that, a client with nothing wrong stopped the allocation between two heartbeats, and it was placed again, over and over. A client that restarts while it is disconnected goes on with the count; it began again before. The next allocation starts after this one is stopped also when the last answers of the servers were lost, or when the client was back for a single heartbeat: a client that comes back after the servers can have given it up asks for its allocations before it counts anew. The servers find a node that is lost right after a heartbeat that was not due up to one interval later than before, and never later than twice the interval and `heartbeat_grace` after its last heartbeat.

* client: The stop of an allocation after `stop_after_client_disconnect` does not wait for the servers. Its services with `provider = "nomad"` were deleted there first, for the group and for each task before its kill, and each time the client waited 10 to 40 seconds for servers that it cannot reach, while the next allocation started. They are deleted in the background now, as is all else that the allocation asks from others before its tasks have ended.

* scheduler: The replacement of an allocation that was lost with `stop_after_client_disconnect` also waits for the `shutdown_delay` of the group and of its tasks, and for the sidecars, which stop after the other tasks. Before, it waited for the longest `kill_timeout` only.

* client: a client that starts again stops an allocation whose `stop_after_client_disconnect` is over. It logged `error stopping alloc` and forgot the allocation, while its task ran on.

* client: a new `stop_after_client_disconnect` also counts from the moment at which the client reconnects. When the job changed while the client was away, the old time held until the next update of the allocation.

* server: `norca system reconcile summaries` counts only the allocations that are still to be placed as queued. An allocation that waits for its disconnected client (`max_client_disconnect`) and one that only gets an update in place were counted too, until the next evaluation of the job. The leader counts them now and all servers store its numbers: each server ran the scheduler for itself, so two servers could store different numbers, and all other writes waited for it. The number of queued allocations is in `norca job status`, in the metrics and in what the autoscaler reads.

* scheduler: A canary that ended without a failure, for example because its client stopped it after `stop_after_client_disconnect`, is replaced. Before, the deployment waited for its promotion for good.

* client: A task that is restarted on request runs again also when the client restarts while it stops the task. Before, a task that answered the signal with exit code 0 counted as finished.

* scheduler: A task of a batch job that was restarted on request and killed before it ran again no longer counts as finished work.

* server: When the work of a batch allocation ended in the moment in which another allocation was placed for it, the other one is stopped, also when it was placed because the node was taken for lost or disconnected. The status that the client reported stays, such as `complete`. Before, it did the work again.

* server: After a change of the leader no sound node is marked as down in a region with more than about 7,250 clients. Such clients can be told to send their next heartbeat later than `failover_heartbeat_ttl` (5 minutes), and with 10,000 clients some of them, about 1.5 %, could be marked as `down` and their work placed anew. A new leader now waits as long as the previous one can have told a node to wait, and `heartbeat_grace`, but not less than `failover_heartbeat_ttl`: 5 minutes up to 7,250 clients, 6 minutes 50 seconds for 10,000 clients with the default settings. A `failover_heartbeat_ttl` below twice `min_heartbeat_ttl` plus `heartbeat_grace` has no effect

* server: A registration of a node that the servers cannot store, such as one with a secret ID that is no UUID, is answered with an error. Before, the client was told that it was registered, and the node was missing

* server: The garbage collection of nodes no longer stops when somebody purged one of them meanwhile. The other nodes are removed

* autoscaler: The ceiling that a quota sets for a batch job no longer counts finished allocations with an index above the count, nor those that their client stopped.

* scheduler: An allocation that its client stopped because `stop_after_client_disconnect` was over is placed again also when the client is back before the servers took its node for down. Before, a batch job lost the work without a message, and a service job ran one allocation less until something else happened to it.

* scheduler: When a service job has two allocations of one index and no index is free, the replacement of one of them keeps its name. Before, it got the name of the index 0, so that this one was there twice too.

* scheduler: When two clients with allocations of one deployment disconnect within 5 seconds of each other and the deployment ends after that, both allocations are replaced when the reschedule delay is over. Before, the second one was not replaced until `max_client_disconnect` was over.

* scheduler: Each index of a group of a batch job is decided for itself: its work is done, one allocation has it, or exactly one is placed for it. Before, the group was counted: when an allocation above the `count` had finished before the count went down and up again, an index below it was never placed, and its work was lost without a message. A replacement could also get the name of an index whose work was done, and did it again. When the count of a batch job goes down, the allocations with an index of `count` or above stop, and no other ones: one below it that failed is rescheduled as before.

* scheduler: `norca job plan` marks a changed task of a system job with `forces create/destroy update` also when a new constraint only stops the allocation on some of the nodes. Before, the numbers said `1 destroy` and the task `forces in-place update`.

* scheduler: `norca job plan` of a system job with `max_parallel` and the run that follows take the same nodes first. Each evaluation shuffled the nodes for itself, so with a new constraint the plan could show `1 destroy` and the run replace an allocation on another node. The first round of a new version now goes by the ID of the nodes; the next rounds still take them in a random order.

* client: The log files of a task are filled up to `max_file_size`. With much output the next file was opened a little early, for example after 992000 bytes of 1 MiB.

* scheduler: A change of a `device` block is seen also when the task has two of the same name. Before, only the last one was compared: a new `count` of the first restarted nothing, and `norca job plan` did not show it. The order of the blocks still does not count.

* scheduler: A new, renamed or removed `upstreams` block of a Consul Connect sidecar, or a new `local_bind_port` in it, places the group again. The tasks find an upstream by variables as `NORCA_UPSTREAM_ADDR_<name>`, which they get when they start. Before, the job was updated in place: the proxy listened on the new port, and the tasks called the old one. Other changes of an upstream need no restart, as before.

* client: A client no longer hangs when it gets an allocation with `stop_after_client_disconnect` at the moment at which it stops another one of that kind. Adding the allocation and the watcher waited for each other for ever, so the client started, changed and stopped nothing until it was restarted. The shutdown of a client does not wait for this watcher either.

* scheduler: A task that becomes the one of a Consul Connect `native` service, or stops to be, is placed again. Before, the job was updated in place, and the running task never got the token and the environment that such a service needs.

* scheduler: `norca job plan` marks a changed task with what the run does with it. `forces create/destroy update` and `forces in-place update` come from the comparison that the scheduler makes. Before, a new `kill_signal`, `shutdown_delay` or `affinity` was shown as a restart that did not happen, and a new constraint that the node does not meet as an update in place although the allocation was replaced. The tasks of a group restart together, so all changed ones have the same mark.

* server: `norca job plan` shows changes that were missing in its diff: the `restart`, `lifecycle`, `csi_plugin` and `volume_mount` blocks of a task, the `constraint` and `affinity` blocks of a `device`, `spread` blocks, the `datacenters` of a `service_lookup`, the `args` of a check, and with Consul Connect the tags, the `config` of an upstream and the two delays of the `sidecar_task`. A new `volume_mount` restarted the tasks, and the plan did not name it. The `restart` block is shown at a task only where it differs from that of its group.

* server: `norca job plan` treats an allocation of a disconnected client as the run does. It shows it as `ignore` while `max_client_disconnect` runs, or with its replacement; before, it showed that the allocation is destroyed and another one created.

* scheduler: A change of `sticky` or `migrate` of the `ephemeral_disk`, or of an `affinity` of a `device`, no longer restarts the tasks of a job. They say where the next allocation is placed and what it takes along, so the running one is updated in place, and its replacement follows the new value.

* client: The new `restart` block, `kill_timeout`, `kill_signal`, `max_files` and `max_file_size` of a job count for the tasks that run, without a restart. The allocations were updated in place and shown with the new version, but their tasks kept the values they had started with: a task that got a `kill_timeout` of 5 minutes was still killed after 5 seconds.

* scheduler: A change of the `lifecycle` of a task or of `leader` places the group again. Before, it was updated in place, and the tasks went on in the old order. When a main task became a `poststop` task, the scheduler also counted the resources of only one of the two for the node, while both ran: other jobs could be placed on resources in use.

* client: A new `stop_after_client_disconnect` of a group counts for the allocations that run, also when it is added or removed. They were updated in place, but the client kept the value it had read when it started them, until it was restarted itself.

* scheduler: `norca job plan` counts each allocation of a system or sysbatch job once, as what the evaluation does with it. A lost allocation counts as `destroy`, one that waits for its disconnected client as `ignore`; both were missing. With `max_parallel` the updates of the next rounds count as `ignore`, as for a service job; before, all of them were shown as `create/destroy update`. A finished allocation of a sysbatch job counts as `create` when it runs again and as `ignore` when it does not, not as an update.

* scheduler: `norca job plan` shows the right numbers for a system job whose new constraint leaves out nodes on which the job runs: their allocations count as `destroy`. Before, each was also taken off the number of the created ones, so that the plan showed `18446744073709551614 create`.

* autoscaler: `balance` of a node pool has no effect with the expanders `fill` and `priority`, which give the node groups an order and no shares. The pool bought nodes in one group by that order, and then the balance lowered another one, whose work moved. A pool also no longer goes without its balance for 6 hours after a group was raised again: whether the work of a group can move is checked before the group is lowered.

* autoscaler: Work that found no place on an empty node of a node group gets no other node there, whatever the reason was, for example a system job that leaves no room. This holds for all work that asks for the same, or for more of it, and it is kept while the group has no node. One node is tried again when the template of the group or a system job in its pool and datacenter changes: at once the first time, then at most once in an hour. The new field `status.noPlaceFor` of the `NodeGroup` object holds this. Before, each new job and each new version cost a node again.

* autoscaler: A node group whose nodes run nothing but system jobs is lowered to its minimum, whatever part of the nodes these jobs take. Before, their use counted as work, so the last node was always kept, and a group with a system job that takes 40 percent of each node was not lowered at all. With `utilization_below = 0` a group keeps its nodes. The headroom and the reserve of a group hold as before. A `sysbatch` allocation that still runs has until the `drain_deadline` of its node to end; with the selector `empty`, which drains no node, it keeps the group as it is.

* autoscaler: Blocked work of a job whose `spread` gives a datacenter 0 percent gets no node there while a node group of another datacenter can take it. Before, such a group was offered again as soon as the other datacenters had their shares.

* scheduler: A lost allocation with an index at or above `count` is not placed again under this index while a lower index is missing: the missing one gets the place.

* scheduler: When an allocation of a batch job is preempted or lost, the free place in the group goes to its index, and not to a lower index that failed and was stopped when the count went down.

* scheduler: An allocation whose client is disconnected and that has its replacement already gets no second one when its node is drained too. And one that was to migrate is marked lost when `max_client_disconnect` is over. Before, it was stopped but stayed unknown.

* server: When a client reports that a batch allocation did its work, and the servers had stopped it, preempted it or taken it for lost, the job is evaluated at once, so that the allocation that was placed for it stops. Before, this waited for the next change of the job.

* scheduler: The work of an instance of a batch job is done when any allocation of that index did it in the current version of the job, also when that allocation was preempted, drained or lost in the moment its task ended. A replacement that was placed already is stopped. Before, both counted, and an allocation of another index could be stopped for them and never be placed again, so its work was lost.

* autoscaler: An allocation of a batch job that finished and was preempted before the servers knew counts for the group when a quota limits a scale up. Before, the count was capped lower than the quota allows, by one for each such allocation.

* client: A task that was being killed when the client restarted is reported as killed, also when it exits with code 0, and is not started again. Before, a batch allocation that was stopped during a restart of the client counted as finished, and its work was lost.

* autoscaler: Nodes for blocked work are added where the scheduler wants it also when a `spread` has a target of 0 percent. With no other target than that one, no datacenter was wanted. And a datacenter with 0 percent still got nodes when the job has another `spread`.

* autoscaler: Blocked work gets a node when a system job cannot run on the nodes of the group, because they lack its device, network or host volume. The room of the system job was taken off, and the work was held to be too large for a node for ever. No node is added for work whose host volume the nodes of a group do not have.

* autoscaler: A new version of a job whose work the last nodes did not help gets one node first, and more when that one takes an allocation. It got all the nodes again with each version, for example while the driver of the nodes was broken.

* autoscaler: The use of a node group is right while a node joins or goes. It was the mean number of nodes times the mean of their use, which is too much then. With `reserve_datacenter_loss` another group of the pool got a node for this, and with `scale_down` the groups went down and up for hours.

* scheduler: A group without `spread`, `affinity` or preferred rules scores as few nodes as it does alone when it is placed after a group that has one. Before, it scored at least 100, which is slower.

* scheduler: The targets of a `spread` that take 100 percent leave nothing for other values, whatever they are. With some, as `1`, `5` and `94`, rounding left a tiny rest, and the score of the other values was `-500000000000000` and not `-1`.

* scheduler: When an evaluation places an earlier version of a job beside the current one, as for a canary deployment that lost an instance, a `spread` that only the earlier version has no longer applies to the current one.

* scheduler: With preemption, the priority of the allocations that would be stopped decides between nodes too: of two nodes that are about as full, the one that loses the work of lower priority is taken. The score `preemption` was made for priorities around 2000, so it was `0.9999` for every priority from 1 to 100. It is `0.87` for one allocation of priority 10, `0.49` for 50 and `0.18` for 80 now.

* scheduler: A job of the same ID in another namespace no longer counts as the same job when instances are kept apart. A job `db` avoided the nodes on which the `db` of another namespace runs, against its own `affinity` for them too.

* scheduler: Instances that move together are spread over the free nodes. When a drain or the rebalancer keeps them in their datacenter, or when the node of a sticky disk could not take them, each of them chose from the same few nodes of the list: 40 instances went to 10 of 100 free nodes, up to 6 on one, instead of 40.

* scheduler: Large groups with a `spread` are placed faster. The time grew with the third power of the count when the attribute has another value on each node, as `${node.unique.id}`: one evaluation of 800 instances on 1000 nodes took 35 seconds of a scheduler worker, and takes 6 now. How often each value is used is counted once for each instance, and not for each node that is scored.

* scheduler: A `spread` whose only target has `percent = 0` keeps the instances away from that value. Before, all values had the same score, and the instances were placed as if the target was not there.

* scheduler: When the job and a group have a `spread` over the same attribute, both count, each by its `weight`. Before, the one of the job replaced that of the group: a group with 80 and 20 percent was placed 5 and 5 when the job had an even spread, also with a weight of `1` against `100`.

* scheduler: An even `spread` (one without `target`) has a score from `-1` to `1`, uses its `weight`, and prefers a value without any instance, such as a new datacenter: with one `spread`, bin packing alone does not outweigh that, but an `affinity` can. Before, the score had no limit, `19` for 1 instance beside 20, so one uneven spread decided alone over affinities and all other spreads, and a new datacenter got nothing until the others were even. Datacenters that are down or not eligible no longer make the others uneven, and full ones rarely do: after the loss of one of three, all 20 instances to replace went to the fuller one of the two others. As the score is limited, the fuller of two datacenters can still get more instances than the other when several more are full or excluded by a constraint, each with a different number. The weight had no effect. `-1`, the score of a node without the attribute, or with a value that no target names while the targets take 100 percent, is multiplied by the part of the weight too. The rebalancer compares these scores with `max_score_loss`: giving up a rack without another instance of the group costs `1` now, not `2`, and no move costs more than `2` for its even spreads.

* scheduler: A `spread` with targets counts as much for each group of a job. The weight of a spread was divided by the weights of all groups placed before it in the same evaluation, so with eight equal groups the spread of the last one had an eighth of its effect, and bin packing could put the whole group into one datacenter.

* scheduler: The `spread` of a job no longer puts its instances on a few nodes, and a failed allocation is not placed again on the node it failed on while there is another one. The score of a node is the mean of its scores, and a penalty, for an instance of the group on the node or for a failure there, was one score more: when the others were below 0, as with an even spread, the penalty made the mean higher. 30 instances with a `spread` over one datacenter ran on one of 60 empty nodes. A penalty now always lowers the score, and a spread whose values are even scores `0` and not `-1`. The final scores that `norca alloc status -verbose` shows change for jobs with a spread and for nodes with two penalties.

* scheduler: A deployment ends when an allocation that a scale up added has the place of one that was lost, after the group was scaled up and down again while it ran. Before, it waited for the missing one until its progress deadline.

* scheduler: When a batch allocation finished its work although its node was seen as down, or `max_client_disconnect` was over, the next evaluation of the job stops the replacement. Before, the replacement did the work again.

* scheduler: A batch allocation whose client was disconnected stops when the client is back and its replacement has done the work already. Before, it went on, and the work was done twice.

* scheduler: When a scale up began another deployment of a version that was promoted before, the replacement of a lost allocation of an older version belongs to the deployment that runs. Before, that deployment waited for one allocation too many until its progress deadline.

* scheduler: While a version of a job waits for its approval, an allocation whose client was disconnected and is back on a draining node moves to another node. Before, it was stopped, and its replacement waited for the approval.

* scheduler: While a version of a job waits for its approval, a failed allocation is not started again when the version that runs has no place for it: the group was scaled down, or enough others run.

* scheduler: After a run longer than `max_delay` the reschedule delays start at `delay` again also for an allocation whose client was disconnected (`max_client_disconnect`). Before, the end of the run was read from the last event of its tasks, not from the disconnect, so its replacement could wait for the longest delay.

* scheduler: An allocation that was preempted is replaced also while a deployment of its job is paused, waits for the promotion of its canaries or waits for its approval, like a lost one. Before, the group ran with one allocation too few until the deployment went on.

* scheduler: An allocation that is lost while the deployment of its job is paused or has failed is replaced also when another one of the group already waits for its replacement. Before, only one of the two was placed, and the group had one allocation too few until the deployment went on or a new version came.

* scheduler: An allocation of a running deployment that was healthy and fails later is rescheduled as its `reschedule` block says, also a canary. Before, nothing rescheduled it: the deployment succeeded with one allocation too few, or a deployment that waited for the promotion of the canary failed at its progress deadline. The deployment succeeds only when the replacement is healthy, until then the failed allocation takes a place of `max_parallel`, and when no attempt is left the deployment fails.

* scheduler: The work of a batch job is done again when a node drain, `norca alloc stop`, a move, a lost node or a lower count stopped its allocation before the end and no node had room for the replacement. Before, such an allocation counted as done as soon as its client reported the killed tasks, so its work was lost. Only an allocation whose main tasks ended with exit code 0 before they were killed counts as done.

* scheduler: An allocation of a batch job that finished its work just before it was preempted is not run again.

* scheduler: A deployment ends when all its allocations are healthy also when the last change of the job was a placement that a scale up had added. Before, it could stay `running`, because nothing evaluated the job after that placement.

* scheduler: After a change of the `reschedule` block of a job the next delay is at least the new `delay`. Before, with the functions `exponential` and `fibonacci` it was calculated from the delays of the old block only, so it could be shorter.

* scheduler: While a version of a job waits for its approval, an allocation whose client comes back is stopped when the version that runs has its count without it. Before, both it and the one that had been placed for it ran until the approval when the count had gone down and up again while the client was away.

* scheduler: A failed allocation whose group was removed, or scaled down to 0, is not started again when the next version of the job waits for its approval. Before, it was when that version came before the servers had handled the removal.

* scheduler: While a version of a job waits for its approval, no more allocations run than the version that runs has. Before, a lost allocation that had found no room was placed again above that count when the version that waits has a higher one.

* scheduler: After a scale down, an allocation whose client is disconnected no longer keeps the place of one that is lost: the lost one is replaced at once. Before, the group ran one allocation short until `max_client_disconnect` was over. A disconnected allocation that got no replacement because the count was reached, or because the deployment was running, now gets one when the group has a place for it and its reschedule delay is over.

* scheduler: When a `batch` job is scaled down, an allocation that ended with an index above the new count no longer has a place in the group. Before, one that worked was stopped in its place: with 3 to 2 and `web[2]` complete, `web[1]` stopped with its work unfinished. The allocations that the lower count had stopped counted in the same way, so that a later evaluation of the job stopped more, and a lost allocation was not replaced.

* scheduler: A job that asks for `cores` can preempt allocations of a lower priority that have them. Before, the node was refused.

* scheduler: `regexp`, `<`, `<=`, `>` and `>=` in a constraint on `${device.ids}` compare each device ID with the value. Before, the two sides were swapped, and `regexp` matched no device.

* scheduler: Preemption spreads the allocations that it stops over several groups of the same priority, by the `max_parallel` of their `migrate` block. A service job has one with the default of 1; a group without the block gets no penalty. Those of the same node and those of the other nodes of the evaluation count. This holds for CPU, memory and disk, for bandwidth and for reserved cores; the choice for static ports and for devices does not look at the count. Before, the choice was made for each node by itself: the plan kept a preempted allocation without its task group, so the count over the nodes was always 0, and a job that needed room on many nodes could stop every allocation of one small group while other groups lost none. It stays a preference and never keeps a job waiting. More work can be stopped in all than before, since a larger allocation of another group can go instead of one more small one.

* scheduler: The time to place a system job that preempts allocations on many nodes grows with the number of nodes. Before, it grew with its square, because each node counted the preemptions of all others.

* scheduler: Preemption for a group that needs several things, such as a port, a device and CPU, stops only the allocations that it needs for all of them together.

* scheduler: Preemption for static ports finds the holder of a port also when it has the port as a dynamic one, on one of several addresses, or by the network of a task, and looks at the right host network. Before, a node was refused in these cases, or an allocation was listed twice among the preempted ones.

* scheduler: Preemption first takes allocations that are being stopped already and only wait for their client. Before, a running allocation could be stopped for room that was about to be free.

* scheduler: Preemption for devices stops only as many allocations as the free devices leave open, and counts only devices that the request can use. With `mixed_models` the free devices of all models count. Before, an allocation could be stopped for nothing, and a node was refused when the chosen one had a broken device or one that a constraint on `${device.ids}` excludes.

* scheduler: Preemption for CPU, memory and disk stops no allocation that could stay. Before, a small allocation of a low priority was stopped too, although a larger one that had to go gave enough room alone.

* csi: A node gets no more volumes than its plugin allows (`MaxVolumes`), and is no longer refused while it has room. The scheduler counts each volume of the node, of the plan and of the new allocation once, with the index of a `per_alloc` volume. Before, two volumes of one group or two allocations of one plan could go past the limit, and at the limit a node was refused also for a volume that it had, for an update of the job that uses it, and because of finished batch allocations.

* csi: A `read_only` request is not placed while a volume with a single-node access mode has the claim of another job, and waits until the claim is released. Before, it was placed, and the claim failed on the client.

* csi: The list of the volumes of a node (`GET /v1/volumes?node_id=`) has the `per_alloc` volumes too. Before, one `per_alloc` volume could also hide others in the list.

* scheduler: A node whose driver is not healthy, or that lacks a `host_network` or a CNI network, no longer decides for the other nodes of its computed class. Before, a job could stay blocked although other nodes of the class were free, or be placed on the node with the broken driver, and it did not wake when the driver was healthy again. A change that is made in place, such as of the `restart` block, stays in place while the driver of its node is not healthy.

* scheduler: A system job is placed on a node when the node reports a host network or a CNI network that the job needs. Before, nothing looked at the node again for it.

* scaling: A node group whose nodes lack a network of a waiting task group is not grown for it, also when other nodes of the same computed class have the network.

* scheduler: A job with reserved cores that its quota does not take on the nodes there are is placed when a slower node comes while the scheduler works on the job, or around a change of the leader. Before, it could wait until something else changed.

* scheduler: The evaluation with the highest priority goes first, also when others of its type, or a job with the same ID in another namespace, have a lower one. Before, evaluations of a lower priority of another job type often went first.

* scheduler: A job that waits for room is placed by preemption when a running job gets a lower priority by an update in place. Before, it waited until something else changed.

* metrics: `norca.server.blocked_evals.cpu` and `.memory` count each task group for the datacenters and node classes that it could not be placed on. Before, each of them had the sum of all groups of the job.

* scheduler: A job that waits for room, for its quota or by a `separate` rule is placed when the servers end the allocation in its way: when a client starts anew without its state, and after a restore of the state. Before, it could wait until something else changed.

* scheduler: A job that waits for a CSI volume whose plugin has no healthy controller is placed when a controller is healthy again, also when the controller runs on a node that the job cannot use. Before, it waited until something else changed.

* scheduler: A job that no node could take because a network policy with `enforcement = "required"` selected it is placed when the policy is deleted or changed. Before, it waited until it was evaluated for another reason.

* scheduler: A job that waits for room is placed also when the room comes around a change of the leader or while the evaluation broker is paused: a node that registers, changes, or is ready or eligible again, an allocation that ends, a CSI volume that is registered, or a quota that is raised or freed. Before, it waited until something else changed.

* scheduler: An allocation whose volume (`per_alloc`) can be used is placed at once also in a group of which more than 50 other volumes are in use, take no work, or have no healthy plugin. Before, its turn could come with a later evaluation only.

* scheduler: The replacement of an allocation is marked lost at once when it is stopped because the client of the first allocation is back, or that one had finished its batch work, while the client of the replacement is down. Before, it showed as running until the next evaluation of the job.

* cli: `norca job restart -reschedule` of a `system` job stops nothing when the token may not evaluate the job, which takes the `submit-job` capability. Before, it stopped the first allocation and then ended with an error, and the node stayed without one until the next evaluation of the job.

* autoscaler: An allocation of a batch job that finished while its client was away counts for the group when a quota limits a scale up. Before, the count was capped lower than the quota allows, by one for each such allocation.

* csi: The release of a volume with an index (`per_alloc`) wakes the job that waits for it also when another allocation of the group failed first, for a volume that is missing or in use. Before, the allocation waited until something else changed.

* scheduler: A job that waits for a neighbour by a `colocate` or `separate` rule, for preemption to be turned on, or for the end of memory oversubscription is placed also when that happens around a change of the leader or while the evaluation broker is paused. Before, it waited until something else changed.

* scheduler: An allocation that is placed on a node in the moment in which the node gets ineligible or starts to drain is moved to another node. One of a system job stays where the node keeps its system jobs. Before, all of them ran there, and a drained node was not empty.

* drain: A drain without a deadline ends also when the last allocation of the node was placed there in the moment in which the drain started. Before, the node drained on after the end of that allocation.

* jobs: An instance of a periodic or parameterized job runs also when the job is purged at the moment of the launch. Before, the instance stayed `pending` for ever.

* scheduler: Fixed an allocation that was evicted for one with a higher priority and ran on: an update of its job that was planned at the same time took the eviction back.

* scheduler: The leader checks an allocation again on a node that changed after the scheduler had looked at it: its drivers, host volumes and networks, the constraints, the node pool and the datacenter. Before, the allocation was placed and failed on its client, or ran on a node that its constraints exclude.

* jobs: Fixed `norca job periodic force` in the second of another launch of the job: it registered that instance again instead of a new one. The ID of the new instance has the next free second.

* jobs: Fixed a periodic job that was launched once more, or was launched as it was before, when it was stopped or changed in the moment of a launch. A changed one could stay in its old version until its next registration.

* jobs: Fixed `prohibit_overlap` of a periodic job: the next instance no longer starts beside one that was stopped and whose tasks still run, up to their `kill_timeout`.

* jobs: Fixed a new leader that launched periodic jobs that had missed no launch: one that was just started again after a stop, one whose schedule was just changed, and one whose launch was skipped by `prohibit_overlap`. The job ran at a time that is not in its schedule. A skipped launch publishes the event `PeriodicLaunchSkipped` of the topic `Job`, with the job and the time of the launch.

* jobs: Fixed a first launch of a periodic job that was forgotten: a server that started again noted the time of its start as that of the registration, and as the leader it did not make up for a launch that was missed before.

* jobs: A periodic job is refused when one of its cron expressions cannot be launched, such as `0 0 * 12-1 *` with the months from December to January, and `norca job run` warns about one that has no launch in the future, such as `0 0 31 2 *`. Before, the first was stored, the command failed, the job was never launched, and the servers differed in their state.

* jobs: Fixed a periodic job with several `crons` that was not launched any more once one of them had no further launch, such as one for a year that is over. The others go on, and `norca job run` and `norca job status` show their next launch.

* cli: `norca job run` and `norca job status` say that a periodic job has no launch in the future. Before, they printed an empty time, "-2562047h47m16s from now".

* scheduler: Fixed two jobs that got a CSI volume with room for one of them. An allocation counts for the access mode of its volumes from its placement on; before, it did only when its client had claimed them, and the second allocation stayed pending. The job that waits is placed when the allocation in its way ends, also when it never claimed the volume.

* scheduler: A server that loses the leadership and gets it back at once no longer checks placements with two plan appliers, which could give the room of a node away twice.

* scheduler: An allocation that is placed on a node in the moment in which the node goes down is replaced on another node at once. Before, it stayed `pending` on the node until something else evaluated its job, or until the node was back.

* scheduler: An evaluation whose placements the leader refused, because another evaluation took the room, now plans again on a state that has the placements of the other. Before, it could make the same plan again until its attempts were used up, and was then blocked although there was room elsewhere.

* scheduler: When the servers refuse to store the placements of an evaluation, because the evaluation was deleted in between, the evaluation fails and is tried again. Before, the scheduler took the placements as done, and room that they would have made could be given to others.

* scheduler: Two jobs that are placed at the same time no longer get more CPU, memory, ports, cores or devices of a node than it has, nor more than their quota, when other writes to the servers are in progress. The leader checked the second placement on a state in which the first one was missing.

* scheduler: While a new version of a job with a lower count waits for its approval, an allocation whose client is disconnected is replaced with the version that runs, as a failed or lost one is. Before, the running version was one allocation short until the approval or until the client was back.

* scheduler: An allocation of a `system` or `sysbatch` job whose client is disconnected is marked lost when `max_client_disconnect` of its group is over. Before, it stayed `unknown` until something else evaluated the job, or until the node was marked down, which waits for the longest `max_client_disconnect` on the node.

* scheduler: The replacement of an allocation whose client is disconnected no longer gets an index above the count of the group. This happened when the group was scaled down and up again while the client was away: `web[3]` ran with a count of 1.

* scheduler: An allocation whose client is disconnected is marked lost and replaced when `max_client_disconnect` is over, also when a new version of the job changed that time while the client was away. The new time counts from the disconnection. Before, with a longer time the allocation stayed `unknown` until something else evaluated the job, and with a shorter one until the old time was over. The same could happen without a new version, when two allocations had times less than 5 seconds apart.

* jobs: A job that asks for a `device` with `count = 0` is refused. Before, it was accepted and waited forever, as no node satisfies it.

* scheduler: The score of a node on which allocations are preempted no longer counts what they use. Such a node got a better score by bin packing than an equal one without a preemption.

* scheduler: With preemption, a placement failure names the reason also for the nodes on which no allocation can be stopped for a port or a device. Before, such a node was counted as evaluated only.

* client: The MHz of the cores in `reserved.cores` are reserved with them and are no longer offered to tasks. The larger of them and `reserved.cpu` counts, not the sum, and the node reports it as its reserved CPU. A node with `reserved.cores` offers less than before. What runs there stays, also when it is changed in place, but new work can go elsewhere. The MHz are taken off on every system. Tasks without `cores` are kept off these cores on Linux only. A task that had one of them for itself before keeps it. Only when no other core is left do the tasks without `cores` run on them.

* client: An allocation that is stopped before its task has started, for example while it waits for a service, ends at once. While an artifact is downloaded, it ends with the download. Before, the client waited 4 seconds for output that could not come, and the replacement waited with it.

* servers: What a stopped allocation has on its node (CPU, memory, ports, cores, devices) is free for others when its client has reported that it ended. The scheduler counted like that already; the check of the leader counted it as free at the stop, so a new task could be placed on the port or in the memory of one that still ran. A replacement in the same plan waits for the end on the client, as before. A quota is free at the stop, as before.

* metrics: The allocated CPU, memory and disk of the cluster and of a node group count a stopped allocation until its client reports the end, like the scheduler does. Before, it was left out at the stop. A stopped allocation and its replacement both count until then, for each node at most what the node offers.

* scheduler: A placement failure names the reason for a node that has no value for the `host_network` of a port, such as `${meta.network}`. Before, only the log of the servers had it.

* scheduler: A change of a job that is made in place, such as its `restart` block, stays in place on a node that has less than its allocations use, or that lost the device or the core of the allocation. Before, the allocation of a `system` job was stopped without a replacement, and a `service` job stayed on its earlier version. The constraints of the job are still checked.

* scheduler: During a deployment that changes the constraints of a job, a lost allocation of the earlier version is replaced on the nodes that the earlier version can use. Before, a node class that the new version cannot use was left out for both. While none of them has room, the evaluation waits for the nodes that any of the waiting versions can use.

* scheduler: A port that is added to `reserved_ports` of a client while an allocation has it no longer stops other work on the node. Before, a change of any other job there that is made in place, such as its `restart` block, stopped the allocation of a `system` job without a replacement, and a `service` job stayed on its earlier version. The same held for two running allocations with one port, one core or one device. New allocations still get none of them.

* autoscaler: A node group that was given up for blocked work is tried again after its template changed also while empty nodes of the old template are there. The scale went from 0 to 1 and back for ever: each raise kept the last old node, no new one joined, and the work waited also when the template was repaired. The last old node now leaves first.

* autoscaler: The condition `ScaleDownHeld` of a node group ends when the group is set to `enforce = false`. It stayed `True` although a dry run is not lowered.

* autoscaler: A `spread` on `${node.datacenter}` whose targets sum up to less than 100 percent wants the rest in the datacenters without a target, as the scheduler counts it. Node scaling gave them no share, so a node could be added elsewhere than the work goes first.

* autoscaler: The room that `max_nodes` and `max_step` leave in a pool goes to the blocked work of all its node groups before the headroom and the reserve of any. The groups were served in the order of their names.

* autoscaler: When blocked work waits because one node group was given up for it and the others are at their maximum, the event and the reason in the capacity report name the group that was given up too.

* autoscaler: Whether the work of a node has another place is checked at most once in `unneeded_for` for a group, also for node groups with `enforce = false` that would be lowered for the balance of their pool, and while the rate limit or the oscillation guard holds the scale. It was checked at every look.

* autoscaler: A deployment that failed with canaries that were not promoted no longer keeps the nodes of a group. The place of its work is looked for with the version of the job that the scheduler moves, the one before the canaries.

* autoscaler: A node group that was given up for blocked work, because the nodes that joined did not help it, is tried again with one node when its `node` block, provider, class or `rolling.generation` changes. A group with a repaired image stayed given up before, when the scale down had taken its nodes away.

* autoscaler: One allocation without another place no longer keeps a whole node group from shrinking. The autoscaler checks some nodes of the group and writes those whose work has another place to `status.scaleDownNodes`, and the operator of the node groups takes one of them. This needs an operator that names `scaleDownNodes` in `status.supports`; with another one only the node with the fewest allocations is checked, as before. When no node may go the scale is not lowered, and the condition `ScaleDownHeld` of the group says why. The condition and the event name no node, allocation or job, as who reads node groups may have no right to read those; the log of the leader names them. The same holds for a group above the maximum of its `schedule` window.

* autoscaler: A node group with `enforce = false` takes no part of the reserve for the loss of a datacenter from the enforced groups of its pool, and its state does not end their reserve. It does not count in the shares of the balance either.

* autoscaler: Node scaling counts the spreads on `${node.datacenter}` of a job and of its task group both, by their weights, as the scheduler does. It took that of the group alone, so nodes could be added in another datacenter than the one the work goes to first.

* autoscaler: A node group whose status and spec do not say the disk of a node grows for blocked work. Its disk counted as 0 MB, so no allocation fitted. A warning in the log and in the event log of the group names it once.

* autoscaler: The limit of a `distinct_property` constraint on the datacenter or the node pool is shared by the node groups with the same value, and the limit of a job by its task groups. Each group got nodes for the whole limit.

* autoscaler: Blocked work is packed by the largest share of a node that an allocation takes, with its reserved cores and its disk. Work with reserved cores counted as small, came last, and got nodes that the other work left no use for.

* autoscaler: Allocations of different jobs that each need a node of their own (`distinct_hosts`, a static port) share the new nodes, when their jobs and ports differ. Four such jobs of three allocations got nine nodes, and three are enough. A `distinct_hosts` constraint with the value `false` asks for no node of its own. Work whose static port a `system` job has on each node gets no node.

* autoscaler: Blocked work of a job that may use several node pools goes to a node group whose pool has room below its `max_nodes`. A part of it was given to the group of a full pool at each look, and waited.

* autoscaler: A node group with `enforce = false`, the default of a new one, takes no work, no turn of the scale down and no part of `max_step` and `max_nodes` from the enforced groups of its pool. Blocked work went to it at each look and got no node. It reports what it would do if it were enforced.

* autoscaler: A node group whose headroom or reserve is there exactly asks for no further node. By a rounding error one free node could read as a little less than one, so a node was added, and with a `scale_down` block removed again.

* servers: A node whose heartbeat is missing is marked down also when the first try to write it fails, for example while the servers have no majority. The leader tries again every 10 to 20 seconds. Before, the node looked ready until the next change of the leader, and its allocations were not replaced.

* server: An allocation with `stop_after_client_disconnect` is not marked lost when its client came back before the plan of the scheduler is applied. The client counts the time anew then, while the servers counted from the plan on: when the client was cut off again right away, the next allocation started before this one was stopped. The scheduler looks at the job again, and the rest of the plan is applied.

* server: When an update in place makes `stop_after_client_disconnect`, `kill_timeout` or `shutdown_delay` shorter, or removes the first, the servers wait for the times of before until the client has said that it has the update. A client that is cut off stops the allocation with the times it knows. Before, the servers counted the new ones at once, and the next allocation started up to the difference too early.

* scheduler: With `stop_after_client_disconnect` nothing takes the place of an allocation that the servers stop until its client reports the end, or until the node is lost and the time is over. Before, a drain, a move, a preemption or a destructive update placed the next one at once, and when the client was cut off and not found lost yet, two ran for up to that time. Such an update, drain or move now takes as long as the allocation needs to stop, and during it the group has one allocation less. An update stops an allocation only when the new version has a node. Canaries still run beside the others.

* autoscaler: A check of a node group on the capacity of the cluster (`cluster.cpu_allocated` and the other shares) counts the nodes that joined within its query window. The mean of the window did not show them yet, so the check asked for them once more when the cooldown was over just then.

* autoscaler: `reserve_datacenter_loss` and `headroom_percent` are bought once, whatever time a node takes to join. A node that had just joined was not counted as on its way any more, and not in the free capacity yet, which is a mean of the last 2 minutes. When the cooldown of the group ended just then, as with nodes that take about 4 minutes or more to join, the same nodes were bought again.

* autoscaler: The balance of a node pool takes no node from a group that needs it for its headroom or its reserve for the loss of a datacenter. Such a node was removed and asked for again after the cooldown, once for each node that the other group had too many.

* autoscaler: A node group is not grown for a task group whose constraints its nodes do not meet, also when another task group of the same job can run on them. The scheduler answers for a whole job whether a class of nodes is eligible, so a group of arm64 nodes grew for the amd64 part of a job.

* autoscaler: The room that `system` jobs take of each node is counted when nodes are added for blocked work. An allocation of 3800 MHz on nodes of 4000 MHz with a system job of 500 MHz got a node each time it could not run on, and work that shares nodes got too few. The event `ScalingNodeAllocationTooLarge` names the room beside the system jobs.

* autoscaler: A node group with a `scale_down` block is no longer lowered when the work of the node that would go has no other place by the checks of the scheduler, such as for a static port, a device, the disk or a constraint. Only the use of CPU and memory was looked at: the node was drained, its work was blocked, and the group was raised for it again, every 20 minutes. This holds for the balance of the pool too. An event `ScalingNodeBlocked` with the direction `down` names the allocation. A lower maximum of a schedule window lowers the group as before.

* autoscaler: The scale of a node group no longer climbs to its maximum while its provider has no machines (a quota, no capacity in the zone) or its operator does not run. Nodes that were asked for and not made count as on their way now. Before, each look asked for the same nodes again, and all of them were made once the provider could. After two minutes another node group that can take the work gets it, and what the refused group asked for and nothing needs any more is taken back. A scale that a person set is not lowered. A new event says which node group waits for nodes, and why.

* autoscaler: Blocked work that needs several node groups, or more nodes than one, gets them. When the nodes that a node group was raised for joined and the work was still blocked two minutes later, no group was grown for it until its job changed: also when other work had taken the nodes, when a second group had nodes it can run on, when a part of it was placed, or when the maximum of the group was raised. Now only the group whose new nodes stay without work is given up for it. The next group is tried with one node first, and a higher `max` of the group or `max_nodes` of the pool tries it again. Only the nodes that were added for the work say whether more of them help: an allocation of it that is placed on an older node, after a crash for example, brings no new nodes. What was given up is kept in the status of the node group (`raisedFor`), so a new leader does not add the same nodes again.

* autoscaler: Blocked work that asks for devices gets as many nodes as its devices need. The devices of a node were not counted, so for allocations that each take the only GPU of a node one node was added for several of them.

* autoscaler: A blocked `sysbatch` job no longer asks for more nodes, as a `system` job does not: a new node gets an allocation of its own, and the full nodes stay full. It does not count in the `norca.cluster.blocked_*` metrics any more.

* cli: `norca job restart -reschedule` of a system job that cannot run on one of its nodes now goes on when the allocation of another node is replaced. Before, it took the failure of the first node for that of the replacement and stopped. It also waits until the stopped allocation has ended: while that still has its static port or its device, no replacement can be placed.

* cli: `norca job restart -reschedule` ends with an error when the job is stopped while the command waits for a replacement, and when the node of a system job takes no work any more or the job does not run there. Before, it waited for ever.

* cli: `norca job restart` no longer skips an allocation whose client was away and came back, also when it failed after that. Before, it took the allocation for replaced. With `-reschedule` it waits for the new replacement, not for the one that was stopped at the return.

* scheduler: A system job with reserved `cores` that a quota keeps off a node waits for the quota, as one without `cores` does. Before, it was shown as complete and was not tried again when the quota had room.

* scheduler: A system or sysbatch job that finds no room on several nodes gets one blocked evaluation, with the failures on all of them. Before, it had one for each task group, with the failure on the first node only, and room on a node could go unnoticed when another group of the job is kept off nodes of the same class by a constraint.

* scheduler: The MHz of reserved cores (`cores`) count for the whole life of an allocation, on the node and in the quota, as the client holds the cores that long. Before, the cores of a `prestart` or `poststop` task could count nothing, and a node or a quota took too much. A group with such tasks can need more room than before

* servers: An allocation with reserved cores is not placed on a node that reports none any more

* scheduler: A task with `cores` gets no core that the client reserves with `reserved.cores`, also when `reservable_cores` names it. Before, such a core was offered again and again, and the node never took a task with `cores`

* client: The error for a port range such as `8-7` names the two values in the right order

* jobs: A negative static port is refused when the job is submitted. Before, the job was accepted and never placed

* scheduler: A task group that asks for the same static port on two host networks with one address waits for a node that can take it. Before, it was placed and refused again and again

* scheduler: The port of a task with its own `network` block is counted when the task group has ports too. Before, two allocations could get the same port of a node

* servers: A new allocation is not placed with a device that became unhealthy or disappeared after the scheduler chose it. The scheduler looks for another device

* scheduler: `colocate`, `separate` and `distinct_property` count an allocation by the job version it runs. Before, the allocations of a purged job, of an earlier registration of a job, and of a version whose group or `meta` had changed since did not count while they still ran, so an allocation could be placed beside one that it must be separate from

* scheduler: Work that waits for a node is tried again when a drain ends or is canceled and the node becomes eligible with it. Before, it waited until another node of the class changed or an allocation on one ended

* scheduler: When a plan is applied in part, the servers check the required `colocate` and `separate` rules again for that part. Before, an allocation could be placed beside one that it must be separate from, because the plan stopped that one on a node that was refused

* scheduler: The `spread` score of a value with a target of 0 percent no longer depends on the nodes looked at before it, or on an earlier placement of the same evaluation

* scheduler: `distinct_property` and `spread` count the allocations of a value right when the same plan stops some and places others there. Before, a plan that replaced several allocations could place more on a value than `distinct_property` allows, and the replacement of a failed allocation or an update in place was counted wrong

* scheduler: A preemption for devices counts an allocation once when several of its tasks use the same device model. Before, one allocation could look like enough devices, and the node was given up

* scheduler: A preemption for a static port looks at the host network of the port. An allocation that cannot be stopped and has the same port number on another host network no longer keeps the job off the node

* scheduler: The servers no longer refuse a plan whose placements a required `colocate` or `separate` rule allowed when they were made. They checked them after all the stops of the plan and in the order of the node IDs, so a rolling update of a group that is colocated with itself, or a group whose neighbour is placed by the same plan, could fail again and again until the evaluation gave up. A replacement of an earlier version of the job is checked with the rules of that version

* scheduler: An update in place leaves the reserved cores (`cores`) of an allocation as they are. Before, the running tasks could change to other cores, and two allocations updated together could get the same core; from then on the servers refused every new allocation on that node.

* scheduler: A job that asks for devices is placed on a node with enough healthy ones, also when other nodes with the same devices have fewer. Before, the first of these nodes that was looked at decided for all nodes of its class, so one broken device in a uniform cluster could keep a job off the others. A waiting job is tried again when a device gets healthy.

* scheduler: The `device` requests of a task group are matched with the devices of a node together. Before, a request such as `gpu` could take the device that another request of the group needed (`nvidia/gpu/t4`), by chance, and the node counted as one without the devices. The same requests on the same node now also get the same devices each time.

* scheduler: A preemption leaves the allocation that a required `colocate` rule of the job needs. Before, it could stop the only neighbour to place the job beside it; the servers refused that plan each time, and the evaluation failed. Now other allocations are stopped, or the job waits for room.

* scheduler: Which allocations a preemption stops no longer depends on chance. Of several that cost the same (priority, resources), the newest one is stopped.

* scheduler: Preemption counts what the other allocations of the same job use on the node. Before, a job with an allocation on a node could ask to stop others there although the rest did not leave enough room. The servers refused that plan each time, so a system job was never placed on such a node.

* scheduler: Looking for allocations to preempt no longer changes the node in the state of the server. With a `bridge` network on the node, the bandwidth and the ports of the allocations it looked at were added to the network of the node each time, also when nothing was preempted: in the API, in snapshots, and different on each server.

* acl: A workload identity can list and read the policies bound to its job.

* acl: Agent endpoints take workload identity tokens.

* acl: An ACL policy with an unknown block, or a block without a label (such as `agent` or `node`) given twice, is refused. Labeled blocks with the same label, such as two `namespace "default"` blocks, are allowed; their rules add up.

* agent: JSON log lines and `ERROR` lines get their syslog priority.

* agent: The start banner shows the node ID of the running server.

* agent: A negative `num_schedulers` is refused, and a value above the CPU count is logged as a warning.

* agent: An unknown key in the blocks `vault`, `ui`, `limits`, `artifact`, `drain_on_shutdown` and `plugin` of the configuration stops the start with an error that names it, as in all other blocks. Before, a misspelt key was ignored without a word, and the default value was in force. The `config` block of a plugin is checked by the plugin, as before.

* agent: A reserved port of 65536, alone or in a range, is refused at the start of the agent: the last valid port is 65535. This covers `reserved_ports` of the `reserved` and `host_network` blocks and, on Windows, `client_max_port`. Before, the value was accepted, every evaluation that considered such a node failed, and a plan for it could crash the leader. `min_dynamic_port` and `max_dynamic_port` refuse 65536 too: with both at 65536, an evaluation that asked for a dynamic port failed. A node that is already registered with such a reserved port, or with both dynamic ports at 65536, gets no new allocations until its configuration is corrected; the other nodes are not affected.

* api: A `lifecycle` block with only `sidecar` reaches validation and is refused there.

* api: Host stats carry the disk statistics of the allocation directory.

* api: An API client without a region connects to nodes with the region of its agent.

* api: The event stream of the Go API ends after an error.

* api: Client allocation endpoints answer 404 for an unknown node.

* api: Paging by create index compares indexes as numbers.

* api: Errors of file system streams keep their HTTP code, such as 403.

* auth: An OIDC login works with a provider that has no user info endpoint.

* cli: `norca job validate` exits with 1, as documented, when no client can be made for the address of the servers. It exited with 255.

* cli: `norca job run` exits with 0 when a blocked evaluation is followed by a successful placement.

* cli: `norca tls ca create -domain` works without other subject flags.

* cli: `norca job restart` no longer crashes when the reply of the server lacks the job type.

* cli: `norca operator debug` uses the region of the environment.

* cli: `norca tls cert create` names only the region of the certificate, not `global` as well.

* cli: The table output of a variable shows its create time.

* cli: A variable item that ends in a backslash no longer makes the CLI panic.

* cli: `norca operator root keyring remove` takes a unique prefix of a key ID.

* cli: `norca plugin status -verbose` lists only the CSI capabilities of the plugin.

* cli: Commands that look up plugins, scaling policies and volumes by prefix take an exact ID even when it is a prefix of another ID.

* cli: `norca volume status` prints the namespace once.

* cli: `norca service register` works again. The address of the external service is given with `-service-address`; `-address` is the address of the Norca server, as in every other command. Before, both had the name `-address`, and every call ended in a panic (`flag redefined: address`).

* client: A damaged allocation entry of the client state is skipped and reported at restore instead of making the client panic, and `norca operator client-state` no longer crashes on an allocation without task state.

* client: Unchanged devices no longer cause node updates.

* client: A server given as an IPv6 address without a port gets the default port.

* client: An allocation whose tasks have exited is stopped without waiting for its `shutdown_delay`.

* client: A task restart waits for the task's `shutdown_delay`.

* client: Every postrun hook of an allocation runs, even after one fails.

* client: Waiting for a previous allocation stops on a final error.

* client: A retried RPC keeps the blocking time of its request.

* client: Tasks can interpolate `${node.pool}`.

* client: The resource usage of an allocation leaves out tasks that are not running.

* client: A partial `client.template` block keeps the defaults of the fields it does not set, among them the function denylist.

* client: A task that restarts while a template change signals it is not killed for it; the signal is skipped while the task is not running.

* client: A template with `change_mode = "script"` whose file changed while the client was down runs its script on the running task after the client restarts.

* client: After a host restart, the secrets dir of a task is mounted again before the task restarts, and the hooks that write into it, such as the Envoy bootstrap of a Connect sidecar, run again.

* client: A task with an allocation network keeps its hosts file entries after a client restart.

* client: Every allocation due to stop by `stop_after_client_disconnect` is stopped. Before, a second due allocation could block the watcher.

* client: A Norca service registration that could not be deleted is deleted again with a backoff, and the leader deletes the registrations of stopped allocations and of down nodes every 5 minutes.

* client: The client sends the Norca service registrations of its running allocations again when its node comes back after the servers marked it down.

* client: A CSI volume is mounted, unmounted and expanded by one operation at a time, so an unmount of one allocation does not unstage a volume that another allocation is mounting.

* client: A CSI plugin task that stays unhealthy is restarted.

* client: An environment (cloud) fingerprinter that found nothing at client start tries again for about 90 seconds.

* client: A CNI network given as a single plugin config (a `.conf` or `.json` file) is set up.

* client: `drain_on_shutdown { force = true }` drains the node at once: the allocations are stopped without waiting for their `migrate` blocks. Before, `force` was ignored.

* client: An agent that drains its node on a graceful leave waits for the drain, up to its `deadline` and a margin of 5 seconds. Before, the agent shut down 5 seconds after the signal, whatever the deadline. A SIGPIPE or a SIGHUP no longer ends the wait for a graceful leave: the agent gets a SIGPIPE when it writes to a closed pipe, which happens as the drain stops tasks, and the leave ended about a second after it started. A SIGHUP during the wait is ignored: it does not reload the configuration.

* cni: Tasks get the DNS settings of the CNI result when the network has no `dns` block.

* connect: Upstreams on different socket paths no longer conflict.

* connect: A native Connect service must name a port.

* consul: After an update of a job in place each check of a service keeps its own `on_update`. All checks had the one of the last check, so a deployment could succeed with a failing check, or wait for one that it should ignore.

* consul: A stopped service whose port label ends with `sidecar-proxy` is removed from Consul, and one is no longer removed together with a service that has the first part of its label.

* consul: A service or check that Consul refuses, for example because the token of the agent may not write its name, holds up no other. Before, each pass of the client ended at the first error, so checks that other jobs of the node added or removed in place never came to Consul, and new services came late. The log names the service.

* consul: A service can register the IPv4 or the IPv6 address of the allocation network with `address_family = "ipv4"` or `"ipv6"` and `address_mode = "alloc"`.

* csi: The mount directory of a CSI plugin is checked by path, not by text prefix.

* csi: Registering a volume unblocks the evaluations that wait for its plugin's nodes.

* csi: A volume with a topology is placed on a node whose topology has every segment of one of the volume topologies; extra segments of the node do not matter.

* csi: An update of a CSI volume without a context keeps the context of the volume.

* deployments: A paused deployment does not fail on its progress deadline, and a resumed one gets a new deadline.

* dispatch: A dispatched job and its evaluation are written in one Raft entry.

* dispatch: Concurrent dispatch requests with the same idempotency token create one job.

* docker: An `image_pull_timeout` above five minutes takes effect.

* docker: A stats sample of a container without a previous sample, or of a container that stopped, reports no CPU percentages instead of wrong ones.

* docker: The cpuset of a container is updated in the cgroup that the cgroup driver of the Docker daemon uses.

* drain: A node drain no longer stays in progress for good after a change of leader. The drainer of the new leader could miss a job it began to watch while its first query ran, so the allocations of that job on the draining node were never marked for migration, and a drain without a deadline, such as a drain of the rebalancer, never completed.

* drain: A drain no longer stops more allocations of a group at once than `migrate.max_parallel` allows. An allocation marked for migration counted as healthy until the scheduler stopped it, so a change of another draining job in that moment released the next one; a group of 2 could lose both at once.

* drivers: The client no longer keeps a goroutine for each ended stream of fingerprints, statistics and events of an external driver.

* drivers: An external driver plugin that an agent left running, because it was killed or crashed, is started anew by the next agent, with the configuration and the file of today. Before, it was used on, so a changed `plugin` block or a newer version of the plugin had no effect until the agent was stopped in the usual way. The tasks are recovered as after each restart of the agent.

* drivers: An external driver gets the ID of the parent job of a task. An external driver that returns no handle, no result or no CPU usage fails that call with an error. Before, its process ended with a panic, and all of its tasks lost their driver.

* drivers: The client knows it when an external driver answers that it does not have a task. Before, it tried to kill a task that was gone again and again, and logged a warning at the cleanup.

* drivers: The CPU share of a task is kept within the range of the kernel.

* drivers: `exec` and `java` tasks run as another user get the `USER`, `LOGNAME` and `HOME` of that user.

* drivers: A fingerprint error of a driver plugin reaches the client.

* drivers: `exec`, `raw_exec` and `qemu` report a task that the kernel OOM killed as `oom_killed`.

* drivers: A task whose executor could not be waited for no longer exits with code 0.

* drivers: On cgroups v2 the memory statistics of `exec`, `java` and `docker` tasks report RSS and the page cache.

* drivers: A `raw_exec` task does not inherit the OOM score adjustment of the agent.

* drivers: An `exec` or `java` task whose config fails before it starts leaves no executor process behind, and an executor plugin that fails to start is killed.

* drivers: The executor ignores `SIGPIPE`, so a closed log pipe does not end it.

* drivers: `qemu` waits for the guest to shut down after a graceful shutdown request, up to the kill timeout.

* drivers: The devices that a task asks for with a `device` block, or that the plugin allows, can be opened in `raw_exec` tasks with cgroups and in `exec` tasks: the device filter of the cgroup allows them too.

* event stream: A client that stops reading the event stream is dropped after a write timeout.

* jobs: A `${service.<label>.<attribute>}` reference in a field that the client interpolates without the service lookups is refused when the job is validated, and the error names the field: the source, destination, options and headers of an artifact, the destination of a volume mount, the hostname of the group network, and the `connect` block and the names of the metadata and tagged addresses of a group service. In the paths of a template and in the `dns` block of the group network, where the client resolves it, a malformed reference, an unknown attribute, or a label that the task (for `dns`, every task of the group) has no `service_lookup` of is refused. Before, such a job was accepted and the text stayed as it was, for example in the download URL.

* jobs: The diff of a job orders list items by their index.

* jobs: An artifact checksum read from a file URL is accepted.

* jobs: The diff of a job shows changes of the `expose` block of a proxy.

* jobs: The diff of a job shows changes of the `migrate` block.

* jobs: A malformed constraint target is refused when the job is validated.

* jobs: A negative `cores` value is refused.

* jobs: A group without a main task is refused.

* jobs: A job submitted again with another token is not a new version.

* jobs: A `null` duration in a job file no longer makes the parser panic.

* jobs: The implied constraints of a task no longer change a constraint other tasks share.

* keyring: The old key of a full rotation becomes inactive once every variable is encrypted with the new key.

* keyring: The follow-up evaluation of a rekey is created by the worker that runs it.

* keyring: A rekey of many variables goes on at once when the time of one evaluation is over. Before, it could end with an error and went on only after a wait.

* keyring: The periodic key rotation runs, and garbage collection thresholds above 72 hours take effect.

* node pools: A node pool created by its first node wakes blocking queries.

* oidc: An OIDC login checks the `iss` parameter of the authorization response (RFC 9207) against the issuer of the provider. `norca login` and the UI pass it on.

* scaling: A check of a policy of the built-in autoscaler that has no value no longer lets the other checks lower the count. With `on_check_error = "ignore"` (the default) a check whose source or strategy fails is left out as before, but until it has a value again the other checks only raise the count or keep it; a count above `max` still comes down to `max`. The policy is held with the reason `no data`, and its message names the check and the error. Before, an application that was too loaded to answer could lose most of its instances to a CPU check with a low value. A query that gives no result while there is nothing to measure now keeps the count up: give it a value for that case, such as `<query> >= 0 or vector(0)` in PromQL (a quantile or a ratio without traffic is `NaN`, which `or vector(0)` alone keeps), and only where an empty result really means idle, not an application that cannot be scraped. A check on a value per instance counts as one without a value while no instance runs, but is no error with `fail`. Before, it voted for no change, and in a named `group` another check could lower the count. A check whose strategy fails shows as `no data` in the status, no longer as `none`.

* scaling: A `threshold` check of the built-in autoscaler acts on the one data point of a source that gives one: the built-in metrics (`norca.*`, `group.*`, `app.*`, `reported.*`), the capacity of the cluster (`source = "norca"`), and every query with `query_window = "instant"`. There `within_bounds_trigger` left out now means 1, not 5, and it need no longer be written for an instant query; a series, such as a Prometheus range query, keeps 5. Before, such a check was accepted and never acted: **a stored policy that left the key out begins to scale after the upgrade.** A value above 1 is refused there when the job is planned or submitted, also by `norca job revert` to a version that has it. A policy that is stored with such a value is still evaluated, and the check fails each time as `on_error` says: its status, one `ScalingCheckNoData` event and the log of the leader name the key and the source.

* scaling: Writing a scaling event no longer changes state snapshots.

* scheduler: The rebalancer also drains in units (a node pool in a datacenter) of more than a few nodes. Before, `min_improvement` was compared with the drop of the fragmentation of the whole unit, which one drain changes less the more nodes the unit has, so with the default `0.1` larger units were skipped with `low_improvement` in every pass. See the new meaning of `min_improvement` under BREAKING CHANGES; `would_grow` now means that the largest free block of CPU or of memory would shrink.

* scheduler: The rebalancer leaves a node alone that runs an allocation of a group with a blocked placement (`blocked_group`), in a pass and in a manual move. Before, it drained the node when that allocation had room elsewhere, but the scheduler gives up on a group at the first allocation it cannot place, so it stopped the allocation and placed no replacement.

* scheduler: The rebalancer cancels a drain with `cancel_on_blocked_evals` only when the replacement of an allocation the drain moved finds no place. A job with another group that waited for room before the drain got a new blocked evaluation with every migration, which canceled the drain and put the node into its cooldown.

* scheduler: The rebalancer cancels a drain with `cancel_on_blocked_evals` also when the allocation without a new place had been replaced before, while its client was disconnected.

* scheduler: The resources of a group count poststart tasks and all reserved cores.

* scheduler: A node that matches no affinity no longer ranks above one that matches a low-weight affinity.

* scheduler: A sticky allocation is not placed on its previous node when that node no longer serves the job.

* scheduler: A change of only the affinities or spreads of a task group updates its allocations in place instead of replacing them.

* server: An expired heartbeat of a garbage-collected node no longer makes the server panic.

* server: The leader no longer panics when the evaluation broker is paused or resumed (`PauseEvalBroker` in the scheduler configuration) at the moment a scheduler worker stops waiting for it. A change of leadership could do the same.

* server: The submitted source of jobs is kept in Raft snapshots.

* server: The job garbage collector purges jobs in smaller Raft entries.

* server: A failed evaluation of a deleted job no longer makes a follow-up evaluation.

* mtls: A renewed certificate and its key replace the previous pair in one move: `cert.pem`/`key.pem` and `link-cert.pem`/`link-key.pem` of `secrets/mtls` are now relative symlinks into a hidden directory of the current pair, which the client swaps with one rename. An Envoy that reads them through file-based SDS with `watched_directory` no longer reloads the new key with the old certificate between two moves and logs `KEY_VALUES_MISMATCH`. The paths and the environment variables stay the same; files of an older client are replaced without such a window. Windows clients, and clients where a symlink can't be created, still replace the two files one after the other.

* ui: The page of a scaling policy that does not set `on_check_error` shows `ignore`, the default of the servers. It showed `fail`.

* ui: A token that names a deleted policy keeps the actions its other policies allow: the UI skips the deleted policy as the server does, instead of hiding every action.

* backup: After a full restore or an operator snapshot restore, the clients of the cluster converge to the restored state: the leader reconciles them in one Raft entry above the indexes they saw. Allocations not in the restored state are stopped, restored allocations their clients stopped since the snapshot are replaced, the client-reported status of the running ones is kept, the service registrations of the allocations that no longer run are removed, and the blocking reads of the restored Variables return. A new leader applies the reconcile when the leadership changes during the restore. After `operator backup restore-bootstrap` into a new cluster, the clients that survived the loss of the old servers resync by themselves (see the `client.auto_resync` entry under FEATURES); `norca node status` shows the open resync mark of such a node.

* scheduler: A failed allocation whose replacement finds no node is no longer stopped. The replacement placed later keeps the reschedule tracker, so the attempts of the reschedule policy are counted.

* scheduler: When a client reconnects and the replacement of its allocation failed and was replaced in turn, the reconnecting allocation is compared with the running replacement, and the one with the worse score is stopped.

* scheduler: A system or sysbatch group that runs on the nodes its constraints allow is no longer reported as failed to place for the nodes the constraints filter out.

* scheduler: The tasks of a group that preempt allocations for devices get distinct device instances.

* scheduler: An evaluation whose plans the servers refused until it ran out of tries no longer names a deployment that was never saved.

* scheduler: A job version that needs an approval (`gate { approval = true }`) no longer starts without it when every allocation it would change migrates at that moment, because its node drains or it was stopped with `norca alloc stop`. No deployment waited for approval and the new version was placed. Now the deployment waits, and the allocations move with the version they run.

* scheduler: While a job version waits for approval, an allocation of the version before whose client reconnects within `max_client_disconnect` keeps running. Before, it was stopped, and nothing replaced it until the approval.

* scheduler: The score of an even `spread` no longer depends on chance when one value of the attribute has no allocation left, for example because the only one there is being replaced. The scheduler could then take the next value for the emptiest one, and gave its nodes sometimes the highest score and sometimes the lowest.

* scheduler: The same evaluation of the same state always gives the same plan, except for devices and for the victims of a preemption. Before, the order of the task groups, of the allocations and, for system jobs, of the nodes was random, and with it what was placed when the room, a quota or the limit of an update did not do for all. The groups of a job are placed in the order of the job now, the allocations of a group by their index.

* scheduler: An evaluation always comes to an end. An evaluation whose plan stopped an allocation that was stopped already, and whose placements the servers refused each time, tried again without a limit: it kept its scheduler worker, and each try wrote to the Raft log. Such a stop no longer counts as progress, and one evaluation submits at most ten times as many plans as it has tries. One that reaches this limit fails, and another evaluation does the rest: for a service or batch job the blocked one that the servers try again each minute, for a system or sysbatch job a new one after a minute.

* scheduler: The allocations of a task group that a job does not have any more are stopped once. Before, every evaluation of the job stopped them again, wrote a plan for it and counted them in the output of `norca job plan`; a version with an approval gate that changed nothing else waited for an approval. The same goes for the finished allocation of a changed sysbatch job whose replacement finds no room, for the stopped canaries of a deployment that failed or was replaced, and for a lost allocation without `max_client_disconnect` on a client that is disconnected.

* scheduler: The number of queued allocations of a task group no longer goes below 0. An allocation that was updated in place before anything else changed it counted as a placed one.

* scheduler: An allocation whose update finds no room does not hold up the other ones of its group in the same evaluation: those that fit into the room of the allocation they replace, or into room that the plan made since, are updated. Before, they waited for the next evaluation of the job.

* scheduler: With `max_client_disconnect` an allocation that fails is rescheduled after the delay and within the attempts of its `reschedule` block, and a completed batch allocation is not run again. When a client comes back, a failed replacement of its allocation is stopped.

* scheduler: An allocation of a disconnected client that has a replacement no longer counts as one of its group next to it. A lost allocation of the group is replaced, a scale up places the new allocations, a retried evaluation places no second replacement, and a group with the count 0 starts none.

* scheduler: A scale down of a group with an allocation on a disconnected client stops as many running allocations as it should. The one on the disconnected client could take the place of one of them.

* scheduler: `max_client_disconnect = 0` no longer switches the disconnect timeouts of the whole group off when an allocation of an older version has it. An allocation with 0 is lost when its client disconnects.

* scheduler: The evaluation at the end of `max_client_disconnect` finds the allocation expired. It could come some microseconds before that, or on a server whose clock is behind, and then no other one followed.

* scheduler: An allocation that waits to be rescheduled gets a new evaluation when the one it waits for does not run. It stayed failed, or on its disconnected client, until something else evaluated the job, when that evaluation was cancelled for a newer one of the job, or was never made, since the one before it had waited itself.

* scheduler: An allocation that finds no node is placed when a node has room, also when another allocation of the job waits to be rescheduled. It could wait for that delay, or for `max_client_disconnect`.

* scheduler: The replacement of a lost allocation waits for the whole time of `stop_after_client_disconnect` and the kill timeout. Any other evaluation of the job, or a new version of it, ended the wait, and two allocations could use an external resource at the same time. What failed in the group meanwhile keeps its reschedule attempts.

* scheduler: The wait of `stop_after_client_disconnect` holds on a server for every evaluation of the job. The servers did not store when an allocation was lost, so the second evaluation after the loss placed another one. An allocation that a scale down has stopped, and whose client is lost before it ended it, is waited for as well.

* scheduler: While `stop_after_client_disconnect` waits for a lost allocation, only its place in the group is held. All placements of the group stopped, so one lost allocation kept the rest of the group from being placed. A lost canary holds its place among the canaries.

* scheduler: A deployment does not succeed while the place of a lost allocation is held for `stop_after_client_disconnect`; its replacement is part of the deployment.

* scheduler: A place that is held for `stop_after_client_disconnect` counts for `max_parallel`: a rolling update does not take down one more allocation meanwhile.

* scheduler: After a scale down, a lost allocation above the new count holds no place for `stop_after_client_disconnect` and is not replaced.

* scheduler: The time of `stop_after_client_disconnect` counts from the last time an allocation was lost. When its client came back and went away again before it stopped the allocation, the replacement was placed too early.

* scheduler: An allocation of an older version on a disconnected client that the group does not need is also left alone while others of the group are rescheduled or their places are held. One allocation more than `count` was placed.

* scheduler: An allocation that fails after its client was away and came back is rescheduled as its `reschedule` block says. It was replaced at once, without a delay and without its earlier attempts, also with rescheduling off, or only when the evaluation from the time of the disconnection ran, and a batch allocation that finished ran again. Garbage collection keeps it until it is replaced.

* server: Garbage collection keeps a lost allocation for the time of `stop_after_client_disconnect`, also when it is forced. Without it, another one was placed while the client might still run the lost one.

* server: `norca job eval -force-reschedule` also reschedules a failed allocation whose client was away before and came back.

* scheduler: A new version that changes an allocation in place does so also when the allocation gets an evaluation for its rescheduling at the same time. Before, it stayed at the old version until the next evaluation of the job.

* scheduler: An allocation that was stopped while its client was disconnected is not stopped again, or replaced, when `max_client_disconnect` is over or the client comes back. It is marked lost then.

* scheduler: An allocation whose client disconnects or comes back in the moment of an update or a scale down is stopped once and for all. The same plan could set it to run again, or lose the link to its replacement, and too many allocations ran.

* scheduler: A batch allocation on a disconnected client that is due to be rescheduled has one place in the count. It had two, so a missing allocation was not placed, or an update placed it twice.

* scheduler: A failed allocation on a client that is cordoned, drains, is disconnected or down is rescheduled with one follow-up evaluation. Before, the plan that noted the evaluation was refused, every try made another one, and the evaluation of the job failed with `max-plan-attempts`.

* scheduler: A scale down stops the allocations that failed first, before one that runs. It kept the place of a failed one without reschedule attempts and stopped a running one instead, and an allocation that was due to be rescheduled was placed above the new count.

* scheduler: While canaries wait for their promotion, a lost allocation is replaced also when a canary is rescheduled at the same time.

* scheduler: A canary that was lost while no node had room is placed when a node has room. The stopped one still counted, and the deployment could not be promoted. A canary whose client disconnects or comes back makes no allocation of the old version stop, and no second canary start.

* scheduler: An allocation that was lost or had to migrate while no node had room is replaced as soon as one has, also while canaries wait for their promotion, the deployment is paused or a version waits for approval. The group ran with fewer allocations until then.

* scheduler: While a version with a lower count waits for approval, a lost allocation of the version that runs is replaced up to the count of that version. After the approval the deployment waits for as many allocations as the new count, also when some were migrating at the registration.

* scheduler: While a version that removes a group waits for approval, a lost or failed allocation of the group is replaced, and one on a draining node migrates. The drain of the node did not end until the decision.

* scheduler: A new version also gets its canaries and its deployment when the allocations it updates are migrating at that time. With `count = 1` and a draining node it replaced the old version without a canary, and `auto_revert` had nothing to revert.

* scheduler: An updated allocation that migrates before it is healthy keeps its place in `max_parallel`. The next update started together with its replacement.

* scheduler: A deployment is successful only when all its running allocations are healthy. A healthy allocation that was lost or migrated counted beside its replacement, so the version could become stable before its last allocation was healthy.

* scheduler: What an allocation of a batch job finished while its client was disconnected counts when the client is back. Its replacement is stopped instead of doing the work once more.

* scheduler: Canaries have different indexes when a disconnected allocation shares its index with a running one. The canary of that index got the name of another canary, also after the promotion

* deployments: A deployment does not fail at its progress deadline when an allocation became healthy just before it. The deadline had moved on already, but the server that watches the deployment had not heard of it

* scheduler: Stopping or purging a job also stops an allocation that failed and waits for its reschedule. When a version that waits for its approval was registered after that, the old version started again after the delay

* scheduler: A gated version with `canary` that was registered while nothing of the old version ran waits for the promotion of its canaries, when the old version is placed again before the approval. The old version was stopped after the first canary, without a promotion, and the canary was replaced at the end of the deployment

* scheduler: With `delay_function` `exponential` or `fibonacci` the delay of a `reschedule` block is the first one again after an allocation ran longer than `max_delay`, at each failure. It went back only when it had reached `max_delay`, so an allocation that failed once a month waited longer each time. An allocation that never started a task does not count as one that ran

* jobs: The validation of a `reschedule` block with `delay_function = "exponential"` accepts the interval that its error message asks for, and the last attempt is made when its delay is as long as the `interval`

* scheduler: With `delay_function = "fibonacci"` the series of delays starts again with the first two delays after a long run. The second one was the sum of the first and the last delay before the run

* scheduler: A new canary does not get the name of one that runs, when there are more canaries than the `count` of the group

* scheduler: In a group with `per_alloc` volumes one missing volume does not hold up the allocations of the others any more

* scheduler: An update that finds no node does not hold up the others of its group any more: another allocation takes its place in `max_parallel`. When a rule keeps nodes closed, the updates that are tried on all nodes are not always the same ones

* scheduler: A node with a failed allocation that waits for its rescheduling is free for other allocations of a job with `distinct_hosts`, and does not count for `separate` and `colocate`, also in the plan that notes the wait

* scheduler: A deployment that placed nothing ends when nothing is left to place, for example when the disconnected allocations of the group came back. It stayed `running` for good, and the group could not be scaled down

* scheduler: A canary that is lost is placed again also when no allocation of the version before runs any more. The deployment waited for it until its progress deadline

* scheduler: While a version waits for its approval, a lost allocation is replaced also when it has an older version than the last one, because the update to that one was not finished. Its place stayed empty until the approval

* deployments: A deployment fails at its progress deadline also when the timer of the deadline ends a moment before it, or when the clock of the server was set back. It could run for good

* scheduler: A disconnected allocation above the count of a group that was scaled down holds no place. It kept one, and an allocation with a lower index that had to migrate was not placed

* scheduler: When a job is purged and registered again, its allocations that failed before have no place in the new one. They counted for the group, so the new job ran with fewer allocations

* scheduler: An allocation whose client is disconnected and that is rescheduled is not stopped while canaries wait for their promotion, a version waits for its approval or the deployment is paused. It could not go on when its client was back

* scheduler: The return of a disconnected client is recorded also for an allocation above the lower count of a version that waits for its approval. The allocation counted as disconnected until then, and it was not replaced when it failed later

* scheduler: An allocation that failed while its client was disconnected is replaced also while canaries wait for their promotion, a version waits for its approval or the deployment is paused or has failed. Its place stayed empty until then

* scheduler: What a scale up adds while the deployment is paused is placed when the deployment goes on. A deployment whose other allocations were healthy ended while it was paused, and the added ones waited for the next evaluation of the job

* scheduler: An allocation that is replaced while canaries wait for their promotion keeps its index. It got the index 0 when a canary had the same one, so that two allocations had it after the promotion too

* scheduler: An allocation whose client reconnects while canaries wait for their promotion, or while the deployment is paused or has failed, keeps running until the update reaches it. It was stopped, and its place stayed empty. While a version waits for its approval, one that a newer version had replaced, or that a scale down had left out, is stopped when its client reconnects

* scheduler: A promoted canary that is lost or migrates while the deployment is paused or has failed is replaced, like any other allocation of the group

* scheduler: An allocation whose client disconnects for the second time keeps the link to its new replacement. It was a matter of chance whether it named the one of the first disconnection again, and the group then ran with one allocation too few or too many

* deployments: A deployment fails at its progress deadline also when a healthy allocation was lost, moved or stopped and the one in its place does not get healthy. The deployment stayed `running` for good, `auto_revert` did nothing, and the job could not be scaled. The time counts from the loss, and a task group whose canaries wait for their promotion does not end the time of another group

* scheduler: While a job version waits for its approval, the version that ran before keeps its present count, also after a scaling, and nothing starts again that was stopped, removed or scaled down before

* scheduler: A scale down keeps the indexes 0 to count - 1. When an allocation migrated or was lost at the same time, it was the one that stopped, and an allocation with a higher index stayed. When an index was used twice, a random allocation stopped. An allocation that failed still stops first

* rigger: A command of `norca rigger` that is interrupted while its operation ends no longer warns that the operation could not be cancelled.

* networking: A static port of a host network with several addresses can be taken on another address when it is in use on the first one.

* server: At shutdown the server waits for its scheduling workers, so a worker can nack the evaluation it holds before raft and the server connections close. The new server option `worker_shutdown_timeout` sets how long it waits (default `30s`; `0` does not wait).

* deployments: Auto promotion counts only canaries that are running. A deployment whose canary was stopped by a drain promotes when the new canary is healthy, and not before.

* services: The checks of Norca services keep their interpolated values after an in-place update of the allocation.

* services: The checks of task-level services are interpolated with the values of their task, as the services are, not with those of the group.

* checks: A script check of a group service whose name or check name uses values of the task heartbeats the check that is registered in Consul.

* plugins: A plugin client the agent does not use is killed: a plugin whose configuration is refused, a reattached plugin without a common API version, and a plugin found exited. Before, such clients kept their connections and file descriptors.

* plugins: After a restart the client does not reattach to an executor or a logmon whose PID another process has taken. It starts the plugin again, and no longer kills that process when it stops the plugin.

* telemetry: Prometheus metrics that were not updated for `prometheus_retention_time` are dropped also when nothing scrapes the agent.

* drivers: On Windows, the processes of a task end when its executor crashes or is killed while the main process of the task runs. Before, they ran on beside the task the client started again.

* docker: On cgroups v1, every process of a container keeps to the cpuset of its task and follows its changes: also the processes the container starts at once and those of `docker exec`. Before, only the first process did, and the others could run on the reserved cores of other tasks.

* scaling: The built-in autoscaler no longer writes a decision over a count that was set while it was made. When an operator scales a group up by hand while a policy waits for its metrics, the count of the operator stays: the scaling is refused with `the count of group "web" changed from 2 to 8 since the scaling was decided`, the last evaluation of the policy shows it as held with the reason `changed`, and the policy decides again on the new count.

* scaling: The quota ceiling of the built-in autoscaler counts the allocations of the group that exist, not the count that was asked for. While allocations of the group were missing (not placed yet, failed, waiting for room), they were counted twice, and a scale up could ask for more than the quota allows. A group without room for its missing allocations is not scaled up until there is.

* scaling: `dry-run` in a `target "custom-object"` block of a scaling policy is no longer dropped: the object keeps its scale, and what would be done is written to its event log as `ScalingDryRun`. Before, the object was scaled. Such a dry run starts the cooldown, as that of a task group does.

* scaling: A `schedule` with a `duration` whose `start` is a date no year has, such as `0 0 30 2 *`, no longer makes the policy, the check or the window of a node group always active: it is never active. Submission of a policy refuses a `start` or an `end` that never comes, and so does `norca job revert` to a version of the job with one.

* scaling: Submission of a job refuses a scaling policy of the built-in autoscaler with a `target` block it does not know, such as a misspelled `custom_object`. Before, the policy was accepted and never evaluated. `norca job revert` to a version with such a block is refused too. A policy with a target of an external autoscaler needs `engine = "external"`, or `default_engine = "external"` on the servers.

* scaling: Two checks of a policy with the same query, one `instant` and one over a window, no longer share one value: the second got that of the first.

* scaling: `settle_timeout` counts again from the start for a policy that was outside its `schedule`, and for a job that was stopped. Before, an allocation that was missing in an earlier window let a scale down through at once in the next one.

* scaling: The checks of a node group no longer raise it past `max_nodes` or `max_step` of its pool when the `min` of the group is above that limit.

* scaling: A check on `group.allocs_running` or `group.allocs_queued` with the default `query_window` of one minute gets the mean over the window, as documented, and no longer the count of the moment: the metrics store left out its newest minute. With `query_window = "instant"` it is the current count. The usage summary of a task group has the newest minute too.

* client: `group.oom_kills` counts each task killed for running out of memory once. A kill was counted again when its task ran again after a restart delay longer than `client_metrics_interval`, and when the client started again.

* scaling: `target-value`, `threshold` and `backlog` no longer ask for one instance too many when the result is a whole number: 10 percent more than 100 is 110, not 111. With `threshold = 0` a steady load could make the count go up and down by one for ever.

* scaling: a custom object whose scale lies outside `min` and `max` of its policy is brought within them also while the checks ask for no change. It stayed as it was until a check asked for another count.

* scaling: a shorter `cooldown` or `cooldown_on_scale_up` in a new version of a policy counts at once. The leader that made the last scaling waited for the end of the old one.

* scaling: after a leader change the checks on built-in metrics continue at once. They had no value for up to 30 seconds, although the new leader read the usage of its metrics store.

* metrics: a task that is killed for running out of memory before its first statistics are read counts in the OOM kills of its group (`oom_kills` of a check, `norca.group.oom_kills`), also when nothing else of the group runs on the node.

* scaling: checks on built-in metrics wait for one full `metrics_window` after all servers were down, or with a new metrics store. They could scale on the reports of the first few nodes, which the metrics store of the new leader already had.

* scaling: The quota ceiling of a group counts the allocations that ended and are not replaced, the finished ones of a `batch` job and the failed ones that are not rescheduled any more: they keep their place in the count, and use nothing of the quota.

* scaling: a check on a cluster metric (`source = "norca"`) without samples counts as a check without data: it is shown as `no data`, and the `ScalingCheckNoData` event is published for it.

* scaling: `norca scaling policy list -namespace '*' -job <id>` (`GET /v1/scaling/policies?namespace=*&job=<id>`) lists the policies of the job and no longer those of every job. A `prefix` can be combined with `job` and `type`, with one namespace and with all of them.

* metrics: a query of the metrics store no longer has the newest point when it lies exactly at the end of the range, which is exclusive. The point was left out only once it was written to disk.

* scaling: a check on a cluster metric with a `query_window` above 3 hours gets the mean of the sample intervals. It was the mean of 360 steps, which hold different numbers of intervals.

* scaling: Submission of a job refuses a scaling policy of the built-in autoscaler with `evaluation_interval`, `cooldown` or `cooldown_on_scale_up` set to 0. It was accepted and meant the default, for `cooldown_on_scale_up` the `cooldown` of the policy. Leave the parameter out for that. `norca job revert` to a version with such a value is refused too. A policy that is registered already works as before.

* quota: A job that waits for the quota of its namespace is tried again when an allocation of the quota ends on a node that the job cannot use. Before, it stayed blocked, although the quota had room.

* quota: A job with one group that waits for the quota and another one that waits for room on a node is tried again when a node gets room. Before, it waited for the quota only.

* metrics: The numbers of the blocked evaluations (`blocked_evals.total_blocked`, `total_quota_limit`, `job.cpu` and so on, and `norca.sched.blocked_quota_limit`) no longer grow each time a job that waits is evaluated again.

* scaling: Node scaling and the `norca.cluster.blocked_*` metrics count a task group that waits for a node also when another group of the same job waits for the quota.

* scaling: The demand of blocked work, by which node scaling adds nodes, counts the CPU and memory of tasks that never run together, such as a prestart task and the main task, as the scheduler does: the largest, not the sum.

* quota: Jobs that wait for a quota are tried again also when it is given back by a client update that begins with an allocation of a removed node, by the reconcile after a restore of a snapshot, and by an update in place that needs less.

* quota: `task_defaults.memory` is not filled in for a task whose `memory_max` is below it; the task keeps the built-in default. Before, such a job was refused.

* quota: The `QuotaFreed` event is published also when the `limit` block of an exhausted quota is removed.

* quota: After the limit of a quota was lowered below what is in use, a job of its namespaces can still be updated and drained as long as it does not need more than now. The scheduler made such an allocation wait, and a drain left the job with fewer.

* metrics: The numbers of the blocked evaluations are right for system jobs too. They could fall below 0, and an evaluation of a system job whose work was placed could run once more for nothing.

* csi: A job that waits for a volume is tried again when the claim that is in its way is released, also around a change of the leader. Before, it could wait until something unrelated happened on a node.

* scheduler: Jobs that wait for room are tried again when preemption is switched on for their type, and jobs that wait for the `memory_max` of a quota when memory oversubscription is switched off, in the scheduler configuration or in a node pool.

* rebalancer: `norca operator rebalancer status` shows the start of a drain, the end of its cooldown and the pass that started it in UTC. In the pass that started the drain they were in the local time of the server. So are the events of `norca operator rebalancer move`.

* cli: `norca alloc move` does not follow the deployment of the last update of the job any more. It could print "Deployment completed successfully" right before the message that the allocation was not placed.

* scheduler: A blocked evaluation that was tried again counts with what stops it now. Before, a job that first waited for its quota and then for room on a node asked for no new node of a node group, and one that waited for a node first and then for its quota went on asking for one.

* scheduler: A blocked evaluation that was tried again and written, because the number of queued allocations of its job had changed, was cancelled as a duplicate of itself. The job went on waiting, but its status showed no blocked evaluation, and the next try failed.

* scheduler: What a blocked evaluation waits for is stored when it changes. After a change of the leader it waited for what had stopped it first.

* autoscaler: Work with reserved `cores` that its quota can take on some nodes, which have no room, asks for new nodes. A quota counts reserved cores with the MHz they have on a node, and such work was taken for work that waits for the quota.

* client: The agent does not start with a negative `cpu`, `memory` or `disk` in the `reserved` block of its client configuration. Such a value was accepted and counted as 0.

* autoscaling: A scaling policy of the built-in autoscaler with checks is refused for a job of type `sysbatch`. Its count is per node, so a value at its target scaled the group up to its maximum. `min` and `max` alone, and a policy of an external autoscaler, are accepted as before. A policy with checks that is stored already goes on until the next submission of its job.

* autoscaling: After a change of the leader the usage of the time before counts with the number of its measurements. Each 30 seconds of a whole task group weighed as much as one measurement of one allocation, so the first reports to the new leader decided the average.

* autoscaling: A check with a query window longer than `metrics_window` reads the average over the allocations, as one with a short window does. It read the average over the intervals of 30 seconds, which was too high after a scale up: the few allocations of before counted as much as the many after it.

* autoscaling: The `sum` of a usage is the average multiplied by the average number of allocations that ran in the query window. It was multiplied by the number that runs now, so with a cooldown shorter than the query window one scale up asked for the next one.

* autoscaling: The usage of less than half of the running allocations of a task group does not lower its count any more: after a pause of all reports the first node that reported stood for the whole group. The policy is held for `few reports`, its status names both numbers. A hold that lasts for `hold_warn` is told with a `ScalingHeld` event and a record in the audit log of the leader, once an hour while it lasts, and when it ends; at most 100 policies are named in an hour. A group where most allocations never report usage, such as with a task driver without statistics, is not scaled down on its usage.

* quota: `task_max.memory_max` holds for a task without `memory_max` too: its `memory` is compared, as in the limit of the quota. A job that was accepted before can be refused at its next submission; what runs is not touched.

* core: The time to track blocked evaluations grew with the square of their number: a new leader with 10000 blocked jobs needed 11 seconds for it, and a change of capacity that wakes them all 22 seconds. Both take less than 0.1 seconds now.

* scheduler: A job that a required `separate` rule keeps out of a rack, or of another scope wider than a node, is placed when the neighbour ends or is lost. When that one ran on a node of a class that the job excludes, the job waited until something unrelated changed.

* autoscaling: A policy that is deleted or disabled while it is held gets the event that its hold ended, and the audit record for `few reports`, when the hold was told. Before, the last thing told was that it is held.

* scheduler: A job with a required `colocate` or `separate` rule whose selector has a key with a slash, such as `example.com/role`, is tried again when an allocation is placed or ends in the namespace of the rule. The part before the slash was taken for the namespace. When a key could be read as one, as in `team/role`, the placement metrics show the rule with a slash before it.

* scheduler: A job that a required `separate` rule keeps from being placed is tried again when an update in place takes away the meta by which the rule selects the neighbour. It waited until the neighbour ended or something unrelated changed.

* ui: An allocation that was kept when its client came back is not shown as rescheduled any more. It still names the replacement of that time, which was stopped.

* drain: Canaries that wait for their promotion no longer count as healthy allocations of the group, neither for `migrate.max_parallel` nor for the disruption budget. They stand beside the count, so with as many canaries as the count a drain stopped all allocations of the running version at once. A drain moves the canaries themselves without taking places of `max_parallel`; an exceeded disruption budget still holds them.

* drain: While a version of a job waits at its approval gate, a node drain, an eviction, `norca alloc move` and the state of the disruption budget go by the version that runs: its groups, its `count` and its `migrate` and `disruption` blocks. They took those of the version that waits, so a lower count let a drain stop most allocations at once, a higher one held it until the deadline, and a group that the version removes was not drained.

* disruption: A deployment keeps to the disruption budget while an allocation of its group is moved by a node drain, an eviction, `norca alloc move` or the rebalancer. Its next step then stops only as many healthy allocations as the budget can spare. The two together could leave fewer healthy allocations than the budget requires. A deployment without such a move is limited by `max_parallel` alone, as before.

* drain: An allocation whose client is disconnected (`max_client_disconnect`) no longer counts as one that runs for `migrate.max_parallel`. A drain could stop the last healthy allocations of a group while the others were disconnected.

* disruption: The column `Reserved` of `norca job status` now counts the allocations that a running deployment has left to replace and those that have no health yet. It was computed from the number of placed allocations, which also grows with every replacement of a moved or lost one, so it could be 0 before the last steps. Nothing is reserved while canaries wait for their promotion.

* drain: The marks of a node drain are checked against the disruption budget when they are written, as those of an eviction are. An eviction or an allocation that failed after the drainer had decided could take the group below its budget.

* drain: A node drain no longer waits for ever for an allocation that is marked to migrate and whose evaluation was deleted. The drainer creates a new evaluation of the job, at most one each 30 seconds while nothing else changes.

* drain: The drain of a node ends when its last `sysbatch` allocation has ended. It waited for the deadline of the drain before, or for ever without one.

* evict: An eviction, a move or an `alloc stop` that is written while the scheduler updates the same allocation in place is no longer lost. The plan put back the marks of the snapshot that it was made from.

* rebalancer: With `min_improvement = 0` a drain also has to make the largest free block of CPU or of memory larger. The rebalancer moved the same work from node to node for ever, slowed only by the cooldown of the nodes.

* drain: The drain of a node ends when its client has ended an allocation that the servers had stopped before, by a lower `count`, a removed group, or a stopped job. Without a deadline it waited for ever when the allocation was still running as the drain began, or its group was removed during the drain.

* drain: While a version of a job waits at its approval gate, a node drain also moves away the allocations of a group that the version that runs does not have any more, because it was removed just before. Without a deadline the drain never ended, and after one the allocation ran on.

* deployment: A deployment ends when its group is scaled down while it runs and the allocations that are left are updated and healthy. It waited for the number of allocations from before the scaling until its progress deadline, and then failed, with `auto_revert` back to the version before.

* drain: While canaries of a version with a higher `count` wait for their promotion, a node drain, an eviction, `norca alloc move` and the state of the disruption budget go by the group of the version before, with its `count`, because no more allocations than that run. A drain took nothing until the promotion, and without a deadline it waited for ever when none came.

* disruption: The disruption budget also holds for a drain, an eviction or a move that is written while the scheduler works on the first step of a deployment. As long as a version has no deployment yet and one of its evaluations is pending, the budget keeps room for `max_parallel` allocations, as it does in a running deployment. The two together could leave fewer healthy allocations than the budget requires.

* scheduler: A new version of a system or sysbatch job with another `name` and the same ID keeps its allocations. Before, all of them were stopped and new ones started at once, whatever `max_parallel` was, and the ended ones of a sysbatch job ran again.

* scheduler: An allocation of a system job whose client is back after `max_client_disconnect` began, on a node that is not eligible, keeps running, also when the job has a new version by then. It was stopped, and nothing replaced it. When the version is the same, a change of the attributes of the node since then does not stop it either.

* scheduler: A new version of a sysbatch job no longer counts an allocation as queued on a node that is not eligible, drains or is down, where an allocation of the version before has ended. Nothing would ever place it, and it took a place of `max_parallel`.

* scheduler: An allocation of a system job that is stopped with `norca alloc stop` is replaced on its node in the same evaluation, as for service jobs, when the node is eligible and does not drain. Before, the node stayed without the job until something else evaluated it. The same holds for an allocation whose `max_client_disconnect` ends while its node is back already.

* scheduler: An allocation of a system job for whose new version its node has no room keeps running in the old version, as for a service job. The group is reported as a failed placement and as queued, an evaluation waits for room, and the update uses none of the places of `max_parallel`. Before, the allocation was stopped, nothing replaced it, and a rolling update did so node by node. The same holds when the quota refuses the new version. When only other allocations of the older version are in the way, as for a larger version under a full quota, the update waits until they are gone: stop the job first, or raise the quota.

* scheduler: The `update` block of a group of a system job is used: `max_parallel` and `stagger` hold for each group, and a group without a block of its own has that of the job. Before, only the block of the job counted, for all groups together, so a job with several groups and one block now updates `max_parallel` allocations of each group in a round.

* scheduler: A rolling update of a system job replaces at most `max_parallel` allocations of a group within `stagger`, whatever evaluates the job in the meantime: a node that changes, a new version, `norca job eval`. Before, each evaluation replaced `max_parallel` more and added a round of its own, so an update with many node events went on at a multiple of the rate. Now one evaluation waits for the next round.

* scheduler: A node whose agent starts again with another `node_pool` before it misses a heartbeat gets the system jobs of the new pool and loses those of the old one. Before, that waited for the next evaluation of each job.

* scheduler: A system job waits for a node that cannot take it because of a CSI volume that is not registered or in use, the largest number of volumes on the node, or a network policy that has to be enforced: it is queued, and it is placed when that ends. The same holds when a CSI plugin on the node starts or gets healthy. Before, the job was placed there only when something else evaluated it, and its next version stopped the running allocation.

* scheduler: The replacement of an allocation of an older version, with a sticky ephemeral disk, is not placed on its node any more when only the new version of the job names the datacenter or the node pool of that node.

* scheduler: A sysbatch job that is not finished runs also on a node that joins later, gets ready or eligible, or changes to a pool, a datacenter or attributes that fit. It is finished when at least one allocation existed, all have ended, and none waits for room on a node that can take it: its status is `dead`, and stays so until a new version is registered. A finished job does not run on a new node, whatever evaluates it, also `norca job eval` and `norca job run` with an unchanged job. Before, a new node was used only when something else evaluated the job, and then also by a finished one.

* scheduler: A sysbatch job of which no node can take any group, because of the constraints or because its pool or datacenters have none, waits for a node with the status `pending`. Before, it was `dead` at once. Once one group ran, another group without a suitable node does not keep the job open.

* scheduler: An evaluation of a system or sysbatch job names the blocked evaluation that waits for the rest, as one of a service job does: `norca job run` and `norca eval status` show it. A blocked evaluation of the job that is not needed any more is cancelled, also when a group fails because no node can take it.

* core: The allocations of a sysbatch job are not collected before it is finished. Before, the job could run again on a node where it had ended. The same holds for a batch or sysbatch allocation that was updated in place and has ended.

* scheduler: The new version of a sysbatch job that waits for room on a node still waits for it when the allocation of the older version is stopped there with `norca alloc stop`.

* scheduler: `norca job plan` of a system job counts every node on which the allocation has to wait. Before, one was missing when some nodes had no room and a CSI volume or a network policy refused others.

* scheduler: When the quota of the namespace is used up, a node that does not meet the constraints of a system job does not count as queued, and the allocation of the older version on it is stopped. Before, it kept running until the quota had room.

* scheduler: The time to place a job in a namespace with a quota grows with the number of its allocations. Before, it grew with its square: one evaluation of a system job on 5000 nodes took most of a minute, and one on 10000 nodes never ended.

* scheduler: A job of the type `system` or `sysbatch` gets a warning when it is registered, planned or validated and a group asks for a CSI volume with an access mode that one allocation or one node can have: `single-node-reader-only`, `single-node-writer`, `single-node-single-writer`, `single-node-multi-writer`, and `multi-node-single-writer` when the volume is not read only. The job runs on every suitable node, so the allocations on the other nodes wait for the volume. The job is accepted, as such a volume is right when a constraint leaves one node.

* logs: A task runs on when its log files cannot be written, as on a full disk. Its output is dropped until they can be written again, and the log of the agent says that it is, and how many bytes are missing. Before, the client stopped to read the output, so the task stopped at its next write, or got an error from it.

* csi: A call to a plugin that is not ready yet, or does not answer in time, is made again, three times at most. Before, the client was meant to do that but gave up after the first error. The mount of a volume takes 5 minutes at most in all; then the start of the allocation fails with a reason that names the volume and the plugin. A stop of the allocation ends the mount and the wait for the claim at once. An unmount that hangs no longer holds up the stop for ever, and the volume stays claimed until it is unmounted.

* docker: The last lines of a container are in its logs. Before, the collection was cut off as soon as the container had ended. Now the end of the task waits for them, for a few seconds at most. After a break of the stream of the logs, or a start of the agent that finds the logger process gone, the collection goes on from the last lines that it has, so some lines may be there twice. Before, the lines during a break were missing, and such a start collected the whole output again. An error of the Docker daemon no longer ends the collection for good.

* logs: A file in the log directory whose name only begins like a log file, such as `web.stdout.x` or `web.stdout.07`, is not counted as one of the log files, and no longer puts an error into the log of the agent at each rotation.

* csi: A plugin that lists a volume or a snapshot without its data no longer ends the client: the entry is left out, with a warning. A plugin that answers the creation of a volume or a snapshot without an ID gets an error. Before, a volume was stored that could not be used. The topologies of a created volume no longer begin with empty entries.

* devices: A device plugin may answer a reservation without data, when its device needs nothing in the container. Before, that ended the client. Statistics of a device without a time or without details are shown, and no longer end `norca node status`.

* plugins: A driver or device plugin that does not answer no longer blocks the agent or a task for ever. The plugin has one minute to describe itself, and 5 minutes to take its configuration or to reserve devices; the error names the call. A stop of the task ends the wait for a reservation at once.

* csi: A plugin that needs more than a second to say its name is no longer killed. It has the `health_timeout` of its task for that, as for its health check, and is asked again after an error.

* csi: A volume is unstaged on a client only when no allocation there uses it any more. Before, the stop of one allocation could unstage it under another one, after a restart of the client, after an update of the node plugin, or when the allocations had `mount_options`. The statistics of a volume also go on after a restart of the client or an update of the plugin.

* client: A task that empties its `secrets` directory, or its shared `alloc` directory, no longer makes the client mount the directory a second time at the next start of the client or the task. The secrets were hidden and reported as lost, and the directory of the allocation could not be removed. The file `.nomad-mount` is not in the `secrets` directory any more.

* client: A source of `chroot_env` that the client cannot read, such as one on a network file system that is away, fails the start of the task with the reason. Before, it ended the client.

* client: The data of a previous allocation on another node (`ephemeral_disk { migrate = true }`) is moved also when it holds a Unix socket, a fifo or a device, which are left out, and when a task of the group never started. Before, the new allocation started without any of its data.

* client: The children of a `raw_exec` or `qemu` task end with the task on a node with cgroups v2 and without systemd, such as Alpine Linux or an agent in a container. Before, only the main process ended, and the rest went on running after the allocation had stopped.

* client: On cgroups v2 the start of a task waits for its cgroup for as long as it takes. When the cgroup came later than 0.1 seconds, the start failed after its whole time limit.

* client: On cgroups v1 a task with reserved cores starts again once the error of its cgroup is gone. Before, each later start failed with the old error.

* client: Requests for the statistics of the host right after the start of the client, before the first collection, can no longer end the client or bring wrong first values.

* csi: The controller plugin gets the `secrets` of a volume also when the volume is detached from a node. With a plugin that needs them, no detach worked, and the volume could not move to another node.

* csi: Many starts or stops of plugin tasks at the same time can no longer block the registration of plugins and all mounts of volumes on a client until it is restarted.

* csi: A mount no longer waits its whole time limit for a plugin whose allocation was replaced before it had answered; it goes on with the new one.

* client: A new list of servers that arrives while the client looks for a server that answers is no longer replaced with the old one.

* client: The CPU use of a node no longer counts the time of its virtual machines twice, and the time in which a CPU waits for a disk counts as idle.

* docker: A task goes on when the connection to the Docker daemon ends while its container runs, such as during an upgrade of Docker with `live-restore`. The driver asks again until the daemon says that the container has ended, and stops the container then when a stop did not reach the daemon. Before, the task was taken for ended, its container ran on without anybody watching it, and a second one could be started beside it.

* docker: A container that the driver could not remove because the Docker daemon did not answer is removed later with the dangling containers. Before, the driver went on to count it as in use, and it ran until the client was restarted.

* client: A driver or device plugin that fails is tried again, with a wait that grows from 5 seconds to 2 minutes, whatever failed: its start, a call, or one error that it reported. Before, a plugin that did not start at once, and a device plugin after its first error, were not used again until the client was restarted, a plugin that ended after each start was started again without a pause, and the client could panic at its shutdown.

* client: A node does not wait up to 50 seconds any more for a driver or device plugin that does not start.

* docker: The pause container of an allocation is not taken for a dangling one, and removed after some minutes with the network of the allocation, when the Docker daemon starts after the client. One that does not start is removed at once.

* docker: Each container of a task and each pause container carries the ID of the node in the label `com.hashicorp.nomad.node_id`, also without `extra_labels`. The removal of dangling containers only removes containers with the ID of its own node. Before, it removed those of another client that used the same Docker daemon, and any container that looked like one of a task.

* docker: With `gc.image`, the image of a task that ran while the client was restarted is removed after the task as well.

* docker: A container that does not start is removed with the anonymous volumes that Docker has made for it, as one that ran is. So are dangling containers.

* docker: On a node with cgroups v1, a task with `cpuset_cpus` runs on these CPUs. When the container of a task cannot be put on its CPUs, it is removed.

* docker: An image that is given with a tag and a digest, such as `app:1.2@sha256:...`, is pulled by its digest. Before, it was pulled by its tag, and the task did not start once the tag had moved.

* docker: A credential helper has one minute to answer. After that the start of the task fails and is tried again; before, a task waited for ever and could not be stopped. The user name `<token>` in the answer of a helper marks an identity token, as for the command line of Docker.

* docker: A script check or a `change_script` that fails does not count as passed any more when Docker reports the end of its output before its exit code.

* docker: A task with a `kill_signal` is stopped also when the signal could not be sent, for example because the Docker daemon is slow.

* docker: A Docker daemon that takes connections but does not answer makes the driver unhealthy after 10 seconds instead of 5 minutes. A GPU runtime that Docker does not have any more is not used until the client is restarted.

* docker: Tasks that wait for the same image at the same time have their own `image_pull_timeout` each. The pull goes on as long as one of them waits for it. Before, the limit of the first one ended it for all.

* docker: A stopped container of the client that could not be removed with its task, for example because its file system was busy, is removed later by the removal of dangling containers (`gc.dangling_containers`). Before, it stayed for good. With `gc.container = false` stopped containers are kept as before.

REMOVED:

* jobs: Multi-region jobs are removed: a job runs in one region. The `multiregion` block, the `blocked` and `unblocking` deployment statuses, `norca deployment unblock` and `norca job stop -global` are gone.

## 1.6.5 (December 13, 2023)

BUG FIXES:

* cli: Fix a bug in the `var put` command which prevented combining items as CLI arguments and other parameters as flags [[GH-19423](https://github.com/hashicorp/nomad/issues/19423)]
* client: remove incomplete allocation entries from client state database during client restarts [[GH-16638](https://github.com/hashicorp/nomad/issues/16638)]
* connect: Fixed a bug where deployments would not wait for Connect sidecar task health checks to pass [[GH-19334](https://github.com/hashicorp/nomad/issues/19334)]
* consul: uses token namespace to fetch policies for verification [[GH-18516](https://github.com/hashicorp/nomad/issues/18516)]
* csi: Added validation to `csi_plugin` blocks to prevent `stage_publish_base_dir` from being a subdirectory of `mount_dir` [[GH-19441](https://github.com/hashicorp/nomad/issues/19441)]
* metrics: Revert upgrade of `go-metrics` to fix an issue where metrics from dependencies, such as raft, were no longer emitted [[GH-19375](https://github.com/hashicorp/nomad/issues/19375)]

## 1.6.4 (December 07, 2023)

BREAKING CHANGES:

* core: Honor job's namespace when checking `distinct_hosts` feasibility [[GH-19004](https://github.com/hashicorp/nomad/issues/19004)]

SECURITY:

* build: Update to go1.21.4 to resolve Windows path validation CVE in Go [[GH-19013](https://github.com/hashicorp/nomad/issues/19013)]
* build: Update to go1.21.5 to resolve Windows path validation CVE in Go [[GH-19320](https://github.com/hashicorp/nomad/issues/19320)]

IMPROVEMENTS:

* cli: Add file prediction for operator raft/snapshot commands [[GH-18901](https://github.com/hashicorp/nomad/issues/18901)]
* ui: color-code node and server status cells [[GH-18318](https://github.com/hashicorp/nomad/issues/18318)]
* ui: show plan output warnings alongside placement failures and dry-run info when running a job through the web ui [[GH-19225](https://github.com/hashicorp/nomad/issues/19225)]

BUG FIXES:

* agent: Correct websocket status code handling [[GH-19172](https://github.com/hashicorp/nomad/issues/19172)]
* api: Fix panic in `Allocation.Stub` method when `Job` is unset [[GH-19115](https://github.com/hashicorp/nomad/issues/19115)]
* cli: Fixed a bug that caused the `nomad job restart` command to miscount the allocations to restart [[GH-19155](https://github.com/hashicorp/nomad/issues/19155)]
* cli: Fixed a panic when the `nomad job restart` command received an interrupt signal while waiting for an answer [[GH-19154](https://github.com/hashicorp/nomad/issues/19154)]
* cli: Fixed the `nomad job restart` command to create replacements for batch and system jobs and to prevent sysbatch jobs from being rescheduled since they never create replacements [[GH-19147](https://github.com/hashicorp/nomad/issues/19147)]
* client: Fixed a bug where client API calls would fail incorrectly with permission denied errors when using ACL tokens with dangling policies [[GH-18972](https://github.com/hashicorp/nomad/issues/18972)]
* core: Fix incorrect submit time for stopped jobs [[GH-18967](https://github.com/hashicorp/nomad/issues/18967)]
* ui: Fixed an issue where purging a job with a namespace did not process correctly [[GH-19139](https://github.com/hashicorp/nomad/issues/19139)]
* ui: fix an issue where starting a stopped job with default-less variables would not retain those variables when done via the job page start button in the web ui [[GH-19220](https://github.com/hashicorp/nomad/issues/19220)]
* ui: fix the job auto-linked variable path name when user lacks variable write permissions [[GH-18598](https://github.com/hashicorp/nomad/issues/18598)]
* variables: Fixed a bug where poststop tasks were not allowed access to Variables [[GH-19270](https://github.com/hashicorp/nomad/issues/19270)]
* vault: Fixed a bug where poststop tasks would not get a Vault token [[GH-19268](https://github.com/hashicorp/nomad/issues/19268)]
* vault: Fixed an issue that could cause Nomad to attempt to renew a Vault token that is already expired [[GH-18985](https://github.com/hashicorp/nomad/issues/18985)]

## 1.6.3 (October 30, 2023)

SECURITY:

* build: Update to Go 1.21.3 [[GH-18717](https://github.com/hashicorp/nomad/issues/18717)]

IMPROVEMENTS:

* agent: Added config option to enable file and line log detail [[GH-18768](https://github.com/hashicorp/nomad/issues/18768)]
* api: Added support for the `log_include_location` query parameter within the
`/v1/agent/monitor` HTTP endpoint [[GH-18795](https://github.com/hashicorp/nomad/issues/18795)]
* cli: Add `-prune` flag to `nomad operator force-leave` command [[GH-18463](https://github.com/hashicorp/nomad/issues/18463)]
* cli: Added `log-include-location` flag to the `monitor` command [[GH-18795](https://github.com/hashicorp/nomad/issues/18795)]
* cli: Added `log-include-location` flag to the `operator debug` command [[GH-18795](https://github.com/hashicorp/nomad/issues/18795)]
* csi: add ability to expand the size of volumes for plugins that support it [[GH-18359](https://github.com/hashicorp/nomad/issues/18359)]
* template: reduce memory usage associated with communicating with the Nomad API [[GH-18524](https://github.com/hashicorp/nomad/issues/18524)]
* ui: observe a token's roles' rules in the UI and add an interface for managing tokens, roles, and policies [[GH-17770](https://github.com/hashicorp/nomad/issues/17770)]

BUG FIXES:

* build: Add `timetzdata` Go build tag on Windows binaries to embed time zone data so periodic jobs are able to specify a time zone value on Windows environments [[GH-18676](https://github.com/hashicorp/nomad/issues/18676)]
* cli: Fixed an unexpected behavior of the `nomad acl token update` command that could cause a management token to be downgraded to client on update [[GH-18689](https://github.com/hashicorp/nomad/issues/18689)]
* cli: Use same offset when following single or multiple alloc logs [[GH-18604](https://github.com/hashicorp/nomad/issues/18604)]
* cli: ensure HCL env vars are added to the job submission object in the `job run` command [[GH-18832](https://github.com/hashicorp/nomad/issues/18832)]
* client: ensure null dynamic node metadata values are removed from memory [[GH-18664](https://github.com/hashicorp/nomad/issues/18664)]
* client: prevent tasks from starting without the prestart hooks running [[GH-18662](https://github.com/hashicorp/nomad/issues/18662)]
* metrics: Fixed a bug where CPU counters could report errors for negative values [[GH-18835](https://github.com/hashicorp/nomad/issues/18835)]
* scaling: Unblock blocking queries to /v1/job/{job-id}/scale if the job goes away [[GH-18637](https://github.com/hashicorp/nomad/issues/18637)]
* scheduler (Enterprise): auto-unblock evals with associated quotas when node resources are freed up [[GH-18838](https://github.com/hashicorp/nomad/issues/18838)]
* scheduler: Ensure duplicate allocation IDs are tracked and fixed when performing job updates [[GH-18873](https://github.com/hashicorp/nomad/issues/18873)]
* server: Fixed a bug where Raft server configuration parameters were not correctly merged [[GH-18494](https://github.com/hashicorp/nomad/issues/18494)]
* services: use interpolated address when performing nomad service health checks [[GH-18584](https://github.com/hashicorp/nomad/issues/18584)]
* ui: using start/stop from the job page in the UI will no longer fail when the job lacks HCL submission data [[GH-18621](https://github.com/hashicorp/nomad/issues/18621)]

## 1.6.2 (September 13, 2023)

IMPROVEMENTS:

* build: Update to Go 1.21.0 [[GH-18184](https://github.com/hashicorp/nomad/issues/18184)]
* cli: support wildcard namespaces in alloc subcommands when the `-job` flag is used [[GH-18095](https://github.com/hashicorp/nomad/issues/18095)]
* config: Added an option to configure how many historic versions of jobs are retained in the state store [[GH-17939](https://github.com/hashicorp/nomad/issues/17939)]
* consul/connect: Added support for `DestinationPeer`, `DestinationType`, `LocalBindSocketPath`, and `LocalBindSocketMode` in upstream block [[GH-16745](https://github.com/hashicorp/nomad/issues/16745)]
* jobspec: Add 'crons' field for multiple `cron` expressions [[GH-17858](https://github.com/hashicorp/nomad/issues/17858)]
* jobspec: Add new parameter `render_templates` for `restart` block to allow explicit re-render of templates on task restart. The default value is `false` and is fully backward compatible [[GH-18054](https://github.com/hashicorp/nomad/issues/18054)]
* jobspec: add `node_pool` as a valid field [[GH-18366](https://github.com/hashicorp/nomad/issues/18366)]
* raft: remove use of deprecated Leader func [[GH-18352](https://github.com/hashicorp/nomad/issues/18352)]
* status: go-getter failure reason now shown in `alloc status` [[GH-18444](https://github.com/hashicorp/nomad/issues/18444)]
* ui: Added configurable content security policy header [[GH-18085](https://github.com/hashicorp/nomad/issues/18085)]
* ui: adds a new Variables page to all job pages [[GH-17964](https://github.com/hashicorp/nomad/issues/17964)]
* ui: adds keyboard commands for pagination on lists using [[ and ]] [[GH-18210](https://github.com/hashicorp/nomad/issues/18210)]
* ui: sort variable key/values alphabetically by key when editing [[GH-18051](https://github.com/hashicorp/nomad/issues/18051)]
* ui: trim variable path names before saving [[GH-18198](https://github.com/hashicorp/nomad/issues/18198)]

BUG FIXES:

* acl: Fixed a bug where ACL tokens linked to ACL roles containing duplicate policies would cause erronous permission denined responses [[GH-18419](https://github.com/hashicorp/nomad/issues/18419)]
* cli: Add missing help message for the `-consul-namespace` flag in the `nomad job run` command [[GH-18081](https://github.com/hashicorp/nomad/issues/18081)]
* cli: Fix panic in `alloc logs` command when receiving empty stdout or stderr log frames [[GH-17815](https://github.com/hashicorp/nomad/issues/17815)]
* cli: Fixed a bug that prevented CSI volumes in namespaces other than `default` from being displayed in the `nomad node status -verbose` output [[GH-17925](https://github.com/hashicorp/nomad/issues/17925)]
* cli: Snapshot name is required in `volume snapshot create` command [[GH-17958](https://github.com/hashicorp/nomad/issues/17958)]
* client: Fixed a bug where the state of poststop tasks could be corrupted by client gc [[GH-17971](https://github.com/hashicorp/nomad/issues/17971)]
* client: Ignore stale server updates to prevent GCing allocations that should be running [[GH-18269](https://github.com/hashicorp/nomad/issues/18269)]
* client: return 404 instead of 500 when trying to access logs and files from allocations that have been garbage collected [[GH-18232](https://github.com/hashicorp/nomad/issues/18232)]
* core: Fixed a bug where exponential backoff could result in excessive CPU usage [[GH-18200](https://github.com/hashicorp/nomad/issues/18200)]
* csi: fixed a bug that could case a panic when deleting volumes [[GH-18234](https://github.com/hashicorp/nomad/issues/18234)]
* fingerprint: fix 'default' alias not being added to interface specified by network_interface [[GH-18096](https://github.com/hashicorp/nomad/issues/18096)]
* jobspec: Add diff for Task Group scaling block [[GH-18332](https://github.com/hashicorp/nomad/issues/18332)]
* migration: Fixed a bug where previous alloc logs were destroyed when migrating ephemeral_disk on the same client [[GH-18108](https://github.com/hashicorp/nomad/issues/18108)]
* scheduler: Fixed a bug where device IDs were not correctly filtered in constraints [[GH-18141](https://github.com/hashicorp/nomad/issues/18141)]
* services: Add validation message when `tls_skip_verify` is set to `true` on a Nomad service [[GH-18333](https://github.com/hashicorp/nomad/issues/18333)]
* ui: maintain HCL2 jobspec when using Start Job in the web ui [[GH-18120](https://github.com/hashicorp/nomad/issues/18120)]
* ui: search results are no longer overridden by sorting preferences on the jobs index page [[GH-18053](https://github.com/hashicorp/nomad/issues/18053)]

## 1.6.1 (July 21, 2023)

IMPROVEMENTS:

* cli: Display volume namespace on `nomad volume status` and `nomad node status` output [[GH-17911](https://github.com/hashicorp/nomad/issues/17911)]
* cpustats: Use config "cpu_total_compute" (if set) for all CPU statistics [[GH-17628](https://github.com/hashicorp/nomad/issues/17628)]
* metrics: Add `allocs.memory.max_allocated` to report the value of tasks' `memory_max` resource value [[GH-17938](https://github.com/hashicorp/nomad/issues/17938)]
* ui: added a button to copy variable path to clipboard [[GH-17935](https://github.com/hashicorp/nomad/issues/17935)]
* ui: adds a keyboard shortcut for Create Variable [[GH-17932](https://github.com/hashicorp/nomad/issues/17932)]
* ui: if a job is remotely purged while you're actively on it, it will let you know and re-route you to the index page [[GH-17915](https://github.com/hashicorp/nomad/issues/17915)]
* ui: indicate that nomad/jobs as a variable path is auto-accessible by all nomad jobs [[GH-17933](https://github.com/hashicorp/nomad/issues/17933)]

BUG FIXES:

* core: Fixed a bug where namespaces were not canonicalized on snapshot restore, resulting in potential nil access panic [[GH-18017](https://github.com/hashicorp/nomad/issues/18017)]
* csi: Fixed a bug in sending concurrent requests to CSI controller plugins by serializing them per plugin [[GH-17996](https://github.com/hashicorp/nomad/issues/17996)]
* csi: Fixed a bug where CSI controller requests could be sent to unhealthy plugins [[GH-17996](https://github.com/hashicorp/nomad/issues/17996)]
* csi: Fixed a bug where CSI controller requests could not be sent to controllers on nodes ineligible for scheduling [[GH-17996](https://github.com/hashicorp/nomad/issues/17996)]
* services: Fixed a bug that prevented passing query parameters in Nomad native service discovery HTTP health check paths [[GH-17936](https://github.com/hashicorp/nomad/issues/17936)]
* ui: Fixed a bug that could cause an error when accessing a region running versions of Nomad prior to 1.6.0 [[GH-18021](https://github.com/hashicorp/nomad/issues/18021)]
* ui: Fixed a bug that prevented nodes from being filtered by the "Ineligible" and "Draining" state filters [[GH-17940](https://github.com/hashicorp/nomad/issues/17940)]
* ui: Fixed error handling for cross-region requests when the receiving region does not implement the endpoint being requested [[GH-18020](https://github.com/hashicorp/nomad/issues/18020)]

## 1.6.0 (July 18, 2023)

FEATURES:

* **Node Pools**: Allow cluster operators to partition Nomad clients and control which jobs are allowed to run in each pool. [[GH-11041](https://github.com/hashicorp/nomad/issues/11041)]

BREAKING CHANGES:

* acl: Job evaluate endpoint now requires `submit-job` instead of `read-job` capability [[GH-16463](https://github.com/hashicorp/nomad/issues/16463)]

SECURITY:

* acl: Fixed a bug where a namespace ACL policy without label was applied to an unexpected namespace. [CVE-2023-3072](https://cve.mitre.org/cgi-bin/cvename.cgi?name=CVE-2023-3072) [[GH-17908](https://github.com/hashicorp/nomad/issues/17908)]
* search: Fixed a bug where ACL did not filter plugin and variable names in search endpoint. [CVE-2023-3300](https://cve.mitre.org/cgi-bin/cvename.cgi?name=CVE-2023-3300) [[GH-17906](https://github.com/hashicorp/nomad/issues/17906)]
* sentinel (Enterprise): Fixed a bug where ACL tokens could be exfiltrated via Sentinel logs [CVE-2023-3299](https://cve.mitre.org/cgi-bin/cvename.cgi?name=CVE-2023-3299) [[GH-17907](https://github.com/hashicorp/nomad/issues/17907)]

IMPROVEMENTS:

* agent: Display server node ID in agent configuration at startup [[GH-17084](https://github.com/hashicorp/nomad/issues/17084)]
* api: enable support for storing original job source [[GH-16763](https://github.com/hashicorp/nomad/issues/16763)]
* api: return a structured error for unexpected responses [[GH-16743](https://github.com/hashicorp/nomad/issues/16743)]
* build: Publish official Docker images with the Nomad CLI [[GH-17017](https://github.com/hashicorp/nomad/issues/17017)]
* checks: Added support for Consul check field tls_server_name [[GH-17334](https://github.com/hashicorp/nomad/issues/17334)]
* cli: Add `-quiet` flag to `nomad var init` command [[GH-17526](https://github.com/hashicorp/nomad/issues/17526)]
* cli: Add check for missing host volume `path` in `nomad config validate` command [[GH-17393](https://github.com/hashicorp/nomad/issues/17393)]
* cli: Add leader status to output of `nomad server members -json` [[GH-17138](https://github.com/hashicorp/nomad/issues/17138)]
* cli: Add the ability to customize the details of the CA when running `nomad tls ca create` [[GH-17309](https://github.com/hashicorp/nomad/issues/17309)]
* cli: Sort output by Node name of the command `nomad operator raft list-peers` [[GH-16221](https://github.com/hashicorp/nomad/issues/16221)]
* cli: `job plan` help text for running the plan now includes the `-namespace` flag [[GH-16243](https://github.com/hashicorp/nomad/issues/16243)]
* client: check kernel module in `/sys/module` to help with WSL2 bridge networking [[GH-17306](https://github.com/hashicorp/nomad/issues/17306)]
* client: de-duplicate allocation client status updates and prevent allocation client status updates from being sent until clients have first synchronized with the server [[GH-17074](https://github.com/hashicorp/nomad/issues/17074)]
* client: prioritize allocation updates to reduce Raft and RPC load [[GH-17354](https://github.com/hashicorp/nomad/issues/17354)]
* cni: Ensure to setup CNI addresses in deterministic order [[GH-17766](https://github.com/hashicorp/nomad/issues/17766)]
* connect: Auto detect when to use podman for connect sidecar proxies [[GH-17065](https://github.com/hashicorp/nomad/issues/17065)]
* connect: do not restrict automatic envoy versioning to docker driver [[GH-17041](https://github.com/hashicorp/nomad/issues/17041)]
* connect: use full docker.io prefixed name for envoy image references [[GH-17045](https://github.com/hashicorp/nomad/issues/17045)]
* deploymentwatcher: Allow deployments to fail early when running out of reschedule attempts [[GH-17341](https://github.com/hashicorp/nomad/issues/17341)]
* deps: Updated Vault SDK to 0.9.0 [[GH-17281](https://github.com/hashicorp/nomad/issues/17281)]
* deps: Updated consul-template to v0.31.0 [[GH-16908](https://github.com/hashicorp/nomad/issues/16908)]
* deps: update docker to 23.0.3 [[GH-16862](https://github.com/hashicorp/nomad/issues/16862)]
* deps: update github.com/hashicorp/raft from 1.3.11 to 1.5.0 [[GH-17421](https://github.com/hashicorp/nomad/issues/17421)]
* deps: update go.etcd.io/bbolt from 1.3.6 to 1.3.7 [[GH-16228](https://github.com/hashicorp/nomad/issues/16228)]
* docker: Add `group_add` configuration [[GH-17313](https://github.com/hashicorp/nomad/issues/17313)]
* docker: Added option for labeling container with parent job ID of periodic/dispatch jobs [[GH-17843](https://github.com/hashicorp/nomad/issues/17843)]
* drivers: Add `DisableLogCollection` to task driver capabilities interface [[GH-17196](https://github.com/hashicorp/nomad/issues/17196)]
* metrics: add "total_ticks_count" counter for allocs/host CPU usage [[GH-17579](https://github.com/hashicorp/nomad/issues/17579)]
* runtime: Added 'os.build' attribute to node fingerprint on windows os [[GH-17576](https://github.com/hashicorp/nomad/issues/17576)]
* ui: Added a new Job Status Panel that helps show allocation status throughout a deployment and in steady state [[GH-16134](https://github.com/hashicorp/nomad/issues/16134)]
* ui: Adds a Download as .nomad.hcl button to jobspec editing in the UI [[GH-17752](https://github.com/hashicorp/nomad/issues/17752)]
* ui: Job status and deployment redesign [[GH-16932](https://github.com/hashicorp/nomad/issues/16932)]
* ui: Restyles "toast" notifications in the web UI with the Helios Design System [[GH-16099](https://github.com/hashicorp/nomad/issues/16099)]
* ui: add tooltips to the node and datacenter labels in the Topology page [[GH-17647](https://github.com/hashicorp/nomad/issues/17647)]
* ui: adds a toggle and localStorage property to Word Wrap logs and job definitions [[GH-17754](https://github.com/hashicorp/nomad/issues/17754)]
* ui: adds keyboard nav for switching between regions by pressing "r 1", "r 2", etc. [[GH-17169](https://github.com/hashicorp/nomad/issues/17169)]
* ui: affix page header to the top of the browser window to handle browser extension push-down gracefully [[GH-17783](https://github.com/hashicorp/nomad/issues/17783)]
* ui: change token input type from text to password [[GH-17345](https://github.com/hashicorp/nomad/issues/17345)]
* ui: remove namespace, type, and priority columns from child job table [[GH-17645](https://github.com/hashicorp/nomad/issues/17645)]
* vault: Add new configuration `disable_file` to prevent access to the Vault token by tasks that use `image` filesystem isolation [[GH-13343](https://github.com/hashicorp/nomad/issues/13343)]

DEPRECATIONS:

* envoy: remove support for envoy fallback image [[GH-17044](https://github.com/hashicorp/nomad/issues/17044)]

BUG FIXES:

* api: Fixed a bug that caused a panic when calling the `Jobs().Plan()` function with a job missing an ID [[GH-17689](https://github.com/hashicorp/nomad/issues/17689)]
* api: add missing constant for unknown allocation status [[GH-17726](https://github.com/hashicorp/nomad/issues/17726)]
* api: add missing field NetworkStatus for Allocation [[GH-17280](https://github.com/hashicorp/nomad/issues/17280)]
* cgroups: Fixed a bug removing all DevicesSets when alloc is created/removed [[GH-17535](https://github.com/hashicorp/nomad/issues/17535)]
* cli: Fix a panic in the `nomad job restart` command when monitoring replacement allocations [[GH-17346](https://github.com/hashicorp/nomad/issues/17346)]
* cli: Output error messages during deployment monitoring [[GH-17348](https://github.com/hashicorp/nomad/issues/17348)]
* client: Fixed a bug where Nomad incorrectly wrote to memory swappiness cgroup on old kernels [[GH-17625](https://github.com/hashicorp/nomad/issues/17625)]
* client: Fixed a bug where agent would panic during drain incurred by shutdown [[GH-17450](https://github.com/hashicorp/nomad/issues/17450)]
* client: fixed a bug that prevented Nomad from fingerprinting Consul 1.13.8 correctly [[GH-17349](https://github.com/hashicorp/nomad/issues/17349)]
* consul: Fixed a bug where Nomad would repeatedly try to revoke successfully revoked SI tokens [[GH-17847](https://github.com/hashicorp/nomad/issues/17847)]
* core: Fix panic around client deregistration and pending heartbeats [[GH-17316](https://github.com/hashicorp/nomad/issues/17316)]
* core: fixed a bug that caused job validation to fail when a task with `kill_timeout` was placed inside a group with `update.progress_deadline` set to 0 [[GH-17342](https://github.com/hashicorp/nomad/issues/17342)]
* csi: Fixed a bug where CSI volumes would fail to restore during client restarts [[GH-17840](https://github.com/hashicorp/nomad/issues/17840)]
* docker: Fixed a bug where network pause container would not be removed after node restart [[GH-17455](https://github.com/hashicorp/nomad/issues/17455)]
* drivers/docker: Fixed a bug where long-running docker operations would incorrectly timeout [[GH-17731](https://github.com/hashicorp/nomad/issues/17731)]
* identity: Fixed a bug where workload identities for periodic and dispatch jobs would not have access to their parent job's ACL policy [[GH-17018](https://github.com/hashicorp/nomad/issues/17018)]
* replication: Fix a potential panic when a non-authoritative region is upgraded and a server with the new version becomes the leader. [[GH-17476](https://github.com/hashicorp/nomad/issues/17476)]
* scheduler: Fixed a panic when a node has only one configured dynamic port [[GH-17619](https://github.com/hashicorp/nomad/issues/17619)]
* tls: Fixed a bug where the `nomad tls cert` command did not create certificates with the correct SANs for them to work with non default domain and region names. [[GH-16959](https://github.com/hashicorp/nomad/issues/16959)]
* ui: dont show a service as healthy when its parent allocation stops running [[GH-17465](https://github.com/hashicorp/nomad/issues/17465)]
* ui: fix a mirage-only issue where our mock token logs repeated unnecessarily [[GH-17010](https://github.com/hashicorp/nomad/issues/17010)]
* ui: fixed a handful of UX-related bugs during variable editing [[GH-17319](https://github.com/hashicorp/nomad/issues/17319)]
* ui: fixes an issue where the allocations table on child (periodic, parameterized) job pages wouldn't update when accessed via their parent [[GH-17214](https://github.com/hashicorp/nomad/issues/17214)]
* ui: preserve newlines when displaying shown variables in non-json mode [[GH-17343](https://github.com/hashicorp/nomad/issues/17343)]

## 1.6.0 (Unreleased)

FEATURES:

* **Node Pools**: Allow cluster operators to partition Nomad clients and control which jobs are allowed to run in each pool. [[GH-11041](https://github.com/hashicorp/nomad/issues/11041)]

BREAKING CHANGES:

* acl: Job evaluate endpoint now requires `submit-job` instead of `read-job` capability [[GH-16463](https://github.com/hashicorp/nomad/issues/16463)]

IMPROVEMENTS:

* agent: Display server node ID in agent configuration at startup [[GH-17084](https://github.com/hashicorp/nomad/issues/17084)]
* api: enable support for storing original job source [[GH-16763](https://github.com/hashicorp/nomad/issues/16763)]
* api: return a structured error for unexpected responses [[GH-16743](https://github.com/hashicorp/nomad/issues/16743)]
* build: Publish official Docker images with the Nomad CLI [[GH-17017](https://github.com/hashicorp/nomad/issues/17017)]
* checks: Added support for Consul check field tls_server_name [[GH-17334](https://github.com/hashicorp/nomad/issues/17334)]
* cli: Add `-quiet` flag to `nomad var init` command [[GH-17526](https://github.com/hashicorp/nomad/issues/17526)]
* cli: Add check for missing host volume `path` in `nomad config validate` command [[GH-17393](https://github.com/hashicorp/nomad/issues/17393)]
* cli: Add leader status to output of `nomad server members -json` [[GH-17138](https://github.com/hashicorp/nomad/issues/17138)]
* cli: Add the ability to customize the details of the CA when running `nomad tls ca create` [[GH-17309](https://github.com/hashicorp/nomad/issues/17309)]
* cli: Sort output by Node name of the command `nomad operator raft list-peers` [[GH-16221](https://github.com/hashicorp/nomad/issues/16221)]
* cli: `job plan` help text for running the plan now includes the `-namespace` flag [[GH-16243](https://github.com/hashicorp/nomad/issues/16243)]
* client: check kernel module in `/sys/module` to help with WSL2 bridge networking [[GH-17306](https://github.com/hashicorp/nomad/issues/17306)]
* client: de-duplicate allocation client status updates and prevent allocation client status updates from being sent until clients have first synchronized with the server [[GH-17074](https://github.com/hashicorp/nomad/issues/17074)]
* client: prioritize allocation updates to reduce Raft and RPC load [[GH-17354](https://github.com/hashicorp/nomad/issues/17354)]
* cni: Ensure to setup CNI addresses in deterministic order [[GH-17766](https://github.com/hashicorp/nomad/issues/17766)]
* connect: Auto detect when to use podman for connect sidecar proxies [[GH-17065](https://github.com/hashicorp/nomad/issues/17065)]
* connect: do not restrict automatic envoy versioning to docker driver [[GH-17041](https://github.com/hashicorp/nomad/issues/17041)]
* connect: use full docker.io prefixed name for envoy image references [[GH-17045](https://github.com/hashicorp/nomad/issues/17045)]
* deploymentwatcher: Allow deployments to fail early when running out of reschedule attempts [[GH-17341](https://github.com/hashicorp/nomad/issues/17341)]
* deps: Updated Vault SDK to 0.9.0 [[GH-17281](https://github.com/hashicorp/nomad/issues/17281)]
* deps: Updated consul-template to v0.31.0 [[GH-16908](https://github.com/hashicorp/nomad/issues/16908)]
* deps: update docker to 23.0.3 [[GH-16862](https://github.com/hashicorp/nomad/issues/16862)]
* deps: update github.com/hashicorp/raft from 1.3.11 to 1.5.0 [[GH-17421](https://github.com/hashicorp/nomad/issues/17421)]
* deps: update go.etcd.io/bbolt from 1.3.6 to 1.3.7 [[GH-16228](https://github.com/hashicorp/nomad/issues/16228)]
* docker: Add `group_add` configuration [[GH-17313](https://github.com/hashicorp/nomad/issues/17313)]
* docker: Added option for labeling container with parent job ID of periodic/dispatch jobs [[GH-17843](https://github.com/hashicorp/nomad/issues/17843)]
* drivers: Add `DisableLogCollection` to task driver capabilities interface [[GH-17196](https://github.com/hashicorp/nomad/issues/17196)]
* metrics: add "total_ticks_count" counter for allocs/host CPU usage [[GH-17579](https://github.com/hashicorp/nomad/issues/17579)]
* runtime: Added 'os.build' attribute to node fingerprint on windows os [[GH-17576](https://github.com/hashicorp/nomad/issues/17576)]
* ui: Added a new Job Status Panel that helps show allocation status throughout a deployment and in steady state [[GH-16134](https://github.com/hashicorp/nomad/issues/16134)]
* ui: Adds a Download as .nomad.hcl button to jobspec editing in the UI [[GH-17752](https://github.com/hashicorp/nomad/issues/17752)]
* ui: Job status and deployment redesign [[GH-16932](https://github.com/hashicorp/nomad/issues/16932)]
* ui: Restyles "toast" notifications in the web UI with the Helios Design System [[GH-16099](https://github.com/hashicorp/nomad/issues/16099)]
* ui: add tooltips to the node and datacenter labels in the Topology page [[GH-17647](https://github.com/hashicorp/nomad/issues/17647)]
* ui: adds a toggle and localStorage property to Word Wrap logs and job definitions [[GH-17754](https://github.com/hashicorp/nomad/issues/17754)]
* ui: adds keyboard nav for switching between regions by pressing "r 1", "r 2", etc. [[GH-17169](https://github.com/hashicorp/nomad/issues/17169)]
* ui: affix page header to the top of the browser window to handle browser extension push-down gracefully [[GH-17783](https://github.com/hashicorp/nomad/issues/17783)]
* ui: change token input type from text to password [[GH-17345](https://github.com/hashicorp/nomad/issues/17345)]
* ui: remove namespace, type, and priority columns from child job table [[GH-17645](https://github.com/hashicorp/nomad/issues/17645)]
* vault: Add new configuration `disable_file` to prevent access to the Vault token by tasks that use `image` filesystem isolation [[GH-13343](https://github.com/hashicorp/nomad/issues/13343)]

DEPRECATIONS:

* envoy: remove support for envoy fallback image [[GH-17044](https://github.com/hashicorp/nomad/issues/17044)]

BUG FIXES:

* api: Fixed a bug that caused a panic when calling the `Jobs().Plan()` function with a job missing an ID [[GH-17689](https://github.com/hashicorp/nomad/issues/17689)]
* api: add missing constant for unknown allocation status [[GH-17726](https://github.com/hashicorp/nomad/issues/17726)]
* api: add missing field NetworkStatus for Allocation [[GH-17280](https://github.com/hashicorp/nomad/issues/17280)]
* cgroups: Fixed a bug removing all DevicesSets when alloc is created/removed [[GH-17535](https://github.com/hashicorp/nomad/issues/17535)]
* cli: Fix a panic in the `nomad job restart` command when monitoring replacement allocations [[GH-17346](https://github.com/hashicorp/nomad/issues/17346)]
* cli: Output error messages during deployment monitoring [[GH-17348](https://github.com/hashicorp/nomad/issues/17348)]
* client: Fixed a bug where Nomad incorrectly wrote to memory swappiness cgroup on old kernels [[GH-17625](https://github.com/hashicorp/nomad/issues/17625)]
* client: Fixed a bug where agent would panic during drain incurred by shutdown [[GH-17450](https://github.com/hashicorp/nomad/issues/17450)]
* client: fixed a bug that prevented Nomad from fingerprinting Consul 1.13.8 correctly [[GH-17349](https://github.com/hashicorp/nomad/issues/17349)]
* consul: Fixed a bug where Nomad would repeatedly try to revoke successfully revoked SI tokens [[GH-17847](https://github.com/hashicorp/nomad/issues/17847)]
* core: Fix panic around client deregistration and pending heartbeats [[GH-17316](https://github.com/hashicorp/nomad/issues/17316)]
* core: fixed a bug that caused job validation to fail when a task with `kill_timeout` was placed inside a group with `update.progress_deadline` set to 0 [[GH-17342](https://github.com/hashicorp/nomad/issues/17342)]
* csi: Fixed a bug where CSI volumes would fail to restore during client restarts [[GH-17840](https://github.com/hashicorp/nomad/issues/17840)]
* docker: Fixed a bug where network pause container would not be removed after node restart [[GH-17455](https://github.com/hashicorp/nomad/issues/17455)]
* drivers/docker: Fixed a bug where long-running docker operations would incorrectly timeout [[GH-17731](https://github.com/hashicorp/nomad/issues/17731)]
* identity: Fixed a bug where workload identities for periodic and dispatch jobs would not have access to their parent job's ACL policy [[GH-17018](https://github.com/hashicorp/nomad/issues/17018)]
* replication: Fix a potential panic when a non-authoritative region is upgraded and a server with the new version becomes the leader. [[GH-17476](https://github.com/hashicorp/nomad/issues/17476)]
* scheduler: Fixed a panic when a node has only one configured dynamic port [[GH-17619](https://github.com/hashicorp/nomad/issues/17619)]
* tls: Fixed a bug where the `nomad tls cert` command did not create certificates with the correct SANs for them to work with non default domain and region names. [[GH-16959](https://github.com/hashicorp/nomad/issues/16959)]
* ui: dont show a service as healthy when its parent allocation stops running [[GH-17465](https://github.com/hashicorp/nomad/issues/17465)]
* ui: fix a mirage-only issue where our mock token logs repeated unnecessarily [[GH-17010](https://github.com/hashicorp/nomad/issues/17010)]
* ui: fixed a handful of UX-related bugs during variable editing [[GH-17319](https://github.com/hashicorp/nomad/issues/17319)]
* ui: fixes an issue where the allocations table on child (periodic, parameterized) job pages wouldn't update when accessed via their parent [[GH-17214](https://github.com/hashicorp/nomad/issues/17214)]
* ui: preserve newlines when displaying shown variables in non-json mode [[GH-17343](https://github.com/hashicorp/nomad/issues/17343)]

## 1.5.6 (May 19, 2023)

IMPROVEMENTS:

* core: Prevent `task.kill_timeout` being greater than `update.progress_deadline` [[GH-16761](https://github.com/hashicorp/nomad/issues/16761)]

BUG FIXES:

* bug: Corrected status description and modification time for canceled evaluations [[GH-17071](https://github.com/hashicorp/nomad/issues/17071)]
* build: Linux packages now have vendor label and set the default label to HashiCorp. This fix is implemented for any future releases, but will not be updated for historical releases [[GH-16071](https://github.com/hashicorp/nomad/issues/16071)]
* client: Fixed a bug where restarting a terminal allocation turns it into a zombie where allocation and task hooks will run unexpectedly [[GH-17175](https://github.com/hashicorp/nomad/issues/17175)]
* client: clean up resources upon failure to restore task during client restart [[GH-17104](https://github.com/hashicorp/nomad/issues/17104)]
* logs: Fixed a bug where disabling log collection would prevent Windows tasks from starting [[GH-17199](https://github.com/hashicorp/nomad/issues/17199)]
* scale: Fixed a bug where evals could be created with the wrong type [[GH-17092](https://github.com/hashicorp/nomad/issues/17092)]
* scheduler: Fixed a bug where implicit `spread` targets were treated as separate targets for scoring [[GH-17195](https://github.com/hashicorp/nomad/issues/17195)]
* scheduler: Fixed a bug where scores for spread scheduling could be -Inf [[GH-17198](https://github.com/hashicorp/nomad/issues/17198)]
* services: Fixed a bug preventing group service deregistrations after alloc restarts [[GH-16905](https://github.com/hashicorp/nomad/issues/16905)]

## 1.5.5 (May 05, 2023)

BUG FIXES:

* logging: Fixed a bug where alloc logs would not be collected after an upgrade to 1.5.4 [[GH-17087](https://github.com/hashicorp/nomad/issues/17087)]

## 1.5.4 (May 02, 2023)

BREAKING CHANGES:

* artifact: environment variables no longer inherited by default from Nomad client [[GH-15514](https://github.com/hashicorp/nomad/issues/15514)]

IMPROVEMENTS:

* acl: New auth-method type: JWT [[GH-15897](https://github.com/hashicorp/nomad/issues/15897)]
* build: Update from Go 1.20.3 to Go 1.20.4 [[GH-17056](https://github.com/hashicorp/nomad/issues/17056)]
* cli: Added new `nomad job restart` command to restart all allocations for a job [[GH-16278](https://github.com/hashicorp/nomad/issues/16278)]
* cli: stream both stdout and stderr logs by default when following an allocation [[GH-16556](https://github.com/hashicorp/nomad/issues/16556)]
* client/fingerprint: detect fastest cpu core during cpu performance fallback [[GH-16740](https://github.com/hashicorp/nomad/issues/16740)]
* client: Added `drain_on_shutdown` configuration [[GH-16827](https://github.com/hashicorp/nomad/issues/16827)]
* connect: Added support for meta field on sidecar service block [[GH-16705](https://github.com/hashicorp/nomad/issues/16705)]
* dependency: update runc to 1.1.5 [[GH-16712](https://github.com/hashicorp/nomad/issues/16712)]
* driver/docker: Default `devices.container_path` to `devices.host_path` like Docker's CLI [[GH-16811](https://github.com/hashicorp/nomad/issues/16811)]
* ephemeral disk: migrate=true now implies sticky=true [[GH-16826](https://github.com/hashicorp/nomad/issues/16826)]
* fingerprint/cpu: correctly fingerprint P/E cores of Apple Silicon chips [[GH-16672](https://github.com/hashicorp/nomad/issues/16672)]
* jobspec: Added option for disabling task log collection in the `logs` block [[GH-16962](https://github.com/hashicorp/nomad/issues/16962)]
* license: show Terminated field in `license get` command [[GH-16892](https://github.com/hashicorp/nomad/issues/16892)]
* ui: Added copy-to-clipboard buttons to server and client pages [[GH-16548](https://github.com/hashicorp/nomad/issues/16548)]
* ui: added new keyboard commands for job start, stop, exec, and client metadata [[GH-16378](https://github.com/hashicorp/nomad/issues/16378)]

BUG FIXES:

* api: Fixed filtering on maps with missing keys [[GH-16991](https://github.com/hashicorp/nomad/issues/16991)]
* cli: Fix panic on job plan when -diff=false [[GH-16944](https://github.com/hashicorp/nomad/issues/16944)]
* client: Fix CNI plugin version fingerprint when output includes protocol version [[GH-16776](https://github.com/hashicorp/nomad/issues/16776)]
* client: Fix address for ports in IPv6 networks [[GH-16723](https://github.com/hashicorp/nomad/issues/16723)]
* client: Fixed a bug where restarting proxy sidecar tasks failed [[GH-16815](https://github.com/hashicorp/nomad/issues/16815)]
* client: Prevent a panic when an allocation has a legacy task-level bridge network and uses a driver that does not create a network namespace [[GH-16921](https://github.com/hashicorp/nomad/issues/16921)]
* client: Remove setting attributes when spawning the getter child [[GH-16791](https://github.com/hashicorp/nomad/issues/16791)]
* core: the deployment's list endpoint now supports look up by prefix using the wildcard for namespace [[GH-16792](https://github.com/hashicorp/nomad/issues/16792)]
* csi: gracefully recover tasks that use csi node plugins [[GH-16809](https://github.com/hashicorp/nomad/issues/16809)]
* docker: Fixed a bug where plugin config values were ignored [[GH-16713](https://github.com/hashicorp/nomad/issues/16713)]
* drain: Fixed a bug where drains would complete based on the server status and not the client status of an allocation [[GH-14348](https://github.com/hashicorp/nomad/issues/14348)]
* driver/exec: Fixed a bug where `cap_drop` and `cap_add` would not expand capabilities [[GH-16643](https://github.com/hashicorp/nomad/issues/16643)]
* fix: Added "/usr/libexec" to the landlocked directories the getter has access to [[GH-16900](https://github.com/hashicorp/nomad/issues/16900)]
* scale: Do not allow scale requests for jobs of type system [[GH-16969](https://github.com/hashicorp/nomad/issues/16969)]
* scheduler: Fix reconciliation of reconnecting allocs when the replacement allocations are not running [[GH-16609](https://github.com/hashicorp/nomad/issues/16609)]
* scheduler: honor false value for distinct_hosts constraint [[GH-16907](https://github.com/hashicorp/nomad/issues/16907)]
* server: Added verification of cron jobs already running before forcing new evals right after leader change [[GH-16583](https://github.com/hashicorp/nomad/issues/16583)]
* ui: Fix a visual bug where evaluation response wasn't scrollable in the Web UI. [[GH-16960](https://github.com/hashicorp/nomad/issues/16960)]

## 1.5.3 (April 04, 2023)

SECURITY:

* acl: Fixed a bug where unauthenticated HTTP API requests through the client could bypass ACL policy checking [CVE-2023-1782](https://cve.mitre.org/cgi-bin/cvename.cgi?name=CVE-2023-1782) [[GH-16775](https://github.com/hashicorp/nomad/issues/16775)] [[GH-16775](https://github.com/hashicorp/nomad/issues/16775)]
* build: update to Go 1.20.3 to prevent denial of service attack via malicious HTTP headers [CVE-2023-24534](https://cve.mitre.org/cgi-bin/cvename.cgi?name=CVE-2023-24534) [[GH-16788](https://github.com/hashicorp/nomad/issues/16788)]

## 1.5.2 (March 21, 2023)

BREAKING CHANGES:

* cli: nomad login no longer requires -type flag, since auth method names are globally unique. [[GH-16504](https://github.com/hashicorp/nomad/issues/16504)]

IMPROVEMENTS:

* agent: trim leading and trailing spaces when parsing `X-Nomad-Token` header [[GH-16469](https://github.com/hashicorp/nomad/issues/16469)]
* build: Update to go1.20.2 [[GH-16427](https://github.com/hashicorp/nomad/issues/16427)]
* cli: Added `-json` and `-t` flag to `namespace status` command [[GH-16442](https://github.com/hashicorp/nomad/issues/16442)]
* cli: Added `-json` and `-t` flag to `quota status` command [[GH-16485](https://github.com/hashicorp/nomad/issues/16485)]
* cli: Added `-json` and `-t` flag to `server members` command [[GH-16444](https://github.com/hashicorp/nomad/issues/16444)]
* cli: Added `-json` flag to `quota inspect` command [[GH-16478](https://github.com/hashicorp/nomad/issues/16478)]
* scheduler: remove most uses of reflection for task comparisons [[GH-16421](https://github.com/hashicorp/nomad/issues/16421)]

BUG FIXES:

* artifact: Fixed a bug where artifact downloading failed when using git-ssh [[GH-16495](https://github.com/hashicorp/nomad/issues/16495)]
* cli: nomad login no longer ignores default auth method if they are present. [[GH-16504](https://github.com/hashicorp/nomad/issues/16504)]
* client: Fixed a bug where artifact downloading failed on hardened nodes [[GH-16375](https://github.com/hashicorp/nomad/issues/16375)]
* client: Fixed a bug where clients using Consul discovery to join the cluster would get permission denied errors [[GH-16490](https://github.com/hashicorp/nomad/issues/16490)]
* client: Fixed a bug where cpuset initialization fails after Client restart [[GH-16467](https://github.com/hashicorp/nomad/issues/16467)]
* core: Fixed a bug where Dynamic Node Metadata requests could crash servers [[GH-16549](https://github.com/hashicorp/nomad/issues/16549)]
* plugin: Add missing fields to `TaskConfig` so they can be accessed by external task drivers [[GH-16434](https://github.com/hashicorp/nomad/issues/16434)]
* services: Fixed a bug where a service would be deregistered twice [[GH-16289](https://github.com/hashicorp/nomad/issues/16289)]

## 1.5.1 (March 10, 2023)

BREAKING CHANGES:

* api: job register and register requests from API clients older than version 0.12.1 will not longer emit an evaluation [[GH-16305](https://github.com/hashicorp/nomad/issues/16305)]

SECURITY:

* variables: Fixed a bug where a workload identity without any workload-associated policies was treated as a management token [CVE-2023-1299](https://cve.mitre.org/cgi-bin/cvename.cgi?name=CVE-2023-1299) [[GH-16419](https://github.com/hashicorp/nomad/issues/16419)]
* variables: Fixed a bug where a workload-associated policy with a deny capability was ignored for the workload's own variables [CVE-2023-1296](https://cve.mitre.org/cgi-bin/cvename.cgi?name=CVE-2023-1296) [[GH-16349](https://github.com/hashicorp/nomad/issues/16349)]

IMPROVEMENTS:

* cli: Add job prefix match to the `nomad job dispatch`, `nomad job eval`, `nomad job scale`, and `nomad job scaling-events` commands [[GH-16306](https://github.com/hashicorp/nomad/issues/16306)]
* cli: Add support for the wildcard namespace `*` to the `nomad job dispatch`, `nomad job eval`, `nomad job scale`, and `nomad job scaling-events` commands [[GH-16306](https://github.com/hashicorp/nomad/issues/16306)]
* cli: Added `-json` and `-t` flag to `alloc checks` command [[GH-16405](https://github.com/hashicorp/nomad/issues/16405)]
* env/ec2: update cpu metadata [[GH-16417](https://github.com/hashicorp/nomad/issues/16417)]

DEPRECATIONS:

* api: The `Restart()`, `Stop()`, and `Signal()` methods in the `Allocations` struct will have their signatures modified in Nomad 1.6.0 [[GH-16319](https://github.com/hashicorp/nomad/issues/16319)]
* api: The `RestartAllTasks()` method in the `Allocations` struct will be removed in Nomad 1.6.0 [[GH-16319](https://github.com/hashicorp/nomad/issues/16319)]

BUG FIXES:

* api: Fix `Allocations().Stop()` method to properly set the request `LastIndex` and `RequestTime` in the response [[GH-16319](https://github.com/hashicorp/nomad/issues/16319)]
* cli: Fixed a bug where the `-json` and `-t` flags were not respected on the `acl binding-rule info` command [[GH-16357](https://github.com/hashicorp/nomad/issues/16357)]
* client: Don't emit shutdown delay task event when the shutdown operation is configured to skip the delay [[GH-16281](https://github.com/hashicorp/nomad/issues/16281)]
* client: Fixed a bug that prevented allocations with interpolated values in Consul services from being marked as healthy [[GH-16402](https://github.com/hashicorp/nomad/issues/16402)]
* client: Fixed a bug where clients used the serf advertise address to connect to servers when using Consul auto-discovery [[GH-16217](https://github.com/hashicorp/nomad/issues/16217)]
* docker: Fixed a bug where pause containers would be erroneously removed [[GH-16352](https://github.com/hashicorp/nomad/issues/16352)]
* scheduler: Fixed a bug where allocs of system jobs with wildcard datacenters would be destructively updated [[GH-16362](https://github.com/hashicorp/nomad/issues/16362)]
* scheduler: Fixed a bug where collisions in dynamic port offerings would result in spurious plan-for-node-rejected errors [[GH-16401](https://github.com/hashicorp/nomad/issues/16401)]
* server: Fixed a bug where deregistering a job that was already garbage collected would create a new evaluation [[GH-16287](https://github.com/hashicorp/nomad/issues/16287)]
* server: Fixed a bug where node updates that produced errors from service discovery or CSI plugin updates were not logged [[GH-16287](https://github.com/hashicorp/nomad/issues/16287)]
* server: Fixed a bug where the `system reconcile summaries` command and API would not return any scheduler-related errors [[GH-16287](https://github.com/hashicorp/nomad/issues/16287)]
* service: Fixed a bug where attaching a policy to a job would prevent workload identities for the job from reading the service registration API [[GH-16316](https://github.com/hashicorp/nomad/issues/16316)]
* ui: fixed an issue where system/sysbatch jobs with wildcard datacenters (like ["dc*"]) were not showing client status charts [[GH-16274](https://github.com/hashicorp/nomad/issues/16274)]
* ui: fixed outbound link to outage recovery on error page [[GH-16365](https://github.com/hashicorp/nomad/issues/16365)]

## 1.5.0 (March 01, 2023)

FEATURES:

* **Dynamic Node Metadata**: Allow users and tasks to update Node metadata via an API [[GH-15844](https://github.com/hashicorp/nomad/issues/15844)]
* **SSO via OIDC**: Allow users to authenticate with Nomad via OIDC providers [[GH-15816](https://github.com/hashicorp/nomad/issues/15816)]

BREAKING CHANGES:

* cli: The deprecated gossip keyring commands `nomad operator keyring`, `nomad keyring`, `nomad operator keygen`, and `nomad keygen` have been removed. Use the `nomad operator gossip keyring` commands to manage the gossip keyring [[GH-16068](https://github.com/hashicorp/nomad/issues/16068)]
* config: the `datacenter` field for agent configuration no longer accepts the `*` character as part of the datacenter name [[GH-11170](https://github.com/hashicorp/nomad/issues/11170)]
* core: Ensure no leakage of evaluations for batch jobs. Prior to this change allocations and evaluations for batch jobs were never garbage collected until the batch job was explicitly stopped. The new `batch_eval_gc_threshold` server configuration controls how often they are collected. The default threshold is `24h`. [[GH-15097](https://github.com/hashicorp/nomad/issues/15097)]
* metrics: The metric `nomad.nomad.broker.total_blocked` has been renamed to `nomad.nomad.broker.total_pending` to reduce confusion with the `nomad.blocked_eval.total_blocked` metric. [[GH-15835](https://github.com/hashicorp/nomad/issues/15835)]
* artifact: Environment variables are no longer inherited by default from the Nomad client [[GH-15514](https://github.com/hashicorp/nomad/issues/15514)]
* artifact: File size and count limits are now applied by default to artifact downloads [[GH-16151](https://github.com/hashicorp/nomad/issues/16151)]

SECURITY:

* build: Update to go1.20.1 [[GH-16182](https://github.com/hashicorp/nomad/issues/16182)]

IMPROVEMENTS:

* acl: refactor ACL cache based on golang-lru/v2 [[GH-16085](https://github.com/hashicorp/nomad/issues/16085)]
* agent: Allow configurable range of Job priorities [[GH-16084](https://github.com/hashicorp/nomad/issues/16084)]
* api: improved error returned from AllocFS.Logs when response is not JSON [[GH-15558](https://github.com/hashicorp/nomad/issues/15558)]
* artifact: Provide mitigations against unbounded artifact decompression [[GH-16151](https://github.com/hashicorp/nomad/issues/16151)]
* build: Added hyper-v isolation mode for docker on Windows [[GH-15819](https://github.com/hashicorp/nomad/issues/15819)]
* build: Update to go1.20 [[GH-16029](https://github.com/hashicorp/nomad/issues/16029)]
* cli: Add `-json` and `-t` flag to `nomad acl token create` command [[GH-16055](https://github.com/hashicorp/nomad/issues/16055)]
* cli: Added `-wait` flag to `deployment status` for use with `-monitor` mode [[GH-15262](https://github.com/hashicorp/nomad/issues/15262)]
* cli: Added sprig function support for `-t` templates [[GH-9053](https://github.com/hashicorp/nomad/issues/9053)]
* cli: Added tls command to enable creating Certificate Authority and Self signed TLS certificates.
There are two sub commands `tls ca` and `tls cert` that are helpers when creating certificates. [[GH-14296](https://github.com/hashicorp/nomad/issues/14296)]
* cli: Warn when variable key includes characters that require the use of the `index` function in templates [[GH-15933](https://github.com/hashicorp/nomad/issues/15933)]
* cli: `nomad job stop` can be used to stop multiple jobs concurrently. [[GH-12582](https://github.com/hashicorp/nomad/issues/12582)]
* cli: add a nomad operator client state command [[GH-15469](https://github.com/hashicorp/nomad/issues/15469)]
* cli: multi-line `nomad version` output, add BuildDate [[GH-16216](https://github.com/hashicorp/nomad/issues/16216)]
* cli: we now recommend .nomad.hcl extension for job files, so `job init` creates example.nomad.hcl [[GH-15997](https://github.com/hashicorp/nomad/issues/15997)]
* client/fingerprint/storage: Added config options disk_total_mb and disk_free_mb to override detected disk space [[GH-15852](https://github.com/hashicorp/nomad/issues/15852)]
* client: Add option to enable hairpinMode on Nomad bridge [[GH-15961](https://github.com/hashicorp/nomad/issues/15961)]
* client: Added a TaskEvent when task shutdown is waiting on shutdown_delay [[GH-14775](https://github.com/hashicorp/nomad/issues/14775)]
* client: Log task events at INFO log level [[GH-15842](https://github.com/hashicorp/nomad/issues/15842)]
* client: added http api access for tasks via unix socket [[GH-15864](https://github.com/hashicorp/nomad/issues/15864)]
* client: detect and cleanup leaked iptables rules [[GH-15407](https://github.com/hashicorp/nomad/issues/15407)]
* client: execute artifact downloads in sandbox process [[GH-15328](https://github.com/hashicorp/nomad/issues/15328)]
* consul/connect: Adds support for proxy upstream opaque config [[GH-15761](https://github.com/hashicorp/nomad/issues/15761)]
* consul: add client configuration for grpc_ca_file [[GH-15701](https://github.com/hashicorp/nomad/issues/15701)]
* core: Eliminate deprecated practice of seeding rand package [[GH-16074](https://github.com/hashicorp/nomad/issues/16074)]
* core: Non-client nodes will now skip loading plugins [[GH-16111](https://github.com/hashicorp/nomad/issues/16111)]
* csi: Added server configuration for `csi_volume_claim_gc_interval` [[GH-16195](https://github.com/hashicorp/nomad/issues/16195)]
* deps: Update github.com/containerd/containerd from 1.6.6 to 1.6.12 [[GH-15726](https://github.com/hashicorp/nomad/issues/15726)]
* deps: Update github.com/docker/docker from 20.10.21+incompatible to 20.10.23+incompatible [[GH-15848](https://github.com/hashicorp/nomad/issues/15848)]
* deps: Update github.com/fsouza/go-dockerclient from 1.8.2 to 1.9.0 [[GH-14898](https://github.com/hashicorp/nomad/issues/14898)]
* deps: Update google.golang.org/grpc from 1.48.0 to 1.50.1 [[GH-14897](https://github.com/hashicorp/nomad/issues/14897)]
* deps: Update google.golang.org/grpc to v1.51.0 [[GH-15402](https://github.com/hashicorp/nomad/issues/15402)]
* docs: link to an envoy troubleshooting doc when envoy bootstrap fails [[GH-15908](https://github.com/hashicorp/nomad/issues/15908)]
* env/ec2: update cpu metadata [[GH-15770](https://github.com/hashicorp/nomad/issues/15770)]
* fingerprint: Detect CNI plugins and set versions as node attributes [[GH-15452](https://github.com/hashicorp/nomad/issues/15452)]
* identity: Add identity jobspec block for exposing workload identity to tasks [[GH-15755](https://github.com/hashicorp/nomad/issues/15755)]
* identity: Allow workloads to use RPCs associated with HTTP API [[GH-15870](https://github.com/hashicorp/nomad/issues/15870)]
* jobspec: the `datacenters` field now accepts wildcards [[GH-11170](https://github.com/hashicorp/nomad/issues/11170)]
* metrics: Added metrics for rate of RPC requests [[GH-15876](https://github.com/hashicorp/nomad/issues/15876)]
* scheduler: allow using device IDs in `affinity` and `constraint` [[GH-15455](https://github.com/hashicorp/nomad/issues/15455)]
* server: Added raft snapshot arguments to server config [[GH-15522](https://github.com/hashicorp/nomad/issues/15522)]
* server: Certain raft configuration elements can now be reloaded without restarting the server [[GH-15522](https://github.com/hashicorp/nomad/issues/15522)]
* services: Set Nomad's User-Agent by default on HTTP checks in Nomad services [[GH-16248](https://github.com/hashicorp/nomad/issues/16248)]
* ui, cli: Adds Job Templates to the "Run Job" Web UI and makes them accessible via new flags on nomad job init [[GH-15746](https://github.com/hashicorp/nomad/issues/15746)]
* ui: Add a button for expanding the Task sidebar to full width [[GH-15735](https://github.com/hashicorp/nomad/issues/15735)]
* ui: Added a Policy Editor interface for management tokens [[GH-13976](https://github.com/hashicorp/nomad/issues/13976)]
* ui: Added a ui.label block to agent config, letting operators set a visual label and color for their Nomad instance [[GH-16006](https://github.com/hashicorp/nomad/issues/16006)]
* ui: Made task rows in Allocation tables look more aligned with their parent [[GH-15363](https://github.com/hashicorp/nomad/issues/15363)]
* ui: Show events alongside logs in the Task sidebar [[GH-15733](https://github.com/hashicorp/nomad/issues/15733)]
* ui: The web UI now provides a Token Management interface for management users on policy pages [[GH-15435](https://github.com/hashicorp/nomad/issues/15435)]
* ui: The web UI will now show canary_tags of services anyplace we would normally show tags. [[GH-15458](https://github.com/hashicorp/nomad/issues/15458)]
* ui: Warn when variable key includes characters that require the use of the `index` function in templates [[GH-15933](https://github.com/hashicorp/nomad/issues/15933)]
* ui: give users a notification if their token is going to expire within the next 10 minutes [[GH-15091](https://github.com/hashicorp/nomad/issues/15091)]
* ui: redirect users to Sign In should their tokens ever come back expired or not-found [[GH-15073](https://github.com/hashicorp/nomad/issues/15073)]
* users: Added a cache for OS user lookups [[GH-16100](https://github.com/hashicorp/nomad/issues/16100)]
* variables: Increased maximum size to 64KiB [[GH-15983](https://github.com/hashicorp/nomad/issues/15983)]
* vault: configure Nomad User-Agent on vault clients [[GH-15745](https://github.com/hashicorp/nomad/issues/15745)]
* volumes: Allow `per_alloc` to be used with host_volumes [[GH-15780](https://github.com/hashicorp/nomad/issues/15780)]

DEPRECATIONS:

* api: Deprecated ErrVariableNotFound in favor of ErrVariablePathNotFound to correctly represent an error type [[GH-16237](https://github.com/hashicorp/nomad/issues/16237)]
* api: Deprecated Variables.GetItems in favor of Variables.GetVariableItems to avoid returning a pointer to a map [[GH-16237](https://github.com/hashicorp/nomad/issues/16237)]
* api: The connect `ConsulExposeConfig.Path` field is deprecated in favor of `ConsulExposeConfig.Paths` [[GH-15541](https://github.com/hashicorp/nomad/issues/15541)]
* api: The connect `ConsulProxy.ExposeConfig` field is deprecated in favor of `ConsulProxy.Expose` [[GH-15541](https://github.com/hashicorp/nomad/issues/15541)]

BUG FIXES:

* acl: Fixed a bug in token creation which failed to parse expiration TTLs correctly [[GH-15999](https://github.com/hashicorp/nomad/issues/15999)]
* acl: Fixed a bug where creating/updating a policy which was invalid would return a 404 status code, not a 400 [[GH-16000](https://github.com/hashicorp/nomad/issues/16000)]
* agent: Make agent syslog log level follow log_level config [[GH-15625](https://github.com/hashicorp/nomad/issues/15625)]
* api: Added missing node states to NodeStatus constants [[GH-16166](https://github.com/hashicorp/nomad/issues/16166)]
* api: Fix stale querystring parameter value as boolean [[GH-15605](https://github.com/hashicorp/nomad/issues/15605)]
* api: Fixed a bug where Variables.GetItems would panic if variable did not exist [[GH-16237](https://github.com/hashicorp/nomad/issues/16237)]
* api: Fixed a bug where exposeConfig field was not provided correctly when getting the jobs via the API [[GH-15541](https://github.com/hashicorp/nomad/issues/15541)]
* api: Fixed a nil pointer dereference when periodic jobs are missing their periodic spec [[GH-13845](https://github.com/hashicorp/nomad/issues/13845)]
* cgutil: handle panic coming from runc helper method [[GH-16180](https://github.com/hashicorp/nomad/issues/16180)]
* check: Add support for sending custom host header [[GH-15337](https://github.com/hashicorp/nomad/issues/15337)]
* cli: Fix unbolded header `Device Group Attributes` [[GH-16138](https://github.com/hashicorp/nomad/issues/16138)]
* cli: Fixed a bug where `nomad fmt -check` would overwrite the file being checked [[GH-16174](https://github.com/hashicorp/nomad/issues/16174)]
* cli: Fixed a bug where plans for periodic jobs would return exit code 1 when the job was already register [[GH-14492](https://github.com/hashicorp/nomad/issues/14492)]
* cli: Fixed a panic in `deployment status` when rollback deployments are slow to appear [[GH-16011](https://github.com/hashicorp/nomad/issues/16011)]
* cli: `var put`: when second arg is an @-reference, check extension for format [[GH-16181](https://github.com/hashicorp/nomad/issues/16181)]
* cli: corrected typos in ACL role create/delete CLI commands [[GH-15382](https://github.com/hashicorp/nomad/issues/15382)]
* cli: fix nomad fmt -check flag not returning error code [[GH-15797](https://github.com/hashicorp/nomad/issues/15797)]
* client: Fixed a bug where allocation cleanup hooks would not run [[GH-15477](https://github.com/hashicorp/nomad/issues/15477)]
* connect: ingress http/2/grpc listeners may exclude hosts [[GH-15749](https://github.com/hashicorp/nomad/issues/15749)]
* consul: Fixed a bug where acceptable service identity on Consul token was not accepted [[GH-15928](https://github.com/hashicorp/nomad/issues/15928)]
* consul: Fixed a bug where consul token was not respected when reverting a job [[GH-15996](https://github.com/hashicorp/nomad/issues/15996)]
* consul: Fixed a bug where services would continuously re-register when using ipv6 [[GH-15411](https://github.com/hashicorp/nomad/issues/15411)]
* consul: correctly interpret missing consul checks as unhealthy [[GH-15822](https://github.com/hashicorp/nomad/issues/15822)]
* core: enforce strict ordering that node status updates are recorded after allocation updates for reconnecting clients [[GH-15808](https://github.com/hashicorp/nomad/issues/15808)]
* csi: Fixed a bug where a crashing plugin could panic the Nomad client [[GH-15518](https://github.com/hashicorp/nomad/issues/15518)]
* csi: Fixed a bug where secrets that include '=' were incorrectly rejected [[GH-15670](https://github.com/hashicorp/nomad/issues/15670)]
* csi: Fixed a bug where volumes in non-default namespaces could not be scheduled for system or sysbatch jobs [[GH-15372](https://github.com/hashicorp/nomad/issues/15372)]
* csi: Fixed potential state store corruption when garbage collecting CSI volume claims or checking whether it's safe to force-deregister a volume [[GH-16256](https://github.com/hashicorp/nomad/issues/16256)]
* docker: Fixed a bug where images referenced by multiple tags would not be GC'd [[GH-15962](https://github.com/hashicorp/nomad/issues/15962)]
* docker: Fixed a bug where infra_image did not get alloc_id label [[GH-15898](https://github.com/hashicorp/nomad/issues/15898)]
* docker: configure restart policy for bridge network pause container [[GH-15732](https://github.com/hashicorp/nomad/issues/15732)]
* docker: disable driver when running as non-root on cgv2 hosts [[GH-7794](https://github.com/hashicorp/nomad/issues/7794)]
* eval broker: Fixed a bug where the cancelable eval reaper used an incorrect lock when getting the set of cancelable evals from the broker [[GH-16112](https://github.com/hashicorp/nomad/issues/16112)]
* event stream: Fixed a bug where undefined ACL policies on the request's ACL would result in incorrect authentication errors [[GH-15495](https://github.com/hashicorp/nomad/issues/15495)]
* fix: Add the missing option propagation_mode for volume_mount [[GH-15626](https://github.com/hashicorp/nomad/issues/15626)]
* parser: Fixed a panic in the job spec parser when a variable validation block was missing its condition [[GH-16018](https://github.com/hashicorp/nomad/issues/16018)]
* scheduler (Enterprise): Fixed a bug that prevented new allocations from multiregion jobs to be placed in situations where other regions are not involved, such as node updates. [[GH-15325](https://github.com/hashicorp/nomad/issues/15325)]
* server: Fixed a bug where rejoin_after_leave config was not being respected [[GH-15552](https://github.com/hashicorp/nomad/issues/15552)]
* services: Fixed a bug where check_restart on nomad services on tasks failed with incorrect CheckIDs [[GH-16240](https://github.com/hashicorp/nomad/issues/16240)]
* services: Fixed a bug where services would fail to register if task initially fails [[GH-15862](https://github.com/hashicorp/nomad/issues/15862)]
* template: Fixed a bug that caused the chage script to fail to run [[GH-15915](https://github.com/hashicorp/nomad/issues/15915)]
* template: Fixed a bug where the template runner's Nomad token would be erased by in-place updates to a task [[GH-16266](https://github.com/hashicorp/nomad/issues/16266)]
* ui: Fix allocation memory chart to display the same value as the CLI [[GH-15909](https://github.com/hashicorp/nomad/issues/15909)]
* ui: Fix navigation to pages for jobs that are not in the default namespace [[GH-15906](https://github.com/hashicorp/nomad/issues/15906)]
* ui: Fixed a bug where the exec window would not maintain namespace upon refresh [[GH-15454](https://github.com/hashicorp/nomad/issues/15454)]
* ui: Scale down logger height in the UI when the sidebar container also has task events [[GH-15759](https://github.com/hashicorp/nomad/issues/15759)]
* volumes: Fixed a bug where `per_alloc` was allowed for volume blocks on system and sysbatch jobs, which do not have an allocation index [[GH-16030](https://github.com/hashicorp/nomad/issues/16030)]

## 1.4.10 (May 19, 2023)

IMPROVEMENTS:

* core: Prevent `task.kill_timeout` being greater than `update.progress_deadline` [[GH-16761](https://github.com/hashicorp/nomad/issues/16761)]

BUG FIXES:

* bug: Corrected status description and modification time for canceled evaluations [[GH-17071](https://github.com/hashicorp/nomad/issues/17071)]
* client: Fixed a bug where restarting a terminal allocation turns it into a zombie where allocation and task hooks will run unexpectedly [[GH-17175](https://github.com/hashicorp/nomad/issues/17175)]
* client: clean up resources upon failure to restore task during client restart [[GH-17104](https://github.com/hashicorp/nomad/issues/17104)]
* scale: Fixed a bug where evals could be created with the wrong type [[GH-17092](https://github.com/hashicorp/nomad/issues/17092)]
* scheduler: Fixed a bug where implicit `spread` targets were treated as separate targets for scoring [[GH-17195](https://github.com/hashicorp/nomad/issues/17195)]
* scheduler: Fixed a bug where scores for spread scheduling could be -Inf [[GH-17198](https://github.com/hashicorp/nomad/issues/17198)]

## 1.4.9 (May 02, 2023)

IMPROVEMENTS:

* build: Update from Go 1.20.3 to Go 1.20.4 [[GH-17056](https://github.com/hashicorp/nomad/issues/17056)]
* dependency: update runc to 1.1.5 [[GH-16712](https://github.com/hashicorp/nomad/issues/16712)]

BUG FIXES:

* api: Fixed filtering on maps with missing keys [[GH-16991](https://github.com/hashicorp/nomad/issues/16991)]
* build: Linux packages now have vendor label and set the default label to HashiCorp. This fix is implemented for any future releases, but will not be updated for historical releases [[GH-16071](https://github.com/hashicorp/nomad/issues/16071)]
* client: Fix CNI plugin version fingerprint when output includes protocol version [[GH-16776](https://github.com/hashicorp/nomad/issues/16776)]
* client: Fix address for ports in IPv6 networks [[GH-16723](https://github.com/hashicorp/nomad/issues/16723)]
* client: Fixed a bug where restarting proxy sidecar tasks failed [[GH-16815](https://github.com/hashicorp/nomad/issues/16815)]
* client: Prevent a panic when an allocation has a legacy task-level bridge network and uses a driver that does not create a network namespace [[GH-16921](https://github.com/hashicorp/nomad/issues/16921)]
* core: the deployment's list endpoint now supports look up by prefix using the wildcard for namespace [[GH-16792](https://github.com/hashicorp/nomad/issues/16792)]
* csi: gracefully recover tasks that use csi node plugins [[GH-16809](https://github.com/hashicorp/nomad/issues/16809)]
* docker: Fixed a bug where plugin config values were ignored [[GH-16713](https://github.com/hashicorp/nomad/issues/16713)]
* drain: Fixed a bug where drains would complete based on the server status and not the client status of an allocation [[GH-14348](https://github.com/hashicorp/nomad/issues/14348)]
* driver/exec: Fixed a bug where `cap_drop` and `cap_add` would not expand capabilities [[GH-16643](https://github.com/hashicorp/nomad/issues/16643)]
* scale: Do not allow scale requests for jobs of type system [[GH-16969](https://github.com/hashicorp/nomad/issues/16969)]
* scheduler: Fix reconciliation of reconnecting allocs when the replacement allocations are not running [[GH-16609](https://github.com/hashicorp/nomad/issues/16609)]
* scheduler: honor false value for distinct_hosts constraint [[GH-16907](https://github.com/hashicorp/nomad/issues/16907)]
* server: Added verification of cron jobs already running before forcing new evals right after leader change [[GH-16583](https://github.com/hashicorp/nomad/issues/16583)]
* services: Fixed a bug preventing group service deregistrations after alloc restarts [[GH-16905](https://github.com/hashicorp/nomad/issues/16905)]

## 1.4.8 (April 04, 2023)

SECURITY:

* build: update to Go 1.20.3 to prevent denial of service attack via malicious HTTP headers [CVE-2023-24534](https://cve.mitre.org/cgi-bin/cvename.cgi?name=CVE-2023-24534) [[GH-16788](https://github.com/hashicorp/nomad/issues/16788)]

## 1.4.7 (March 21, 2023)

IMPROVEMENTS:

* build: Update to go1.20.2 [[GH-16427](https://github.com/hashicorp/nomad/issues/16427)]

BUG FIXES:

* client: Fixed a bug where clients using Consul discovery to join the cluster would get permission denied errors [[GH-16490](https://github.com/hashicorp/nomad/issues/16490)]
* client: Fixed a bug where cpuset initialization fails after Client restart [[GH-16467](https://github.com/hashicorp/nomad/issues/16467)]
* plugin: Add missing fields to `TaskConfig` so they can be accessed by external task drivers [[GH-16434](https://github.com/hashicorp/nomad/issues/16434)]
* services: Fixed a bug where a service would be deregistered twice [[GH-16289](https://github.com/hashicorp/nomad/issues/16289)]

## 1.4.6 (March 10, 2023)

SECURITY:

* variables: Fixed a bug where a workload-associated policy with a deny capability was ignored for the workload's own variables [CVE-2023-1296](https://cve.mitre.org/cgi-bin/cvename.cgi?name=CVE-2023-1296) [[GH-16349](https://github.com/hashicorp/nomad/issues/16349)]

IMPROVEMENTS:

* env/ec2: update cpu metadata [[GH-16417](https://github.com/hashicorp/nomad/issues/16417)]

BUG FIXES:

* client: Fixed a bug that prevented allocations with interpolated values in Consul services from being marked as healthy [[GH-16402](https://github.com/hashicorp/nomad/issues/16402)]
* client: Fixed a bug where clients used the serf advertise address to connect to servers when using Consul auto-discovery [[GH-16217](https://github.com/hashicorp/nomad/issues/16217)]
* docker: Fixed a bug where pause containers would be erroneously removed [[GH-16352](https://github.com/hashicorp/nomad/issues/16352)]
* scheduler: Fixed a bug where collisions in dynamic port offerings would result in spurious plan-for-node-rejected errors [[GH-16401](https://github.com/hashicorp/nomad/issues/16401)]
* server: Fixed a bug where deregistering a job that was already garbage collected would create a new evaluation [[GH-16287](https://github.com/hashicorp/nomad/issues/16287)]
* server: Fixed a bug where node updates that produced errors from service discovery or CSI plugin updates were not logged [[GH-16287](https://github.com/hashicorp/nomad/issues/16287)]
* server: Fixed a bug where the `system reconcile summaries` command and API would not return any scheduler-related errors [[GH-16287](https://github.com/hashicorp/nomad/issues/16287)]

## 1.4.5 (March 01, 2023)

BREAKING CHANGES:

* core: Ensure no leakage of evaluations for batch jobs. Prior to this change allocations and evaluations for batch jobs were never garbage collected until the batch job was explicitly stopped. The new `batch_eval_gc_threshold` server configuration controls how often they are collected. The default threshold is `24h`. [[GH-15097](https://github.com/hashicorp/nomad/issues/15097)]

IMPROVEMENTS:

* api: improved error returned from AllocFS.Logs when response is not JSON [[GH-15558](https://github.com/hashicorp/nomad/issues/15558)]
* cli: Added `-wait` flag to `deployment status` for use with `-monitor` mode [[GH-15262](https://github.com/hashicorp/nomad/issues/15262)]
* cli: Added tls command to enable creating Certificate Authority and Self signed TLS certificates.
  There are two sub commands `tls ca` and `tls cert` that are helpers when creating certificates. [[GH-14296](https://github.com/hashicorp/nomad/issues/14296)]
* client: detect and cleanup leaked iptables rules [[GH-15407](https://github.com/hashicorp/nomad/issues/15407)]
* consul: add client configuration for grpc_ca_file [[GH-15701](https://github.com/hashicorp/nomad/issues/15701)]
* deps: Update google.golang.org/grpc to v1.51.0 [[GH-15402](https://github.com/hashicorp/nomad/issues/15402)]
* docs: link to an envoy troubleshooting doc when envoy bootstrap fails [[GH-15908](https://github.com/hashicorp/nomad/issues/15908)]
* env/ec2: update cpu metadata [[GH-15770](https://github.com/hashicorp/nomad/issues/15770)]
* fingerprint: Detect CNI plugins and set versions as node attributes [[GH-15452](https://github.com/hashicorp/nomad/issues/15452)]
* scheduler: allow using device IDs in `affinity` and `constraint` [[GH-15455](https://github.com/hashicorp/nomad/issues/15455)]
* ui: Add a button for expanding the Task sidebar to full width [[GH-15735](https://github.com/hashicorp/nomad/issues/15735)]
* ui: Made task rows in Allocation tables look more aligned with their parent [[GH-15363](https://github.com/hashicorp/nomad/issues/15363)]
* ui: Show events alongside logs in the Task sidebar [[GH-15733](https://github.com/hashicorp/nomad/issues/15733)]
* ui: The web UI will now show canary_tags of services anyplace we would normally show tags. [[GH-15458](https://github.com/hashicorp/nomad/issues/15458)]

DEPRECATIONS:

* api: The connect `ConsulExposeConfig.Path` field is deprecated in favor of `ConsulExposeConfig.Paths` [[GH-15541](https://github.com/hashicorp/nomad/issues/15541)]
* api: The connect `ConsulProxy.ExposeConfig` field is deprecated in favor of `ConsulProxy.Expose` [[GH-15541](https://github.com/hashicorp/nomad/issues/15541)]

BUG FIXES:

* acl: Fixed a bug in token creation which failed to parse expiration TTLs correctly [[GH-15999](https://github.com/hashicorp/nomad/issues/15999)]
* acl: Fixed a bug where creating/updating a policy which was invalid would return a 404 status code, not a 400 [[GH-16000](https://github.com/hashicorp/nomad/issues/16000)]
* agent: Make agent syslog log level follow log_level config [[GH-15625](https://github.com/hashicorp/nomad/issues/15625)]
* api: Added missing node states to NodeStatus constants [[GH-16166](https://github.com/hashicorp/nomad/issues/16166)]
* api: Fix stale querystring parameter value as boolean [[GH-15605](https://github.com/hashicorp/nomad/issues/15605)]
* api: Fixed a bug where exposeConfig field was not provided correctly when getting the jobs via the API [[GH-15541](https://github.com/hashicorp/nomad/issues/15541)]
* api: Fixed a nil pointer dereference when periodic jobs are missing their periodic spec [[GH-13845](https://github.com/hashicorp/nomad/issues/13845)]
* cgutil: handle panic coming from runc helper method [[GH-16180](https://github.com/hashicorp/nomad/issues/16180)]
* check: Add support for sending custom host header [[GH-15337](https://github.com/hashicorp/nomad/issues/15337)]
* cli: Fixed a bug where `nomad fmt -check` would overwrite the file being checked [[GH-16174](https://github.com/hashicorp/nomad/issues/16174)]
* cli: Fixed a panic in `deployment status` when rollback deployments are slow to appear [[GH-16011](https://github.com/hashicorp/nomad/issues/16011)]
* cli: corrected typos in ACL role create/delete CLI commands [[GH-15382](https://github.com/hashicorp/nomad/issues/15382)]
* cli: fix nomad fmt -check flag not returning error code [[GH-15797](https://github.com/hashicorp/nomad/issues/15797)]
* client: Fixed a bug where allocation cleanup hooks would not run [[GH-15477](https://github.com/hashicorp/nomad/issues/15477)]
* connect: ingress http/2/grpc listeners may exclude hosts [[GH-15749](https://github.com/hashicorp/nomad/issues/15749)]
* consul: Fixed a bug where acceptable service identity on Consul token was not accepted [[GH-15928](https://github.com/hashicorp/nomad/issues/15928)]
* consul: Fixed a bug where consul token was not respected when reverting a job [[GH-15996](https://github.com/hashicorp/nomad/issues/15996)]
* consul: Fixed a bug where services would continuously re-register when using ipv6 [[GH-15411](https://github.com/hashicorp/nomad/issues/15411)]
* consul: correctly interpret missing consul checks as unhealthy [[GH-15822](https://github.com/hashicorp/nomad/issues/15822)]
* core: enforce strict ordering that node status updates are recorded after allocation updates for reconnecting clients [[GH-15808](https://github.com/hashicorp/nomad/issues/15808)]
* csi: Fixed a bug where a crashing plugin could panic the Nomad client [[GH-15518](https://github.com/hashicorp/nomad/issues/15518)]
* csi: Fixed a bug where secrets that include '=' were incorrectly rejected [[GH-15670](https://github.com/hashicorp/nomad/issues/15670)]
* csi: Fixed a bug where volumes in non-default namespaces could not be scheduled for system or sysbatch jobs [[GH-15372](https://github.com/hashicorp/nomad/issues/15372)]
* csi: Fixed potential state store corruption when garbage collecting CSI volume claims or checking whether it's safe to force-deregister a volume [[GH-16256](https://github.com/hashicorp/nomad/issues/16256)]
* docker: Fixed a bug where images referenced by multiple tags would not be GC'd [[GH-15962](https://github.com/hashicorp/nomad/issues/15962)]
* docker: Fixed a bug where infra_image did not get alloc_id label [[GH-15898](https://github.com/hashicorp/nomad/issues/15898)]
* docker: configure restart policy for bridge network pause container [[GH-15732](https://github.com/hashicorp/nomad/issues/15732)]
* eval broker: Fixed a bug where the cancelable eval reaper used an incorrect lock when getting the set of cancelable evals from the broker [[GH-16112](https://github.com/hashicorp/nomad/issues/16112)]
* event stream: Fixed a bug where undefined ACL policies on the request's ACL would result in incorrect authentication errors [[GH-15495](https://github.com/hashicorp/nomad/issues/15495)]
* fix: Add the missing option propagation_mode for volume_mount [[GH-15626](https://github.com/hashicorp/nomad/issues/15626)]
* parser: Fixed a panic in the job spec parser when a variable validation block was missing its condition [[GH-16018](https://github.com/hashicorp/nomad/issues/16018)]
* scheduler (Enterprise): Fixed a bug that prevented new allocations from multiregion jobs to be placed in situations where other regions are not involved, such as node updates. [[GH-15325](https://github.com/hashicorp/nomad/issues/15325)]
* services: Fixed a bug where check_restart on nomad services on tasks failed with incorrect CheckIDs [[GH-16240](https://github.com/hashicorp/nomad/issues/16240)]
* template: Fixed a bug that caused the chage script to fail to run [[GH-15915](https://github.com/hashicorp/nomad/issues/15915)]
* template: Fixed a bug where the template runner's Nomad token would be erased by in-place updates to a task [[GH-16266](https://github.com/hashicorp/nomad/issues/16266)]
* ui: Fix allocation memory chart to display the same value as the CLI [[GH-15909](https://github.com/hashicorp/nomad/issues/15909)]
* ui: Fix navigation to pages for jobs that are not in the default namespace [[GH-15906](https://github.com/hashicorp/nomad/issues/15906)]
* ui: Fixed a bug where the exec window would not maintain namespace upon refresh [[GH-15454](https://github.com/hashicorp/nomad/issues/15454)]
* ui: Scale down logger height in the UI when the sidebar container also has task events [[GH-15759](https://github.com/hashicorp/nomad/issues/15759)]
* volumes: Fixed a bug where `per_alloc` was allowed for volume blocks on system and sysbatch jobs, which do not have an allocation index [[GH-16030](https://github.com/hashicorp/nomad/issues/16030)]

## 1.4.4 (February 14, 2023)

SECURITY:

* artifact: Provide mitigations against unbounded artifact decompression [[GH-16126](https://github.com/hashicorp/nomad/issues/16126)]
* build: Update to go1.20.1 [[GH-16182](https://github.com/hashicorp/nomad/issues/16182)]

## 1.4.3 (November 21, 2022)

IMPROVEMENTS:

* api: Added an API for counting evaluations that match a filter [[GH-15147](https://github.com/hashicorp/nomad/issues/15147)]
* cli: Improved performance of eval delete with large filter sets [[GH-15117](https://github.com/hashicorp/nomad/issues/15117)]
* consul: add trace logging around service registrations [[GH-6115](https://github.com/hashicorp/nomad/issues/6115)]
* deps: Updated github.com/aws/aws-sdk-go from 1.44.84 to 1.44.126 [[GH-15081](https://github.com/hashicorp/nomad/issues/15081)]
* deps: Updated github.com/docker/cli from 20.10.18+incompatible to 20.10.21+incompatible [[GH-15078](https://github.com/hashicorp/nomad/issues/15078)]
* exec: Allow running commands from mounted host volumes [[GH-14851](https://github.com/hashicorp/nomad/issues/14851)]
* scheduler: when multiple evaluations are pending for the same job, evaluate the latest and cancel the intermediaries on success [[GH-14621](https://github.com/hashicorp/nomad/issues/14621)]
* server: Add a git `revision` tag to the serf tags gossiped between servers. [[GH-9159](https://github.com/hashicorp/nomad/issues/9159)]
* template: Expose per-template configuration for `error_on_missing_key`. This allows jobspec authors to specify that a
template should fail if it references a struct or map key that does not exist. The default value is false and should be
fully backward compatible. [[GH-14002](https://github.com/hashicorp/nomad/issues/14002)]
* ui: Adds a "Pack" tag and logo on the jobs list index when appropriate [[GH-14833](https://github.com/hashicorp/nomad/issues/14833)]
* ui: add consul connect service upstream and on-update info to the service sidebar [[GH-15324](https://github.com/hashicorp/nomad/issues/15324)]
* ui: allow users to upload files by click or drag in the web ui [[GH-14747](https://github.com/hashicorp/nomad/issues/14747)]

BUG FIXES:

* api: Ensure all request body decode errors return a 400 status code [[GH-15252](https://github.com/hashicorp/nomad/issues/15252)]
* autopilot: Fixed a bug where autopilot would try to fetch raft stats from other regions [[GH-15290](https://github.com/hashicorp/nomad/issues/15290)]
* cleanup: fixed missing timer.Reset for plan queue stat emitter [[GH-15134](https://github.com/hashicorp/nomad/issues/15134)]
* client: Fixed a bug where tasks would restart without waiting for interval [[GH-15215](https://github.com/hashicorp/nomad/issues/15215)]
* client: fixed a bug where non-`docker` tasks with network isolation would leak network namespaces and iptables rules if the client was restarted while they were running [[GH-15214](https://github.com/hashicorp/nomad/issues/15214)]
* client: prevent allocations from failing on client reconnect by retrying RPC requests when no servers are available yet [[GH-15140](https://github.com/hashicorp/nomad/issues/15140)]
* csi: Fixed race condition that can cause a panic when volume is garbage collected [[GH-15101](https://github.com/hashicorp/nomad/issues/15101)]
* device: Fixed a bug where device plugins would not fingerprint on startup [[GH-15125](https://github.com/hashicorp/nomad/issues/15125)]
* drivers: Fixed a bug where one goroutine was leaked per task [[GH-15180](https://github.com/hashicorp/nomad/issues/15180)]
* drivers: pass missing `propagation_mode` configuration for volume mounts to external plugins [[GH-15096](https://github.com/hashicorp/nomad/issues/15096)]
* event_stream: fixed a bug where dynamic port values would fail to serialize in the event stream [[GH-12916](https://github.com/hashicorp/nomad/issues/12916)]
* fingerprint: Ensure Nomad can correctly fingerprint Consul gRPC where the Consul agent is running v1.14.0 or greater [[GH-15309](https://github.com/hashicorp/nomad/issues/15309)]
* keyring: Fixed a bug where a missing key would prevent any further replication. [[GH-15092](https://github.com/hashicorp/nomad/issues/15092)]
* keyring: Fixed a bug where replication would stop after snapshot restores [[GH-15227](https://github.com/hashicorp/nomad/issues/15227)]
* keyring: Re-enabled keyring garbage collection after fixing a bug where keys would be garbage collected even if they were used to sign a live allocation's workload identity. [[GH-15092](https://github.com/hashicorp/nomad/issues/15092)]
* scheduler: Fixed a bug that prevented disconnected allocations to be updated after they reconnect. [[GH-15068](https://github.com/hashicorp/nomad/issues/15068)]
* scheduler: Prevent unnecessary placements when disconnected allocations reconnect. [[GH-15068](https://github.com/hashicorp/nomad/issues/15068)]
* template: Fixed a bug where template could cause agent panic on startup [[GH-15192](https://github.com/hashicorp/nomad/issues/15192)]
* ui: Fixed a bug where the task log sidebar would close and re-open if the parent job state changed [[GH-15146](https://github.com/hashicorp/nomad/issues/15146)]
* variables: Fixed a bug where a long-running rekey could hit the nack timeout [[GH-15102](https://github.com/hashicorp/nomad/issues/15102)]
* wi: Fixed a bug where clients running pre-1.4.0 allocations would erase the token used to query service registrations after upgrade [[GH-15121](https://github.com/hashicorp/nomad/issues/15121)]

## 1.4.2 (October 26, 2022)

SECURITY:

* event stream: Fixed a bug where ACL token expiration was not checked when emitting events [[GH-15013](https://github.com/hashicorp/nomad/issues/15013)]
* variables: Fixed a bug where non-sensitive variable metadata (paths and raft indexes) was exposed via the template `nomadVarList` function to other jobs in the same namespace. [[GH-15012](https://github.com/hashicorp/nomad/issues/15012)]

IMPROVEMENTS:

* cli: Added `-id-prefix-template` option to `nomad job dispatch` [[GH-14631](https://github.com/hashicorp/nomad/issues/14631)]
* cli: add nomad fmt to the CLI [[GH-14779](https://github.com/hashicorp/nomad/issues/14779)]
* deps: update go-memdb for goroutine leak fix [[GH-14983](https://github.com/hashicorp/nomad/issues/14983)]
* docker: improve memory usage for docker_logger [[GH-14875](https://github.com/hashicorp/nomad/issues/14875)]
* event stream: Added ACL role topic with create and delete types [[GH-14923](https://github.com/hashicorp/nomad/issues/14923)]
* scheduler: Allow jobs not requiring network resources even when no network is fingerprinted [[GH-14300](https://github.com/hashicorp/nomad/issues/14300)]
* ui: adds searching and filtering to the topology page [[GH-14913](https://github.com/hashicorp/nomad/issues/14913)]

BUG FIXES:

* acl: Callers should be able to read policies linked via roles to the token used [[GH-14982](https://github.com/hashicorp/nomad/issues/14982)]
* acl: Ensure all federated servers meet v.1.4.0 minimum before ACL roles can be written [[GH-14908](https://github.com/hashicorp/nomad/issues/14908)]
* acl: Fixed a bug where Nomad version checking for one-time tokens was enforced across regions [[GH-14912](https://github.com/hashicorp/nomad/issues/14912)]
* cli: prevent a panic when the Nomad API returns an error while collecting a debug bundle [[GH-14992](https://github.com/hashicorp/nomad/issues/14992)]
* client: Check ACL token expiry when resolving token within ACL cache [[GH-14922](https://github.com/hashicorp/nomad/issues/14922)]
* client: Fixed a bug where Nomad could not detect cores on recent RHEL systems [[GH-15027](https://github.com/hashicorp/nomad/issues/15027)]
* client: Fixed a bug where network fingerprinters were not reloaded when the client configuration was reloaded with SIGHUP [[GH-14615](https://github.com/hashicorp/nomad/issues/14615)]
* client: Resolve ACL roles within client ACL cache [[GH-14922](https://github.com/hashicorp/nomad/issues/14922)]
* consul: Fixed a bug where services continuously re-registered [[GH-14917](https://github.com/hashicorp/nomad/issues/14917)]
* consul: atomically register checks on initial service registration [[GH-14944](https://github.com/hashicorp/nomad/issues/14944)]
* deps: Update hashicorp/consul-template to 90370e07bf621811826b803fb633dadbfb4cf287; fixes template rerendering issues when only user or group set [[GH-15045](https://github.com/hashicorp/nomad/issues/15045)]
* deps: Update hashicorp/raft to v1.3.11; fixes unstable leadership on server removal [[GH-15021](https://github.com/hashicorp/nomad/issues/15021)]
* event stream: Check ACL token expiry when resolving tokens [[GH-14923](https://github.com/hashicorp/nomad/issues/14923)]
* event stream: Resolve ACL roles within ACL tokens [[GH-14923](https://github.com/hashicorp/nomad/issues/14923)]
* keyring: Fixed a bug where `nomad system gc` forced a root keyring rotation. [[GH-15009](https://github.com/hashicorp/nomad/issues/15009)]
* keyring: Fixed a bug where if a key is rotated immediately following a leader election, plans that are in-flight may get signed before the new leader has the key. Allow for a short timeout-and-retry to avoid rejecting plans. [[GH-14987](https://github.com/hashicorp/nomad/issues/14987)]
* keyring: Fixed a bug where keyring initialization is blocked by un-upgraded federated regions [[GH-14901](https://github.com/hashicorp/nomad/issues/14901)]
* keyring: Fixed a bug where root keyring garbage collection configuration values were not respected. [[GH-15009](https://github.com/hashicorp/nomad/issues/15009)]
* keyring: Fixed a bug where root keyring initialization could occur before the raft FSM on the leader was verified to be up-to-date. [[GH-14987](https://github.com/hashicorp/nomad/issues/14987)]
* keyring: Fixed a bug where root keyring replication could make incorrectly stale queries and exit early if those queries did not return the expected key. [[GH-14987](https://github.com/hashicorp/nomad/issues/14987)]
* keyring: Fixed a bug where the root keyring replicator's rate limiting would be skipped if the keyring replication exceeded the burst rate. [[GH-14987](https://github.com/hashicorp/nomad/issues/14987)]
* keyring: Removed root key garbage collection to avoid orphaned workload identities [[GH-15034](https://github.com/hashicorp/nomad/issues/15034)]
* nomad native service discovery: Ensure all local servers meet v.1.3.0 minimum before service registrations can be written [[GH-14924](https://github.com/hashicorp/nomad/issues/14924)]
* scheduler: Fixed a bug where version checking for disconnected clients handling was enforced across regions [[GH-14912](https://github.com/hashicorp/nomad/issues/14912)]
* servicedisco: Fixed a bug where job using checks could land on incompatible client [[GH-14868](https://github.com/hashicorp/nomad/issues/14868)]
* services: Fixed a regression where check task validation stopped allowing some configurations [[GH-14864](https://github.com/hashicorp/nomad/issues/14864)]
* ui: Fixed line charts to update x-axis (time) where relevant [[GH-14814](https://github.com/hashicorp/nomad/issues/14814)]
* ui: Fixes an issue where service tags would bleed past the edge of the screen [[GH-14832](https://github.com/hashicorp/nomad/issues/14832)]
* variables: Fixed a bug where Nomad version checking was not enforced for writing to variables [[GH-14912](https://github.com/hashicorp/nomad/issues/14912)]
* variables: Fixed a bug where getting empty results from listing variables resulted in a permission denied error. [[GH-15012](https://github.com/hashicorp/nomad/issues/15012)]

## 1.4.1 (October 06, 2022)

BUG FIXES:

* keyring: Fixed a panic that can occur during upgrades to 1.4.0 when initializing the keyring [[GH-14821](https://github.com/hashicorp/nomad/issues/14821)]

## 1.4.0 (October 04, 2022)

FEATURES:

* **ACL Roles:** Added support for ACL Roles. [[GH-14320](https://github.com/hashicorp/nomad/issues/14320)]
* **Nomad Native Service Discovery**: Add built-in support for checks on Nomad services [[GH-13715](https://github.com/hashicorp/nomad/issues/13715)]
* **Variables:** Added support for storing encrypted configuration values. [[GH-13000](https://github.com/hashicorp/nomad/issues/13000)]
* **UI Services table:** Display task-level services in addition to group-level services. [[GH-14199](https://github.com/hashicorp/nomad/issues/14199)]

BREAKING CHANGES:

* audit (Enterprise): fixed inconsistency in event filter logic [[GH-14212](https://github.com/hashicorp/nomad/issues/14212)]
* cli: `eval status -json` no longer supports listing all evals in JSON. Use `eval list -json`. [[GH-14651](https://github.com/hashicorp/nomad/issues/14651)]
* core: remove support for raft protocol version 2 [[GH-13467](https://github.com/hashicorp/nomad/issues/13467)]

SECURITY:

* client: recover from panics caused by artifact download to prevent the Nomad client from crashing [[GH-14696](https://github.com/hashicorp/nomad/issues/14696)]

IMPROVEMENTS:

* acl: ACL tokens can now be created with an expiration TTL. [[GH-14320](https://github.com/hashicorp/nomad/issues/14320)]
* api: return a more descriptive error when /v1/acl/bootstrap fails to decode request body [[GH-14629](https://github.com/hashicorp/nomad/issues/14629)]
* autopilot: upgrade to raft-autopilot library [[GH-14441](https://github.com/hashicorp/nomad/issues/14441)]
* cli: Removed deprecated network quota fields from `quota status` output [[GH-14468](https://github.com/hashicorp/nomad/issues/14468)]
* cli: `acl policy info` output format has changed to improve readability with large policy documents [[GH-14140](https://github.com/hashicorp/nomad/issues/14140)]
* cli: `operator debug` now writes newline-delimited JSON files for large collections [[GH-14610](https://github.com/hashicorp/nomad/issues/14610)]
* cli: ignore `-hcl2-strict` when -hcl1 is set. [[GH-14426](https://github.com/hashicorp/nomad/issues/14426)]
* cli: warn destructive update only when count is greater than 1 [[GH-13103](https://github.com/hashicorp/nomad/issues/13103)]
* client: Add built-in support for checks on nomad services [[GH-13715](https://github.com/hashicorp/nomad/issues/13715)]
* client: re-enable nss-based user lookups [[GH-14742](https://github.com/hashicorp/nomad/issues/14742)]
* connect: add namespace, job, and group to Envoy stats [[GH-14311](https://github.com/hashicorp/nomad/issues/14311)]
* connect: add nomad environment variables to envoy bootstrap [[GH-12959](https://github.com/hashicorp/nomad/issues/12959)]
* consul: Allow interpolation of task environment values into Consul Service Mesh configuration [[GH-14445](https://github.com/hashicorp/nomad/issues/14445)]
* consul: Enable setting custom tagged_addresses field [[GH-12951](https://github.com/hashicorp/nomad/issues/12951)]
* core: constraint operands are now compared numerically if operands are numbers [[GH-14722](https://github.com/hashicorp/nomad/issues/14722)]
* deps: Update fsouza/go-dockerclient to v1.8.2 [[GH-14112](https://github.com/hashicorp/nomad/issues/14112)]
* deps: Update go.etcd.io/bbolt to v1.3.6 [[GH-14025](https://github.com/hashicorp/nomad/issues/14025)]
* deps: Update google.golang.org/grpc to v1.48.0 [[GH-14103](https://github.com/hashicorp/nomad/issues/14103)]
* deps: Update gopsutil for improvements in fingerprinting on non-Linux platforms [[GH-14209](https://github.com/hashicorp/nomad/issues/14209)]
* deps: Updated `github.com/armon/go-metrics` to `v0.4.1` which includes a performance improvement for Prometheus sink [[GH-14493](https://github.com/hashicorp/nomad/issues/14493)]
* deps: Updated `github.com/hashicorp/go-version` to `v1.6.0` [[GH-14364](https://github.com/hashicorp/nomad/issues/14364)]
* deps: remove unused darwin C library [[GH-13894](https://github.com/hashicorp/nomad/issues/13894)]
* fingerprint: Add node attribute for number of reservable cores: `cpu.num_reservable_cores` [[GH-14694](https://github.com/hashicorp/nomad/issues/14694)]
* fingerprint: Consul and Vault attributes are no longer cleared on fingerprinting failure [[GH-14673](https://github.com/hashicorp/nomad/issues/14673)]
* jobspec: Added `strlen` HCL2 function to determine the length of a string [[GH-14463](https://github.com/hashicorp/nomad/issues/14463)]
* server: Log when a node's eligibility changes [[GH-14125](https://github.com/hashicorp/nomad/issues/14125)]
* ui: Display different message when trying to exec into a job with no task running. [[GH-14071](https://github.com/hashicorp/nomad/issues/14071)]
* ui: add service discovery, along with health checks, to job and allocation routes [[GH-14408](https://github.com/hashicorp/nomad/issues/14408)]
* ui: adds a sidebar to show in-page logs for a given task, accessible via job, client, or task group routes [[GH-14612](https://github.com/hashicorp/nomad/issues/14612)]
* ui: allow deep-dive clicks to tasks from client, job, and task group routes. [[GH-14592](https://github.com/hashicorp/nomad/issues/14592)]
* ui: attach timestamps and a visual indicator on failure to health checks in the Web UI [[GH-14677](https://github.com/hashicorp/nomad/issues/14677)]

BUG FIXES:

* api: Fixed a bug where the List Volume API did not include the `ControllerRequired` and `ResourceExhausted` fields. [[GH-14484](https://github.com/hashicorp/nomad/issues/14484)]
* cli: Ignore Vault token when generating job diff. [[GH-14424](https://github.com/hashicorp/nomad/issues/14424)]
* cli: fixed a bug in the `operator api` command where the HTTPS scheme was not always correctly calculated [[GH-14635](https://github.com/hashicorp/nomad/issues/14635)]
* cli: return exit code `255` when `nomad job plan` fails job validation. [[GH-14426](https://github.com/hashicorp/nomad/issues/14426)]
* cli: set content length on POST requests when using the `nomad operator api` command [[GH-14634](https://github.com/hashicorp/nomad/issues/14634)]
* client: Fixed bug where clients could attempt to connect to servers with invalid addresses retrieved from Consul. [[GH-14431](https://github.com/hashicorp/nomad/issues/14431)]
* core: prevent new allocations from overlapping execution with stopping allocations [[GH-10446](https://github.com/hashicorp/nomad/issues/10446)]
* csi: Fixed a bug where a volume that was successfully unmounted by the client but then failed controller unpublishing would not be marked free until garbage collection ran. [[GH-14675](https://github.com/hashicorp/nomad/issues/14675)]
* csi: Fixed a bug where the server would not send controller unpublish for a failed allocation. [[GH-14484](https://github.com/hashicorp/nomad/issues/14484)]
* csi: Fixed a data race in the volume unpublish endpoint that could result in claims being incorrectly marked as freed before being persisted to raft. [[GH-14484](https://github.com/hashicorp/nomad/issues/14484)]
* helpers: Fixed a bug where random stagger func did not protect against negative inputs [[GH-14497](https://github.com/hashicorp/nomad/issues/14497)]
* jobspec: Fixed a bug where an `artifact` with `headers` configuration would fail to parse when using HCLv1 [[GH-14637](https://github.com/hashicorp/nomad/issues/14637)]
* metrics: Update client `node_scheduling_eligibility` value with server heartbeats. [[GH-14483](https://github.com/hashicorp/nomad/issues/14483)]
* quotas (Enterprise): Fixed a server crashing panic when updating and checking a quota concurrently.
* rpc (Enterprise): check for spec changes in all regions when registering multiregion jobs [[GH-14519](https://github.com/hashicorp/nomad/issues/14519)]
* scheduler (Enterprise): Fixed bug where the scheduler would treat multiregion jobs as paused for job types that don't use deployments [[GH-14659](https://github.com/hashicorp/nomad/issues/14659)]
* template: Fixed a bug where the `splay` timeout was not being applied when `change_mode` was set to `script`. [[GH-14749](https://github.com/hashicorp/nomad/issues/14749)]
* ui: Remove extra space when displaying the version in the menu footer. [[GH-14457](https://github.com/hashicorp/nomad/issues/14457)]

## 1.3.15 (May 19, 2023)

BUG FIXES:

* bug: Corrected status description and modification time for canceled evaluations [[GH-17071](https://github.com/hashicorp/nomad/issues/17071)]
* client: Fixed a bug where restarting a terminal allocation turns it into a zombie where allocation and task hooks will run unexpectedly [[GH-17175](https://github.com/hashicorp/nomad/issues/17175)]
* client: clean up resources upon failure to restore task during client restart [[GH-17104](https://github.com/hashicorp/nomad/issues/17104)]
* scale: Fixed a bug where evals could be created with the wrong type [[GH-17092](https://github.com/hashicorp/nomad/issues/17092)]
* scheduler: Fixed a bug where implicit `spread` targets were treated as separate targets for scoring [[GH-17195](https://github.com/hashicorp/nomad/issues/17195)]
* scheduler: Fixed a bug where scores for spread scheduling could be -Inf [[GH-17198](https://github.com/hashicorp/nomad/issues/17198)]

## 1.3.14 (May 02, 2023)

IMPROVEMENTS:

* build: Update from Go 1.20.3 to Go 1.20.4 [[GH-17056](https://github.com/hashicorp/nomad/issues/17056)]
* core: Prevent `task.kill_timeout` being greater than `update.progress_deadline` [[GH-16761](https://github.com/hashicorp/nomad/issues/16761)]

BUG FIXES:

* api: Fixed filtering on maps with missing keys [[GH-16991](https://github.com/hashicorp/nomad/issues/16991)]
* build: Linux packages now have vendor label and set the default label to HashiCorp. This fix is implemented for any future releases, but will not be updated for historical releases [[GH-16071](https://github.com/hashicorp/nomad/issues/16071)]
* client: Fix CNI plugin version fingerprint when output includes protocol version [[GH-16776](https://github.com/hashicorp/nomad/issues/16776)]
* client: Fix address for ports in IPv6 networks [[GH-16723](https://github.com/hashicorp/nomad/issues/16723)]
* client: Fixed a bug where restarting proxy sidecar tasks failed [[GH-16815](https://github.com/hashicorp/nomad/issues/16815)]
* client: Prevent a panic when an allocation has a legacy task-level bridge network and uses a driver that does not create a network namespace [[GH-16921](https://github.com/hashicorp/nomad/issues/16921)]
* core: the deployment's list endpoint now supports look up by prefix using the wildcard for namespace [[GH-16792](https://github.com/hashicorp/nomad/issues/16792)]
* csi: gracefully recover tasks that use csi node plugins [[GH-16809](https://github.com/hashicorp/nomad/issues/16809)]
* docker: Fixed a bug where plugin config values were ignored [[GH-16713](https://github.com/hashicorp/nomad/issues/16713)]
* drain: Fixed a bug where drains would complete based on the server status and not the client status of an allocation [[GH-14348](https://github.com/hashicorp/nomad/issues/14348)]
* driver/exec: Fixed a bug where `cap_drop` and `cap_add` would not expand capabilities [[GH-16643](https://github.com/hashicorp/nomad/issues/16643)]
* scale: Do not allow scale requests for jobs of type system [[GH-16969](https://github.com/hashicorp/nomad/issues/16969)]
* scheduler: Fix reconciliation of reconnecting allocs when the replacement allocations are not running [[GH-16609](https://github.com/hashicorp/nomad/issues/16609)]
* scheduler: honor false value for distinct_hosts constraint [[GH-16907](https://github.com/hashicorp/nomad/issues/16907)]
* server: Added verification of cron jobs already running before forcing new evals right after leader change [[GH-16583](https://github.com/hashicorp/nomad/issues/16583)]
* services: Fixed a bug preventing group service deregistrations after alloc restarts [[GH-16905](https://github.com/hashicorp/nomad/issues/16905)]

## 1.3.13 (April 04, 2023)

SECURITY:

* build: update to Go 1.20.3 to prevent denial of service attack via malicious HTTP headers [CVE-2023-24534](https://cve.mitre.org/cgi-bin/cvename.cgi?name=CVE-2023-24534) [[GH-16788](https://github.com/hashicorp/nomad/issues/16788)]

## 1.3.12 (March 21, 2023)

IMPROVEMENTS:

* build: Update to go1.20.2 [[GH-16427](https://github.com/hashicorp/nomad/issues/16427)]

BUG FIXES:

* client: Fixed a bug where clients using Consul discovery to join the cluster would get permission denied errors [[GH-16490](https://github.com/hashicorp/nomad/issues/16490)]
* client: Fixed a bug where cpuset initialization fails after Client restart [[GH-16467](https://github.com/hashicorp/nomad/issues/16467)]
* plugin: Add missing fields to `TaskConfig` so they can be accessed by external task drivers [[GH-16434](https://github.com/hashicorp/nomad/issues/16434)]
* services: Fixed a bug where a service would be deregistered twice [[GH-16289](https://github.com/hashicorp/nomad/issues/16289)]

## 1.3.11 (March 10, 2023)

IMPROVEMENTS:

* env/ec2: update cpu metadata [[GH-16417](https://github.com/hashicorp/nomad/issues/16417)]

BUG FIXES:

* client: Fixed a bug where clients used the serf advertise address to connect to servers when using Consul auto-discovery [[GH-16217](https://github.com/hashicorp/nomad/issues/16217)]
* docker: Fixed a bug where pause containers would be erroneously removed [[GH-16352](https://github.com/hashicorp/nomad/issues/16352)]
* scheduler: Fixed a bug where collisions in dynamic port offerings would result in spurious plan-for-node-rejected errors [[GH-16401](https://github.com/hashicorp/nomad/issues/16401)]
* server: Fixed a bug where deregistering a job that was already garbage collected would create a new evaluation [[GH-16287](https://github.com/hashicorp/nomad/issues/16287)]
* server: Fixed a bug where node updates that produced errors from service discovery or CSI plugin updates were not logged [[GH-16287](https://github.com/hashicorp/nomad/issues/16287)]
* server: Fixed a bug where the `system reconcile summaries` command and API would not return any scheduler-related errors [[GH-16287](https://github.com/hashicorp/nomad/issues/16287)]

## 1.3.10 (March 01, 2023)

BREAKING CHANGES:

* core: Ensure no leakage of evaluations for batch jobs. Prior to this change allocations and evaluations for batch jobs were never garbage collected until the batch job was explicitly stopped. The new `batch_eval_gc_threshold` server configuration controls how often they are collected. The default threshold is `24h`. [[GH-15097](https://github.com/hashicorp/nomad/issues/15097)]

IMPROVEMENTS:

* client: detect and cleanup leaked iptables rules [[GH-15407](https://github.com/hashicorp/nomad/issues/15407)]
* consul: add client configuration for grpc_ca_file [[GH-15701](https://github.com/hashicorp/nomad/issues/15701)]
* env/ec2: update cpu metadata [[GH-15770](https://github.com/hashicorp/nomad/issues/15770)]
* fingerprint: Detect CNI plugins and set versions as node attributes [[GH-15452](https://github.com/hashicorp/nomad/issues/15452)]

DEPRECATIONS:

* api: The connect `ConsulExposeConfig.Path` field is deprecated in favor of `ConsulExposeConfig.Paths` [[GH-15541](https://github.com/hashicorp/nomad/issues/15541)]
* api: The connect `ConsulProxy.ExposeConfig` field is deprecated in favor of `ConsulProxy.Expose` [[GH-15541](https://github.com/hashicorp/nomad/issues/15541)]

BUG FIXES:

* acl: Fixed a bug where creating/updating a policy which was invalid would return a 404 status code, not a 400 [[GH-16000](https://github.com/hashicorp/nomad/issues/16000)]
* agent: Make agent syslog log level follow log_level config [[GH-15625](https://github.com/hashicorp/nomad/issues/15625)]
* api: Added missing node states to NodeStatus constants [[GH-16166](https://github.com/hashicorp/nomad/issues/16166)]
* api: Fix stale querystring parameter value as boolean [[GH-15605](https://github.com/hashicorp/nomad/issues/15605)]
* api: Fixed a bug where exposeConfig field was not provided correctly when getting the jobs via the API [[GH-15541](https://github.com/hashicorp/nomad/issues/15541)]
* api: Fixed a nil pointer dereference when periodic jobs are missing their periodic spec [[GH-13845](https://github.com/hashicorp/nomad/issues/13845)]
* cgutil: handle panic coming from runc helper method [[GH-16180](https://github.com/hashicorp/nomad/issues/16180)]
* cli: Fixed a panic in `deployment status` when rollback deployments are slow to appear [[GH-16011](https://github.com/hashicorp/nomad/issues/16011)]
* connect: ingress http/2/grpc listeners may exclude hosts [[GH-15749](https://github.com/hashicorp/nomad/issues/15749)]
* consul: Fixed a bug where acceptable service identity on Consul token was not accepted [[GH-15928](https://github.com/hashicorp/nomad/issues/15928)]
* consul: Fixed a bug where consul token was not respected when reverting a job [[GH-15996](https://github.com/hashicorp/nomad/issues/15996)]
* consul: Fixed a bug where services would continuously re-register when using ipv6 [[GH-15411](https://github.com/hashicorp/nomad/issues/15411)]
* core: enforce strict ordering that node status updates are recorded after allocation updates for reconnecting clients [[GH-15808](https://github.com/hashicorp/nomad/issues/15808)]
* csi: Fixed a bug where a crashing plugin could panic the Nomad client [[GH-15518](https://github.com/hashicorp/nomad/issues/15518)]
* csi: Fixed a bug where secrets that include '=' were incorrectly rejected [[GH-15670](https://github.com/hashicorp/nomad/issues/15670)]
* csi: Fixed a bug where volumes in non-default namespaces could not be scheduled for system or sysbatch jobs [[GH-15372](https://github.com/hashicorp/nomad/issues/15372)]
* csi: Fixed potential state store corruption when garbage collecting CSI volume claims or checking whether it's safe to force-deregister a volume [[GH-16256](https://github.com/hashicorp/nomad/issues/16256)]
* docker: Fixed a bug where images referenced by multiple tags would not be GC'd [[GH-15962](https://github.com/hashicorp/nomad/issues/15962)]
* docker: Fixed a bug where infra_image did not get alloc_id label [[GH-15898](https://github.com/hashicorp/nomad/issues/15898)]
* docker: configure restart policy for bridge network pause container [[GH-15732](https://github.com/hashicorp/nomad/issues/15732)]
* event stream: Fixed a bug where undefined ACL policies on the request's ACL would result in incorrect authentication errors [[GH-15495](https://github.com/hashicorp/nomad/issues/15495)]
* fix: Add the missing option propagation_mode for volume_mount [[GH-15626](https://github.com/hashicorp/nomad/issues/15626)]
* parser: Fixed a panic in the job spec parser when a variable validation block was missing its condition [[GH-16018](https://github.com/hashicorp/nomad/issues/16018)]
* scheduler (Enterprise): Fixed a bug that prevented new allocations from multiregion jobs to be placed in situations where other regions are not involved, such as node updates. [[GH-15325](https://github.com/hashicorp/nomad/issues/15325)]
* template: Fixed a bug that caused the chage script to fail to run [[GH-15915](https://github.com/hashicorp/nomad/issues/15915)]
* ui: Fix allocation memory chart to display the same value as the CLI [[GH-15909](https://github.com/hashicorp/nomad/issues/15909)]
* ui: Fix navigation to pages for jobs that are not in the default namespace [[GH-15906](https://github.com/hashicorp/nomad/issues/15906)]
* volumes: Fixed a bug where `per_alloc` was allowed for volume blocks on system and sysbatch jobs, which do not have an allocation index [[GH-16030](https://github.com/hashicorp/nomad/issues/16030)]

## 1.3.9 (February 14, 2023)

SECURITY:

* artifact: Provide mitigations against unbounded artifact decompression [[GH-16126](https://github.com/hashicorp/nomad/issues/16126)]
* build: Update to go1.20.1 [[GH-16182](https://github.com/hashicorp/nomad/issues/16182)]

## 1.3.8 (November 21, 2022)

BUG FIXES:

* api: Ensure all request body decode errors return a 400 status code [[GH-15252](https://github.com/hashicorp/nomad/issues/15252)]
* cleanup: fixed missing timer.Reset for plan queue stat emitter [[GH-15134](https://github.com/hashicorp/nomad/issues/15134)]
* client: Fixed a bug where tasks would restart without waiting for interval [[GH-15215](https://github.com/hashicorp/nomad/issues/15215)]
* client: fixed a bug where non-`docker` tasks with network isolation would leak network namespaces and iptables rules if the client was restarted while they were running [[GH-15214](https://github.com/hashicorp/nomad/issues/15214)]
* client: prevent allocations from failing on client reconnect by retrying RPC requests when no servers are available yet [[GH-15140](https://github.com/hashicorp/nomad/issues/15140)]
* csi: Fixed race condition that can cause a panic when volume is garbage collected [[GH-15101](https://github.com/hashicorp/nomad/issues/15101)]
* device: Fixed a bug where device plugins would not fingerprint on startup [[GH-15125](https://github.com/hashicorp/nomad/issues/15125)]
* drivers: Fixed a bug where one goroutine was leaked per task [[GH-15180](https://github.com/hashicorp/nomad/issues/15180)]
* drivers: pass missing `propagation_mode` configuration for volume mounts to external plugins [[GH-15096](https://github.com/hashicorp/nomad/issues/15096)]
* event_stream: fixed a bug where dynamic port values would fail to serialize in the event stream [[GH-12916](https://github.com/hashicorp/nomad/issues/12916)]
* fingerprint: Ensure Nomad can correctly fingerprint Consul gRPC where the Consul agent is running v1.14.0 or greater [[GH-15309](https://github.com/hashicorp/nomad/issues/15309)]
* scheduler: Fixed a bug that prevented disconnected allocations to be updated after they reconnect. [[GH-15068](https://github.com/hashicorp/nomad/issues/15068)]
* scheduler: Prevent unnecessary placements when disconnected allocations reconnect. [[GH-15068](https://github.com/hashicorp/nomad/issues/15068)]
* template: Fixed a bug where template could cause agent panic on startup [[GH-15192](https://github.com/hashicorp/nomad/issues/15192)]

## 1.3.7 (October 26, 2022)

IMPROVEMENTS:

* deps: update go-memdb for goroutine leak fix [[GH-14983](https://github.com/hashicorp/nomad/issues/14983)]
* docker: improve memory usage for docker_logger [[GH-14875](https://github.com/hashicorp/nomad/issues/14875)]

BUG FIXES:

* acl: Fixed a bug where Nomad version checking for one-time tokens was enforced across regions [[GH-14911](https://github.com/hashicorp/nomad/issues/14911)]
* client: Fixed a bug where Nomad could not detect cores on recent RHEL systems [[GH-15027](https://github.com/hashicorp/nomad/issues/15027)]
* consul: Fixed a bug where services continuously re-registered [[GH-14917](https://github.com/hashicorp/nomad/issues/14917)]
* consul: atomically register checks on initial service registration [[GH-14944](https://github.com/hashicorp/nomad/issues/14944)]
* deps: Update hashicorp/raft to v1.3.11; fixes unstable leadership on server removal [[GH-15021](https://github.com/hashicorp/nomad/issues/15021)]
* nomad native service discovery: Ensure all local servers meet v.1.3.0 minimum before service registrations can be written [[GH-14924](https://github.com/hashicorp/nomad/issues/14924)]
* scheduler: Fixed a bug where version checking for disconnected clients handling was enforced across regions [[GH-14911](https://github.com/hashicorp/nomad/issues/14911)]

## 1.3.6 (October 04, 2022)

SECURITY:

* client: recover from panics caused by artifact download to prevent the Nomad client from crashing [[GH-14696](https://github.com/hashicorp/nomad/issues/14696)]

IMPROVEMENTS:

* api: return a more descriptive error when /v1/acl/bootstrap fails to decode request body [[GH-14629](https://github.com/hashicorp/nomad/issues/14629)]
* cli: ignore `-hcl2-strict` when -hcl1 is set. [[GH-14426](https://github.com/hashicorp/nomad/issues/14426)]
* cli: warn destructive update only when count is greater than 1 [[GH-13103](https://github.com/hashicorp/nomad/issues/13103)]
* consul: Allow interpolation of task environment values into Consul Service Mesh configuration [[GH-14445](https://github.com/hashicorp/nomad/issues/14445)]
* ui: Display different message when trying to exec into a job with no task running. [[GH-14071](https://github.com/hashicorp/nomad/issues/14071)]

BUG FIXES:

* api: Fixed a bug where the List Volume API did not include the `ControllerRequired` and `ResourceExhausted` fields. [[GH-14484](https://github.com/hashicorp/nomad/issues/14484)]
* cli: Ignore Vault token when generating job diff. [[GH-14424](https://github.com/hashicorp/nomad/issues/14424)]
* cli: fixed a bug in the `operator api` command where the HTTPS scheme was not always correctly calculated [[GH-14635](https://github.com/hashicorp/nomad/issues/14635)]
* cli: return exit code `255` when `nomad job plan` fails job validation. [[GH-14426](https://github.com/hashicorp/nomad/issues/14426)]
* cli: set content length on POST requests when using the `nomad operator api` command [[GH-14634](https://github.com/hashicorp/nomad/issues/14634)]
* client: Fixed bug where clients could attempt to connect to servers with invalid addresses retrieved from Consul. [[GH-14431](https://github.com/hashicorp/nomad/issues/14431)]
* csi: Fixed a bug where a volume that was successfully unmounted by the client but then failed controller unpublishing would not be marked free until garbage collection ran. [[GH-14675](https://github.com/hashicorp/nomad/issues/14675)]
* csi: Fixed a bug where the server would not send controller unpublish for a failed allocation. [[GH-14484](https://github.com/hashicorp/nomad/issues/14484)]
* csi: Fixed a data race in the volume unpublish endpoint that could result in claims being incorrectly marked as freed before being persisted to raft. [[GH-14484](https://github.com/hashicorp/nomad/issues/14484)]
* helpers: Fixed a bug where random stagger func did not protect against negative inputs [[GH-14497](https://github.com/hashicorp/nomad/issues/14497)]
* jobspec: Fixed a bug where an `artifact` with `headers` configuration would fail to parse when using HCLv1 [[GH-14637](https://github.com/hashicorp/nomad/issues/14637)]
* metrics: Update client `node_scheduling_eligibility` value with server heartbeats. [[GH-14483](https://github.com/hashicorp/nomad/issues/14483)]
* quotas (Enterprise): Fixed a server crashing panic when updating and checking a quota concurrently.
* rpc: check for spec changes in all regions when registering multiregion jobs [[GH-14519](https://github.com/hashicorp/nomad/issues/14519)]
* scheduler: Fixed bug where the scheduler would treat multiregion jobs as paused for job types that don't use deployments [[GH-14659](https://github.com/hashicorp/nomad/issues/14659)]
* template: Fixed a bug where the `splay` timeout was not being applied when `change_mode` was set to `script`. [[GH-14749](https://github.com/hashicorp/nomad/issues/14749)]
* ui: Remove extra space when displaying the version in the menu footer. [[GH-14457](https://github.com/hashicorp/nomad/issues/14457)]

## 1.3.5 (August 31, 2022)

IMPROVEMENTS:

* cgroups: use cgroup.kill interface file when using cgroups v2 [[GH-14371](https://github.com/hashicorp/nomad/issues/14371)]
* consul: Reduce load on Consul leader server by allowing stale results when listing namespaces. [[GH-12953](https://github.com/hashicorp/nomad/issues/12953)]

BUG FIXES:

* cli: Fixed a bug where forcing a periodic job would fail if the job ID prefix-matched other periodic jobs [[GH-14333](https://github.com/hashicorp/nomad/issues/14333)]
* template: Fixed a bug that could cause Nomad to panic when using `change_mode = "script"` [[GH-14374](https://github.com/hashicorp/nomad/issues/14374)]
* ui: Revert a change that resulted in UI errors when ACLs were not used. [[GH-14381](https://github.com/hashicorp/nomad/issues/14381)]

## 1.3.4 (August 25, 2022)

IMPROVEMENTS:

* api: HTTP server now returns a 429 error code when hitting the connection limit [[GH-13621](https://github.com/hashicorp/nomad/issues/13621)]
* build: update to go1.19 [[GH-14132](https://github.com/hashicorp/nomad/issues/14132)]
* cli: `operator debug` now outputs current leader to debug bundle [[GH-13472](https://github.com/hashicorp/nomad/issues/13472)]
* cli: `operator snapshot state` supports `-filter` expressions and avoids writing large temporary files [[GH-13658](https://github.com/hashicorp/nomad/issues/13658)]
* client: add option to restart all tasks of an allocation, regardless of lifecycle type or state. [[GH-14127](https://github.com/hashicorp/nomad/issues/14127)]
* client: only start poststop tasks after poststart tasks are done. [[GH-14127](https://github.com/hashicorp/nomad/issues/14127)]
* deps: Updated `github.com/hashicorp/go-discover` to latest to allow setting the AWS endpoint definition [[GH-13491](https://github.com/hashicorp/nomad/issues/13491)]
* driver/docker: Added config option to disable container healthcheck [[GH-14089](https://github.com/hashicorp/nomad/issues/14089)]
* qemu: Added option to configure `drive_interface` [[GH-11864](https://github.com/hashicorp/nomad/issues/11864)]
* sentinel: add the ability to reference the namespace and Nomad acl token in policies [[GH-14171](https://github.com/hashicorp/nomad/issues/14171)]
* template: add script change_mode that allows scripts to be executed on template change [[GH-13972](https://github.com/hashicorp/nomad/issues/13972)]
* ui: Add button to restart all tasks in an allocation. [[GH-14223](https://github.com/hashicorp/nomad/issues/14223)]
* ui: add general keyboard navigation to the Nomad UI [[GH-14138](https://github.com/hashicorp/nomad/issues/14138)]

BUG FIXES:

* api: cleanup whitespace from failed api response body [[GH-14145](https://github.com/hashicorp/nomad/issues/14145)]
* cli: Fixed a bug where job validation requeset was not sent to leader [[GH-14065](https://github.com/hashicorp/nomad/issues/14065)]
* cli: Fixed a bug where the memory usage reported by Allocation Resource Utilization is zero on systems using cgroups v2 [[GH-14069](https://github.com/hashicorp/nomad/issues/14069)]
* cli: Fixed a bug where vault token not respected in plan command [[GH-14088](https://github.com/hashicorp/nomad/issues/14088)]
* client/logmon: fixed a bug where logmon cannot find nomad executable [[GH-14297](https://github.com/hashicorp/nomad/issues/14297)]
* client: Fixed a bug where cpuset initialization would not work on first agent startup [[GH-14230](https://github.com/hashicorp/nomad/issues/14230)]
* client: Fixed a bug where user lookups would hang or panic [[GH-14248](https://github.com/hashicorp/nomad/issues/14248)]
* client: Fixed a problem calculating a services namespace [[GH-13493](https://github.com/hashicorp/nomad/issues/13493)]
* csi: Fixed a bug where volume claims on lost or garbage collected nodes could not be freed [[GH-13301](https://github.com/hashicorp/nomad/issues/13301)]
* template: Fixed a bug where job templates would use `uid` and `gid` 0 after upgrading to Nomad 1.3.3, causing tasks to fail with the error `failed looking up user: managing file ownership is not supported on Windows`. [[GH-14203](https://github.com/hashicorp/nomad/issues/14203)]
* ui: Fixed a bug that caused the allocation details page to display the stats bar chart even if the task was pending. [[GH-14224](https://github.com/hashicorp/nomad/issues/14224)]
* ui: Removes duplicate breadcrumb header when navigating from child job back to parent. [[GH-14115](https://github.com/hashicorp/nomad/issues/14115)]
* vault: Fixed a bug where Vault clients were recreated when the server configuration was reloaded, even if there were no changes to the Vault configuration. [[GH-14298](https://github.com/hashicorp/nomad/issues/14298)]
* vault: Fixed a bug where changing the Vault configuration `namespace` field was not detected as a change during server configuration reload. [[GH-14298](https://github.com/hashicorp/nomad/issues/14298)]

## 1.3.3 (August 05, 2022)

IMPROVEMENTS:

* build: Update go toolchain to 1.18.5 [[GH-13956](https://github.com/hashicorp/nomad/pull/13956)]
* csi: Add `stage_publish_base_dir` field to `csi_plugin` block to support plugins that require a specific staging/publishing directory for mounts [[GH-13919](https://github.com/hashicorp/nomad/issues/13919)]
* qemu: use shorter socket file names to reduce the chance of hitting the max path length [[GH-13971](https://github.com/hashicorp/nomad/issues/13971)]
* template: Expose consul-template configuration options at the client level for `nomad_retry`. [[GH-13907](https://github.com/hashicorp/nomad/issues/13907)]
* template: Templates support new uid/gid parameter pair [[GH-13755](https://github.com/hashicorp/nomad/issues/13755)]
* ui: Reorder and apply the same style to the Evaluations list page filters to match the Job list page. [[GH-13866](https://github.com/hashicorp/nomad/issues/13866)]

BUG FIXES:

* acl: Fixed a bug where the timestamp for expiring one-time tokens was not deterministic between servers [[GH-13737](https://github.com/hashicorp/nomad/issues/13737)]
* deployments: Fixed a bug that prevented auto-approval if canaries were marked as unhealthy during deployment [[GH-14001](https://github.com/hashicorp/nomad/issues/14001)]
* metrics: Fixed a bug where blocked evals with no class produced no dc:class scope metrics [[GH-13786](https://github.com/hashicorp/nomad/issues/13786)]
* namespaces: Fixed a bug that allowed deleting a namespace that contained a CSI volume [[GH-13880](https://github.com/hashicorp/nomad/issues/13880)]
* qemu: restore the monitor socket path when restoring a QEMU task. [[GH-14000](https://github.com/hashicorp/nomad/issues/14000)]
* servicedisco: Fixed a bug where non-unique services would escape job validation [[GH-13869](https://github.com/hashicorp/nomad/issues/13869)]
* ui: Add missing breadcrumb in the Evaluations page. [[GH-13865](https://github.com/hashicorp/nomad/issues/13865)]
* ui: Fixed a bug where task memory was reported as zero on systems using cgroups v2 [[GH-13670](https://github.com/hashicorp/nomad/issues/13670)]

## 1.3.2 (July 13, 2022)

IMPROVEMENTS:

* agent: Added delete support to the eval HTTP API [[GH-13492](https://github.com/hashicorp/nomad/issues/13492)]
* agent: emit a warning message if the agent starts with `bootstrap_expect` set to an even number. [[GH-12961](https://github.com/hashicorp/nomad/issues/12961)]
* agent: logs are no longer buffered at startup when logging in JSON format [[GH-13076](https://github.com/hashicorp/nomad/issues/13076)]
* api: enable setting `?choose` parameter when querying services [[GH-12862](https://github.com/hashicorp/nomad/issues/12862)]
* api: refactor ACL check when using the all namespaces wildcard in the job and alloc list endpoints [[GH-13608](https://github.com/hashicorp/nomad/issues/13608)]
* api: support Authorization Bearer header in lieu of X-Nomad-Token header [[GH-12534](https://github.com/hashicorp/nomad/issues/12534)]
* bootstrap: Added option to allow for an operator generated bootstrap token to be passed to the `acl bootstrap` command [[GH-12520](https://github.com/hashicorp/nomad/issues/12520)]
* cli: Added `delete` command to the eval CLI [[GH-13492](https://github.com/hashicorp/nomad/issues/13492)]
* cli: Added `scheduler get-config` and `scheduler set-config` commands to the operator CLI [[GH-13045](https://github.com/hashicorp/nomad/issues/13045)]
* cli: always display job ID and namespace in the `eval status` command [[GH-13581](https://github.com/hashicorp/nomad/issues/13581)]
* cli: display namespace and node ID in the `eval list` command and when `eval status` matches multiple evals [[GH-13581](https://github.com/hashicorp/nomad/issues/13581)]
* cli: update default redis and use nomad service discovery [[GH-13044](https://github.com/hashicorp/nomad/issues/13044)]
* client: added more fault tolerant defaults for template configuration [[GH-13041](https://github.com/hashicorp/nomad/issues/13041)]
* core: Added the ability to pause and un-pause the eval broker and blocked eval broker [[GH-13045](https://github.com/hashicorp/nomad/issues/13045)]
* core: On node updates skip creating evaluations for jobs not in the node's datacenter. [[GH-12955](https://github.com/hashicorp/nomad/issues/12955)]
* core: automatically mark clients with recurring plan rejections as ineligible [[GH-13421](https://github.com/hashicorp/nomad/issues/13421)]
* driver/docker: Eliminate excess Docker registry pulls for the `infra_image` when it already exists locally. [[GH-13265](https://github.com/hashicorp/nomad/issues/13265)]
* fingerprint: add support for detecting kernel architecture of clients. (attribute: `kernel.arch`) [[GH-13182](https://github.com/hashicorp/nomad/issues/13182)]
* hcl: added support for using the `filebase64` function in jobspecs [[GH-11791](https://github.com/hashicorp/nomad/issues/11791)]
* metrics: emit `nomad.nomad.plan.rejection_tracker.node_score` metric for the number of times a node had a plan rejection within the past time window [[GH-13421](https://github.com/hashicorp/nomad/issues/13421)]
* qemu: add support for guest agent socket [[GH-12800](https://github.com/hashicorp/nomad/issues/12800)]
* ui: Namespace filter query paramters are now isolated by route [[GH-13679](https://github.com/hashicorp/nomad/issues/13679)]

BUG FIXES:

* api: Fix listing evaluations with the wildcard namespace and an ACL token [[GH-13530](https://github.com/hashicorp/nomad/issues/13530)]
* api: Fixed a bug where Consul token was not respected for job revert API [[GH-13065](https://github.com/hashicorp/nomad/issues/13065)]
* cli: Fixed a bug in the names of the `node drain` and `node status` sub-commands [[GH-13656](https://github.com/hashicorp/nomad/issues/13656)]
* cli: Fixed a bug where job validate did not respect vault token or namespace [[GH-13070](https://github.com/hashicorp/nomad/issues/13070)]
* client: Fixed a bug where max_kill_timeout client config was ignored [[GH-13626](https://github.com/hashicorp/nomad/issues/13626)]
* client: Fixed a bug where network.dns block was not interpolated [[GH-12817](https://github.com/hashicorp/nomad/issues/12817)]
* cni: Fixed a bug where loopback address was not set for all drivers [[GH-13428](https://github.com/hashicorp/nomad/issues/13428)]
* connect: Added missing ability of setting Connect upstream destination namespace [[GH-13125](https://github.com/hashicorp/nomad/issues/13125)]
* core: Fixed a bug where an evicted batch job would not be rescheduled [[GH-13205](https://github.com/hashicorp/nomad/issues/13205)]
* core: Fixed a bug where blocked eval resources were incorrectly computed [[GH-13104](https://github.com/hashicorp/nomad/issues/13104)]
* core: Fixed a bug where reserved ports on multiple node networks would be treated as a collision. `client.reserved.reserved_ports` is now merged into each `host_network`'s reserved ports instead of being treated as a collision. [[GH-13651](https://github.com/hashicorp/nomad/issues/13651)]
* core: Fixed a bug where the plan applier could deadlock if leader's state lagged behind plan's creation index for more than 5 seconds. [[GH-13407](https://github.com/hashicorp/nomad/issues/13407)]
* csi: Fixed a regression where a timeout was introduced that prevented some plugins from running by marking them as unhealthy after 30s by introducing a configurable `health_timeout` field [[GH-13340](https://github.com/hashicorp/nomad/issues/13340)]
* csi: Fixed a scheduler bug where failed feasibility checks would return early and prevent processing additional nodes [[GH-13274](https://github.com/hashicorp/nomad/issues/13274)]
* docker: Fixed a bug where cgroups-v1 parent was being set [[GH-13058](https://github.com/hashicorp/nomad/issues/13058)]
* lifecycle: fixed a bug where sidecar tasks were not being stopped last [[GH-13055](https://github.com/hashicorp/nomad/issues/13055)]
* state: Fix listing evaluations from all namespaces [[GH-13551](https://github.com/hashicorp/nomad/issues/13551)]
* ui: Allow running jobs from a namespace-limited token [[GH-13659](https://github.com/hashicorp/nomad/issues/13659)]
* ui: Fix a bug that prevented viewing the details of an evaluation in a non-default namespace [[GH-13530](https://github.com/hashicorp/nomad/issues/13530)]
* ui: Fixed a bug that prevented the UI task exec functionality to work from behind a reverse proxy. [[GH-12925](https://github.com/hashicorp/nomad/issues/12925)]
* ui: Fixed an issue where editing or running a job with a namespace via the UI would throw a 404 on redirect. [[GH-13588](https://github.com/hashicorp/nomad/issues/13588)]
* ui: fixed a bug where links to jobs with "@" in their name would mis-identify namespace and 404 [[GH-13012](https://github.com/hashicorp/nomad/issues/13012)]
* volumes: Fixed a bug where additions, updates, or removals of host volumes or CSI volumes were not treated as destructive updates [[GH-13008](https://github.com/hashicorp/nomad/issues/13008)]

## 1.3.1 (May 19, 2022)

SECURITY:

* A vulnerability was identified in the go-getter library that Nomad uses for its artifacts such that a specially crafted Nomad jobspec can be used for privilege escalation onto client agent hosts. [CVE-2022-30324](https://cve.mitre.org/cgi-bin/cvename.cgi?name=CVE-2022-30324) [[GH-13057](https://github.com/hashicorp/nomad/issues/13057)]

BUG FIXES:

* agent: fixed a panic on startup when the `server.protocol_version` config parameter was set [[GH-12962](https://github.com/hashicorp/nomad/issues/12962)]

## 1.3.0 (May 11, 2022)

FEATURES:

* **Edge compute improvements**: Added support for reconnecting healthy allocations when disconnected clients reconnect. [[GH-12476](https://github.com/hashicorp/nomad/issues/12476)]
* **Native service discovery**: Register and discover services using builtin simple service discovery. [[GH-12368](https://github.com/hashicorp/nomad/issues/12368)]

BREAKING CHANGES:

* agent: The state database on both clients and servers will automatically migrate its underlying database on startup. Downgrading to a previous version of an agent after upgrading it to Nomad 1.3 is not supported. [[GH-12107](https://github.com/hashicorp/nomad/issues/12107)]
* client: The client state store will be automatically migrated to a new schema version when upgrading a client. Downgrading to a previous version of the client after upgrading it to Nomad 1.3 is not supported. To downgrade safely, users should erase the Nomad client's data directory. [[GH-12078](https://github.com/hashicorp/nomad/issues/12078)]
* connect: Consul Service Identity ACL tokens automatically generated for Connect services are now
created as Local rather than Global tokens. Nomad clusters with Connect services making cross-Consul
datacenter requests will need to ensure their Consul agents are configured with anonymous ACL tokens
of sufficient node and service read permissions. [[GH-8068](https://github.com/hashicorp/nomad/issues/8068)]
* connect: The minimum Consul version supported by Nomad's Connect integration is now Consul v1.8.0. [[GH-8068](https://github.com/hashicorp/nomad/issues/8068)]
* csi: The client filesystem layout for CSI plugins has been updated to correctly handle the lifecycle of multiple allocations serving the same plugin. Running plugin tasks will not be updated after upgrading the client, but it is recommended to redeploy CSI plugin jobs after upgrading the cluster. [[GH-12078](https://github.com/hashicorp/nomad/issues/12078)]
* raft: The default raft protocol version is now 3 so you must follow the [Upgrading to Raft Protocol 3](https://www.nomadproject.io/docs/upgrade#upgrading-to-raft-protocol-3) guide when upgrading an existing cluster to Nomad 1.3.0. Downgrading the raft protocol version is not supported. [[GH-11572](https://github.com/hashicorp/nomad/issues/11572)]

SECURITY:

* server: validate mTLS certificate names on agent to agent endpoints [[GH-11956](https://github.com/hashicorp/nomad/issues/11956)]

IMPROVEMENTS:

* agent: Switch from boltdb/bolt to go.etcd.io/bbolt [[GH-12107](https://github.com/hashicorp/nomad/issues/12107)]
* api: Add `related` query parameter to the Evaluation details endpoint [[GH-12305](https://github.com/hashicorp/nomad/issues/12305)]
* api: Add support for filtering and pagination to the jobs and volumes list endpoint [[GH-12186](https://github.com/hashicorp/nomad/issues/12186)]
* api: Add support for filtering and pagination to the node list endpoint [[GH-12727](https://github.com/hashicorp/nomad/issues/12727)]
* api: Add support for filtering, sorting, and pagination to the ACL tokens and allocations list endpoint [[GH-12186](https://github.com/hashicorp/nomad/issues/12186)]
* api: Added ParseHCLOpts helper func to ease parsing HCLv1 jobspecs [[GH-12777](https://github.com/hashicorp/nomad/issues/12777)]
* api: CSI secrets for list and delete snapshots are now passed in HTTP headers [[GH-12144](https://github.com/hashicorp/nomad/issues/12144)]
* api: `AllocFS.Logs` now explicitly closes frames channel after being canceled [[GH-12248](https://github.com/hashicorp/nomad/issues/12248)]
* api: default to using `DefaultPooledTransport` client to support keep-alive by default [[GH-12492](https://github.com/hashicorp/nomad/issues/12492)]
* api: filter values of evaluation and deployment list api endpoints [[GH-12034](https://github.com/hashicorp/nomad/issues/12034)]
* api: sort return values of evaluation and deployment list api endpoints by creation index [[GH-12054](https://github.com/hashicorp/nomad/issues/12054)]
* build: make targets now respect GOBIN variable [[GH-12077](https://github.com/hashicorp/nomad/issues/12077)]
* build: upgrade and speedup circleci configuration [[GH-11889](https://github.com/hashicorp/nomad/issues/11889)]
* cli: Added -json flag to `nomad job {run,plan,validate}` to support parsing JSON formatted jobs [[GH-12591](https://github.com/hashicorp/nomad/issues/12591)]
* cli: Added -os flag to node status to display operating system name [[GH-12388](https://github.com/hashicorp/nomad/issues/12388)]
* cli: Added `nomad operator api` command to ease querying Nomad's HTTP API. [[GH-10808](https://github.com/hashicorp/nomad/issues/10808)]
* cli: CSI secrets argument for `volume snapshot list` has been made consistent with `volume snapshot delete` [[GH-12144](https://github.com/hashicorp/nomad/issues/12144)]
* cli: Return a redacted value for mount flags in the `volume status` command, instead of `<none>` [[GH-12150](https://github.com/hashicorp/nomad/issues/12150)]
* cli: `operator debug` command now skips generating pprofs to avoid a panic on Nomad 0.11.2. 0.11.1, and 0.11.0 [[GH-12807](https://github.com/hashicorp/nomad/issues/12807)]
* cli: add `nomad config validate` command to check configuration files without an agent [[GH-9198](https://github.com/hashicorp/nomad/issues/9198)]
* cli: added `-pprof-interval` to `nomad operator debug` command [[GH-11938](https://github.com/hashicorp/nomad/issues/11938)]
* cli: display the Raft version instead of the Serf protocol in the `nomad server members` command [[GH-12317](https://github.com/hashicorp/nomad/issues/12317)]
* cli: rename the `nomad server members` `-detailed` flag to `-verbose` so it matches other commands [[GH-12317](https://github.com/hashicorp/nomad/issues/12317)]
* client: Added `NOMAD_SHORT_ALLOC_ID` allocation env var [[GH-12603](https://github.com/hashicorp/nomad/issues/12603)]
* client: Allow interpolation of the network.dns block [[GH-12021](https://github.com/hashicorp/nomad/issues/12021)]
* client: Download up to 3 artifacts concurrently [[GH-11531](https://github.com/hashicorp/nomad/issues/11531)]
* client: Enable support for cgroups v2 [[GH-12274](https://github.com/hashicorp/nomad/issues/12274)]
* client: fingerprint AWS instance life cycle option [[GH-12371](https://github.com/hashicorp/nomad/issues/12371)]
* client: set NOMAD_CPU_CORES environment variable when reserving cpu cores [[GH-12496](https://github.com/hashicorp/nomad/issues/12496)]
* connect: automatically set alloc_id in envoy_stats_tags configuration [[GH-12543](https://github.com/hashicorp/nomad/issues/12543)]
* connect: bootstrap envoy sidecars using -proxy-for [[GH-12011](https://github.com/hashicorp/nomad/issues/12011)]
* consul/connect: write Envoy bootstrapping information to disk for debugging [[GH-11975](https://github.com/hashicorp/nomad/issues/11975)]
* consul: Added implicit Consul constraint for task groups utilising Consul service and check registrations [[GH-12602](https://github.com/hashicorp/nomad/issues/12602)]
* consul: add go-sockaddr templating support to nomad consul address [[GH-12084](https://github.com/hashicorp/nomad/issues/12084)]
* consul: improve service name validation message to include maximum length requirement [[GH-12012](https://github.com/hashicorp/nomad/issues/12012)]
* core: Enable configuring raft boltdb freelist sync behavior [[GH-12107](https://github.com/hashicorp/nomad/issues/12107)]
* core: The unused protocol_version agent configuration value has been removed. [[GH-11600](https://github.com/hashicorp/nomad/issues/11600)]
* csi: Add pagination parameters to `volume snapshot list` command [[GH-12193](https://github.com/hashicorp/nomad/issues/12193)]
* csi: Added `-secret` and `-parameter` flags to `volume snapshot create` command [[GH-12360](https://github.com/hashicorp/nomad/issues/12360)]
* csi: Added support for storage topology [[GH-12129](https://github.com/hashicorp/nomad/issues/12129)]
* csi: Allow for concurrent plugin allocations [[GH-12078](https://github.com/hashicorp/nomad/issues/12078)]
* csi: Allow volumes to be re-registered to be updated while not in use [[GH-12167](https://github.com/hashicorp/nomad/issues/12167)]
* csi: Display plugin capabilities in `nomad plugin status -verbose` output [[GH-12116](https://github.com/hashicorp/nomad/issues/12116)]
* csi: Respect the verbose flag in the output of `volume status` [[GH-12153](https://github.com/hashicorp/nomad/issues/12153)]
* csi: Sort allocations in `plugin status` output [[GH-12154](https://github.com/hashicorp/nomad/issues/12154)]
* csi: add flag for providing secrets as a set of key/value pairs to delete a volume [[GH-11245](https://github.com/hashicorp/nomad/issues/11245)]
* csi: allow namespace field to be passed in volume spec [[GH-12400](https://github.com/hashicorp/nomad/issues/12400)]
* deps: Update hashicorp/raft-boltdb to v2.2.0 [[GH-12107](https://github.com/hashicorp/nomad/issues/12107)]
* deps: Update serf library to v0.9.7 [[GH-12130](https://github.com/hashicorp/nomad/issues/12130)]
* deps: Updated hashicorp/consul-template to v0.29.0 [[GH-12747](https://github.com/hashicorp/nomad/issues/12747)]
* deps: Updated hashicorp/raft to v1.3.5 [[GH-12079](https://github.com/hashicorp/nomad/issues/12079)]
* deps: Upgrade kr/pty to creack/pty v1.1.5 [[GH-11855](https://github.com/hashicorp/nomad/issues/11855)]
* deps: use gorilla package for gzip http handler [[GH-11843](https://github.com/hashicorp/nomad/issues/11843)]
* drainer: defer draining CSI plugin jobs until system jobs are drained [[GH-12324](https://github.com/hashicorp/nomad/issues/12324)]
* drivers/raw_exec: Add support for cgroups v2 in raw_exec driver [[GH-12419](https://github.com/hashicorp/nomad/issues/12419)]
* drivers: removed support for restoring tasks created before Nomad 0.9 [[GH-12791](https://github.com/hashicorp/nomad/issues/12791)]
* fingerprint: add support for detecting DigitalOcean environment [[GH-12015](https://github.com/hashicorp/nomad/issues/12015)]
* metrics: Emit metrics regarding raft boltdb operations [[GH-12107](https://github.com/hashicorp/nomad/issues/12107)]
* metrics: emit `nomad.vault.token_last_renewal` and `nomad.vault.token_next_renewal` metrics for Vault token renewal information [[GH-12435](https://github.com/hashicorp/nomad/issues/12435)]
* namespaces: Allow adding custom metadata to namespaces. [[GH-12138](https://github.com/hashicorp/nomad/issues/12138)]
* namespaces: Allow enabling/disabling allowed drivers per namespace. [[GH-11807](https://github.com/hashicorp/nomad/issues/11807)]
* raft: The default raft protocol version is now 3. [[GH-11572](https://github.com/hashicorp/nomad/issues/11572)]
* scheduler: Seed node shuffling with the evaluation ID to make the order reproducible [[GH-12008](https://github.com/hashicorp/nomad/issues/12008)]
* scheduler: recover scheduler goroutines on panic [[GH-12009](https://github.com/hashicorp/nomad/issues/12009)]
* server: Transfer Raft leadership in case the Nomad server fails to establish leadership [[GH-12293](https://github.com/hashicorp/nomad/issues/12293)]
* server: store and check previous Raft protocol version to prevent downgrades [[GH-12362](https://github.com/hashicorp/nomad/issues/12362)]
* services: Enable setting arbitrary address on Nomad or Consul service registration [[GH-12720](https://github.com/hashicorp/nomad/issues/12720)]
* template: Upgraded to from consul-template v0.25.2 to v0.28.0 which includes the sprig library of functions and more. [[GH-12312](https://github.com/hashicorp/nomad/issues/12312)]
* ui: added visual indicators for disconnected allocations and client nodes [[GH-12544](https://github.com/hashicorp/nomad/issues/12544)]
* ui: break long service tags into multiple lines [[GH-11995](https://github.com/hashicorp/nomad/issues/11995)]
* ui: change sort-order of evaluations to be reverse-chronological [[GH-12847](https://github.com/hashicorp/nomad/issues/12847)]
* ui: make buttons with confirmation more descriptive of their actions [[GH-12252](https://github.com/hashicorp/nomad/issues/12252)]

DEPRECATIONS:

* Raft protocol version 2 is deprecated and will be removed in Nomad 1.4.0. [[GH-11572](https://github.com/hashicorp/nomad/issues/11572)]

BUG FIXES:

* api: Apply prefix filter when querying CSI volumes in all namespaces [[GH-12184](https://github.com/hashicorp/nomad/issues/12184)]
* cleanup: prevent leaks from time.After [[GH-11983](https://github.com/hashicorp/nomad/issues/11983)]
* client: Fixed a bug that could prevent a preempting alloc from ever starting. [[GH-12779](https://github.com/hashicorp/nomad/issues/12779)]
* client: Fixed a bug where clients that retry blocking queries would not reset the correct blocking duration [[GH-12593](https://github.com/hashicorp/nomad/issues/12593)]
* config: Fixed a bug where the `reservable_cores` setting was not respected [[GH-12044](https://github.com/hashicorp/nomad/issues/12044)]
* core: Fixed auto-promotion of canaries in jobs with at least one task group without canaries. [[GH-11878](https://github.com/hashicorp/nomad/issues/11878)]
* core: prevent malformed plans from crashing leader [[GH-11944](https://github.com/hashicorp/nomad/issues/11944)]
* csi: Fixed a bug where `plugin status` commands could choose the incorrect plugin if a plugin with a name that matched the same prefix existed. [[GH-12194](https://github.com/hashicorp/nomad/issues/12194)]
* csi: Fixed a bug where `volume snapshot list` did not correctly filter by plugin IDs. The `-plugin` parameter is required. [[GH-12197](https://github.com/hashicorp/nomad/issues/12197)]
* csi: Fixed a bug where allocations with volume claims would fail their first placement after a reschedule [[GH-12113](https://github.com/hashicorp/nomad/issues/12113)]
* csi: Fixed a bug where allocations with volume claims would fail to restore after a client restart [[GH-12113](https://github.com/hashicorp/nomad/issues/12113)]
* csi: Fixed a bug where creating snapshots required a plugin ID instead of falling back to the volume's plugin ID [[GH-12195](https://github.com/hashicorp/nomad/issues/12195)]
* csi: Fixed a bug where fields were missing from the Read Volume API response [[GH-12178](https://github.com/hashicorp/nomad/issues/12178)]
* csi: Fixed a bug where garbage collected nodes would block releasing a volume [[GH-12350](https://github.com/hashicorp/nomad/issues/12350)]
* csi: Fixed a bug where per-alloc volumes used the incorrect ID when querying for `alloc status -verbose` [[GH-12573](https://github.com/hashicorp/nomad/issues/12573)]
* csi: Fixed a bug where plugin configuration updates were not considered destructive [[GH-12774](https://github.com/hashicorp/nomad/issues/12774)]
* csi: Fixed a bug where plugins would not restart if they failed any time after a client restart [[GH-12752](https://github.com/hashicorp/nomad/issues/12752)]
* csi: Fixed a bug where plugins written in NodeJS could fail to fingerprint [[GH-12359](https://github.com/hashicorp/nomad/issues/12359)]
* csi: Fixed a bug where purging a job with a missing plugin would fail [[GH-12114](https://github.com/hashicorp/nomad/issues/12114)]
* csi: Fixed a bug where single-use access modes were not enforced during validation [[GH-12337](https://github.com/hashicorp/nomad/issues/12337)]
* csi: Fixed a bug where the maximum number of volume claims was incorrectly enforced when an allocation claims a volume [[GH-12112](https://github.com/hashicorp/nomad/issues/12112)]
* csi: Fixed a bug where the plugin instance manager would not retry the initial gRPC connection to plugins [[GH-12057](https://github.com/hashicorp/nomad/issues/12057)]
* csi: Fixed a bug where the plugin supervisor would not restart the task if it failed to connect to the plugin [[GH-12057](https://github.com/hashicorp/nomad/issues/12057)]
* csi: Fixed a bug where volume snapshot timestamps were always zero values [[GH-12352](https://github.com/hashicorp/nomad/issues/12352)]
* csi: Fixed bug where accessing plugins was subject to a data race [[GH-12553](https://github.com/hashicorp/nomad/issues/12553)]
* csi: fixed a bug where `volume detach`, `volume deregister`, and `volume status` commands did not accept an exact ID if multiple volumes matched the prefix [[GH-12051](https://github.com/hashicorp/nomad/issues/12051)]
* csi: provide `CSI_ENDPOINT` environment variable to plugin tasks [[GH-12050](https://github.com/hashicorp/nomad/issues/12050)]
* jobspec: Fixed a bug where connect sidecar resources were ignored when using HCL1 [[GH-11927](https://github.com/hashicorp/nomad/issues/11927)]
* lifecycle: Fixed a bug where successful poststart tasks were marked as unhealthy [[GH-11945](https://github.com/hashicorp/nomad/issues/11945)]
* recommendations (Enterprise): Fixed a bug where the recommendations list RPC incorrectly forwarded requests to the authoritative region [[GH-12040](https://github.com/hashicorp/nomad/issues/12040)]
* scheduler: fixed a bug where in-place updates on ineligible nodes would be ignored [[GH-12264](https://github.com/hashicorp/nomad/issues/12264)]
* server: Write peers.json file with correct permissions [[GH-12369](https://github.com/hashicorp/nomad/issues/12369)]
* template: Fixed a bug preventing allowing all consul-template functions. [[GH-12312](https://github.com/hashicorp/nomad/issues/12312)]
* template: Fixed a bug where the default `function_denylist` would be appended to a specified list [[GH-12071](https://github.com/hashicorp/nomad/issues/12071)]
* ui: Fix the link target for CSI volumes on the task detail page [[GH-11896](https://github.com/hashicorp/nomad/issues/11896)]
* ui: Fixed a bug where volumes were being incorrectly linked when per_alloc=true [[GH-12713](https://github.com/hashicorp/nomad/issues/12713)]
* ui: fix broken link to task-groups in the Recent Allocations table in the Job Detail overview page. [[GH-12765](https://github.com/hashicorp/nomad/issues/12765)]
* ui: fix the unit for the task row memory usage metric [[GH-11980](https://github.com/hashicorp/nomad/issues/11980)]

## Unsupported Versions

Versions of Nomad before 1.3.0 are no longer supported. See [CHANGELOG-unsupported.md](../CHANGELOG-unsupported.md) for their changelogs.
