# Fixes of further defects found

The defects below were found by checking the symptoms in a public list of
fixes of later HashiCorp releases against Norca. Each one that Norca still
had was fixed from the symptom and from Norca's own code, under the rule
"independent fix from the public issue" of [CLEAN_ROOM.md](CLEAN_ROOM.md).
Each commit of these fixes carries the trailer
`Source-Rule: independent-fix`.

Paths are relative to the `norca` directory. The lab case is a case of the
norca-lab repository.

| Component | Defect | Files changed | Test | Lab case |
| --- | --- | --- | --- | --- |
| client | A damaged allocation entry in the client state made the client panic at restore, and `norca operator client-state` crash on an allocation without task state. | `client/state/restore_check.go`<br>`client/state/db_bolt.go`<br>`client/state/db_badger.go`<br>`command/operator_client_state.go` | `TestStateDB_GetAllAllocations_DamagedEntries` |  |
| cli | `norca job run` exited with an error code when the evaluation was first blocked and the placement then succeeded. | `command/monitor.go` | `TestMonitor_monitorExitCode` |  |
| cli | `norca tls ca create -domain` failed unless other subject flags were also given. | `command/tls_ca_create.go` | `TestCACreateCommand` |  |
| cli | `norca job restart` could crash when the job type was missing from the reply of the server. | `command/job_restart.go` | `TestJobRestartCommand_restartJobType` |  |
| cli | `norca operator debug` ignored the region of the environment (`NORCA_REGION`). | `command/operator_debug.go` | `TestDebug_operatorDebugRegion` |  |
| cli | `norca tls cert create` always added the `<role>.global.norca` name to the certificate, also for another region. | `command/tls_cert_create.go` | `TestTlsCertCreateCommandDefaults_fileCreate` |  |
| cli | The table of `norca var get` showed the modify time as the create time. | `command/var.go` | `TestVar_renderSVAsUiTable_Times` |  |
| cli | A variable item given with a trailing backslash made the CLI panic. | `command/var.go` | `TestVar_KVBuilder_Backslash` |  |
| cli | `norca operator root keyring remove` did not take a key ID prefix. | `command/operator_root_keyring_remove.go` | `TestOperatorRootKeyringRemove_matchRootKeyID` |  |
| cli | `norca plugin status -verbose` listed CSI capabilities the plugin does not support. | `command/plugin_status_csi.go` | `TestPluginStatusCommand_formatCaps` |  |
| cli | `plugin status`, `scaling policy info`, `volume status`, `volume deregister` and `volume detach` failed when the given ID was also a prefix of another ID. | `command/helpers.go`<br>`command/plugin_status_csi.go`<br>`command/scaling_policy_info.go`<br>`command/volume_deregister.go`<br>`command/volume_detach.go` | `Test_pickPrefixMatch` |  |
| cli | `norca volume status` printed the namespace of a volume twice. | `command/volume_status_csi.go` | `TestCSIVolumeStatusCommand_formatBasic_Namespace` |  |
| jobs | The diff of a job sorted list items by name as text, so `Args[10]` came before `Args[2]`. | `norca/structs/diff.go` | `TestFieldDiffs_IndexOrder` |  |
| jobs | An artifact checksum given as `file:<url>` was refused. | `norca/structs/structs.go` | `TestTaskArtifact_Validate_Checksum` |  |
| client | Unchanged devices made the client send node updates, because two equal device attributes never compared equal. | `plugins/shared/structs/attribute.go`<br>`norca/structs/structs.go` | `TestNodeDeviceResource_Equal_AttributeCopies` |  |
| csi | The mount directory of a CSI plugin task was checked as a text prefix: `/csi-data` was refused and `/csi/` accepted as `/csi`. | `norca/structs/structs.go` | `TestTask_Validate_CSIPluginConfig` |  |
| jobs | The diff of a job left out changes of the `expose` block of a Connect proxy. | `norca/structs/diff.go` | `TestConsulProxyDiff_Expose` |  |
| jobs | The diff of a job left out changes of the `migrate` block of a group. | `norca/structs/diff.go` | `TestTaskGroupDiff_Migrate` |  |
| jobs | A constraint target such as `${node.datacenter` or `${attr.}` was accepted and never matched. | `norca/structs/structs.go` | `TestConstraint_Validate_Targets` |  |
| jobs | A negative `resources.cores` was accepted. | `norca/structs/structs.go` | `TestTask_Validate_Resources` |  |
| jobs | A group whose tasks all have a lifecycle hook (no main task) was accepted. | `norca/structs/structs.go` | `TestTaskGroup_Validate` |  |
| scheduler | The resources of a group left out poststart tasks that run beside the main tasks, and reserved cores of different lifecycle stages were not added up, so a node could be overcommitted. | `norca/structs/structs.go` | `TestAllocatedResources_Comparable_Lifecycles` |  |
| jobs | A job submitted again with another token was seen as changed and made a new version. | `norca/structs/structs.go` | `TestJob_SpecChanged` | `further-fixes` |
| scheduler | A node that matched no affinity could rank above a node that matched an affinity with a low weight. | `scheduler/rank.go` | `TestNodeAffinityIterator_NoMatchCounts` |  |
| scheduler | An update of a job with a sticky ephemeral disk placed the allocation on its old node even when that node left the job's node pool. | `scheduler/generic_sched.go` | `TestServiceSched_JobModify_StickyNodePoolChange` |  |
| jobs | A duration attribute set to `null` in an HCL job made the parser panic. | `jobspec2/hcl_conversions.go` | `TestParse_NullDuration` |  |
| api | A `lifecycle` block with only `sidecar` set was dropped before validation. | `api/tasks.go` | `TestTask_Canonicalize_TaskLifecycle` |  |
| jobs | The implied constraints of task services were written into a constraint shared by other tasks. | `norca/job_endpoint_hooks.go` | `Test_jobImpliedConstraints_OwnCopy` |  |
| connect | Upstreams on different unix socket paths were reported as conflicting. | `norca/job_endpoint_hook_connect.go` | `TestJobEndpointConnect_groupConnectUpstreamsValidate` |  |
| connect | A native Connect service without a port was accepted. | `norca/structs/services.go` | `TestService_Validate` |  |
| server | The heartbeat timer of a node that was garbage-collected could make the server panic. | `norca/heartbeat.go` | `TestHeartbeat_InvalidateHeartbeat_GCedNode` |  |
| node pools | A node pool created with its first node did not move the index of the node pool table, so blocking queries missed it. | `norca/state/state_store_node_pools.go` | `TestStateStore_UpsertNode_NodePoolIndex` |  |
| scaling | Writing a scaling event changed the object a state snapshot still held. | `norca/state/state_store.go` | `TestStateStore_UpsertScalingEvent_SnapshotUnchanged` |  |
| server | The submitted source of a job was lost in a Raft snapshot and its restore. | `norca/fsm_job_submission.go`<br>`norca/state/job_submission_snapshot.go`<br>`norca/fsm.go` | `TestFSM_SnapshotRestore_JobSubmissions` |  |
| server | The job garbage collector purged so many jobs in one Raft entry that the entry could grow to megabytes. | `norca/core_sched.go` | `TestCoreScheduler_JobReapBatchSize` |  |
| server | A failed evaluation of a job that was garbage-collected made follow-up evaluations. | `norca/leader.go` | `TestLeader_ReapFailedEval_JobGone` |  |
| keyring | After `norca operator root keyring rotate -full` the old key stayed `rekeying` for good. | `norca/core_sched.go` | `TestCoreScheduler_VariablesRekey_KeyInactive` |  |
| keyring | The follow-up evaluation of a rekey could not be created. | `norca/core_sched.go`<br>`norca/worker.go` | `TestCoreScheduler_RotateVariables_FollowUp` |  |
| keyring | The periodic key rotation never happened, and garbage collection thresholds above 72 hours had no effect, because the time table kept only 72 hours. | `norca/timetable_limit.go`<br>`norca/fsm.go`<br>`norca/server.go` | `TestServer_TimeTableReachesThresholds`<br>`TestGCTimeTableLimit` |  |
| dispatch | A dispatched job and its evaluation were written in two Raft entries, so a dispatch could leave a job without allocations. | `norca/job_endpoint.go` | `TestJobEndpoint_Dispatch_EvalWithJob` |  |
| dispatch | Concurrent dispatch requests with the same idempotency token could create two jobs. | `norca/job_endpoint_dispatch_token.go`<br>`norca/fsm.go`<br>`norca/job_endpoint.go` | `TestFSM_RegisterJob_DispatchTokenTaken` |  |
| deployments | A paused deployment failed when its progress deadline passed, and a resumed deployment kept the old deadline. | `norca/deploymentwatcher/deployment_watcher.go`<br>`norca/state/state_store.go` | `TestDeploymentWatcher_Watch_ProgressDeadline_Paused`<br>`TestStateStore_UpsertDeploymentStatusUpdate_ResumeResetsDeadline` |  |
| csi | Evaluations blocked on a CSI volume stayed blocked when the volume was registered. | `norca/fsm.go` | `TestFSM_CSIVolumeRegister_Unblocks` |  |
| event stream | A client of the event stream that stopped reading kept the handler blocked for good. | `command/agent/event_endpoint.go` | `TestWriteStreamedEvent_StuckClient` |  |
| agent | Logs sent to syslog in JSON format, and `ERROR` lines, got the wrong syslog priority. | `command/agent/syslog.go` | `TestSyslogWrapper_Priorities` |  |
| agent | The node ID in the agent's start banner was not the ID of the running server. | `command/agent/agent.go`<br>`command/agent/command.go` | `TestAgent_ServerNodeID` | `further-fixes` |
| agent | A negative `num_schedulers` was accepted. | `command/agent/agent.go` | `TestAgent_ServerConfig_NumSchedulers` |  |
| auth | An OIDC login failed with a provider that has no user info endpoint. | `norca/acl_endpoint_oidc_userinfo.go`<br>`norca/acl_endpoint.go` | `TestACL_OIDCCompleteAuth_NoUserInfo` |  |
| api | The Go API dropped the disk statistics of the allocation directory from the host stats. | `api/nodes.go` | `TestHostStats_AllocDirStats` |  |
| api | An API client without a region used `global` for direct node connections and their TLS name. | `api/api.go` | `TestClient_getNodeClientImpl_AgentRegion` |  |
| api | The event stream of the Go API kept repeating a decode error and never closed its channel. | `api/event_stream.go` | `TestEvent_Stream_EndsAfterError` |  |
| api | Client allocation endpoints answered 500 for an allocation on an unknown node. | `command/agent/alloc_endpoint.go`<br>`command/agent/fs_endpoint.go` | `TestHTTP_ClientAlloc_UnknownNode` |  |
| api | Paging by create index compared the index as text, so a page could return items again. | `norca/state/paginator/tokenizer.go`<br>`norca/state/paginator/paginator.go` | `TestPaginator_CreateIndexTokens` |  |
| acl | A workload identity could not list or read the ACL policies bound to its job. | `norca/acl_endpoint.go` | `TestACL_Policies_WorkloadIdentity` |  |
| acl | Agent endpoints refused a workload identity token. | `norca/acl.go` | `TestServer_ResolveToken_WorkloadIdentity` |  |
| acl | An ACL policy with an unknown top-level block, or with a block without a label (`agent`, `node`, ...) given twice, was accepted. Labeled blocks with the same label (`namespace "x"`) are still allowed; their rules add up. | `acl/policy.go` | `TestParse_Blocks` | `further-fixes` |
| client | `client.servers` and cloud auto-join refused an IPv6 address without a port. | `client/rpc.go` | `TestResolveServer` |  |
| drivers | The CPU share of a task could fall outside the range the kernel takes, so a very small or very large `resources.cpu` stopped the task from starting. | `plugins/drivers/utils.go`<br>`client/allocrunner/taskrunner/task_runner.go`<br>`drivers/shared/executor/executor_linux.go` | `TestLinuxCPUShares`<br>`TestConfigureCgroups_CPUSharesRange` | `further-fixes` |
| api | A file system stream error without a code was answered with 500, also when permission was denied. | `command/agent/fs_endpoint.go` | `TestStreamErrCoded` |  |
| client | Stopping an allocation whose tasks had all exited still waited for the group `shutdown_delay`. | `client/allocrunner/alloc_runner.go` | `TestAllocRunner_TaskGroup_ShutdownDelay_TasksExited` |  |
| client | A task restart did not wait for the task's `shutdown_delay`. | `client/allocrunner/taskrunner/task_runner.go`<br>`client/allocrunner/taskrunner/lifecycle.go` | `TestTaskRunner_RestartTask_ShutdownDelay` | `further-fixes` |
| client | One failing postrun hook of an allocation stopped the hooks after it. | `client/allocrunner/alloc_runner_hooks.go` | `TestAllocRunner_Postrun_AllHooksRun` |  |
| client | Waiting for a previous allocation on another node retried for good after a final error, such as permission denied. | `client/allocwatcher/alloc_watcher.go` | `TestPrevAlloc_RemotePrevAlloc_FinalError` |  |
| client | A retried RPC shortened the blocking time of the request for later calls. | `client/rpc.go` | `TestClient_RPC_RetryKeepsBlockTime` |  |
| cni | Tasks of a group network without a `dns` block did not get the DNS settings the CNI plugins returned. | `client/allocrunner/taskrunner/task_runner.go`<br>`client/allocrunner/alloc_runner.go` | `TestTaskRunner_BuildTaskConfig_NetworkDNS` |  |
| client | `${node.pool}` was not interpolated in a task. | `client/taskenv/env.go` | `TestEnvironment_Interpolate_NodePool` | `further-fixes` |
| drivers | An `exec` or `java` task run as another user kept `USER`, `LOGNAME` and `HOME` of root. | `drivers/shared/executor/libcontainer_helpers_linux.go` | `TestSetProcessUser_Env` | `further-fixes` |
| client | The resource usage of an allocation kept the last values of tasks that no longer run. | `client/allocrunner/taskrunner/task_runner.go` | `TestTaskRunner_LatestResourceUsage_NotRunning` |  |
| client | A `client.template` block that set some fields lost the defaults of the others, among them the default function denylist. | `client/config/config.go`<br>`command/agent/config.go` | `TestConfig_Merge_ClientTemplatePartial` |  |
| docker | An `image_pull_timeout` above five minutes had no effect. | `drivers/docker/config.go` | `TestConfig_CoordinatorClientNoTimeout` |  |
| drivers | An error a driver plugin sent with its fingerprint was dropped on the way to the client. | `plugins/drivers/server.go`<br>`plugins/drivers/testutils/testing.go` | `TestBaseDriver_Fingerprint_Err` |  |
