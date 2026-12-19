# Clean room similarity audit

| Property | Value |
| --- | --- |
| norca_ref | `main` |
| norca_commit | `e5b97898dc6e7191a3f6e7e222ba683de62dc371` |
| base_tag | `v1.6.5` |
| full_tag | `v2.1.1` |
| full_commit | `d0f21042997689c7690421ede8849be694e2ce46` |
| dolos | `2.10.0` |
| sets | `full` |
| threshold | `0.4` |
| date | `2026-12-19T17:51:40Z` |

Only pairs at or above the threshold (0.4) are listed, here and in pairs.csv; the counts cover every pair.

## full

2008 new Norca files against every file of the BSL release with the same language, whatever its path (Dolos reports pairs of at least 0.2). 3949800 cross pairs, 13023 at or above 0.4; 142 candidates for the auditor: Norca files at or above the threshold and above the MPL baseline of the HashiCorp file (the highest similarity of a v1.6.5 file to it).

### Candidates

| Norca file | Kind | HashiCorp file | Similarity | MPL baseline | Same path | Longest fragment | Total overlap |
| --- | --- | --- | --- | --- | --- | --- | --- |
| nomad/structs/tenants.go | new | scheduler/structs/const.go | 1.000 | 0.658 | false | 13 | 29 |
| nomad/autoscaler/sdk/plugin.go | new | scheduler/structs/const.go | 1.000 | 0.658 | false | 5 | 21 |
| nomad/structs/tenants.go | new | command/agent/sdnotify.go | 1.000 | 0.667 | false | 3 | 18 |
| nomad/autoscaler/sdk/plugin.go | new | command/agent/sdnotify.go | 1.000 | 0.667 | false | 3 | 10 |
| plugins/drivers/fsisolation/fsisolation.go | new | plugins/drivers/fsisolation/isolation.go | 0.842 | 0.333 | false | 16 | 32 |
| nomad/structs/node_scaling.go | new | scheduler/structs/const.go | 0.840 | 0.658 | false | 4 | 21 |
| command/mtls_ca.go | new | command/job_tag_unset.go | 0.799 | 0.755 | false | 40 | 441 |
| ui/tests/integration/components/jobs/service-page-test.js | new | ui/tests/integration/components/job-page/service-test.js | 0.786 | 0.780 | false | 44 | 956 |
| command/network_policy_delete.go | new | command/job_tag_unset.go | 0.767 | 0.755 | false | 21 | 244 |
| command/operator_backup_inspect.go | new | command/job_tag_unset.go | 0.762 | 0.755 | false | 20 | 247 |
| nomad/structs/scaling_status.go | new | client/structs/host_volumes.go | 0.750 | 0.477 | false | 9 | 45 |
| nomad/structs/node_scaling.go | new | command/agent/sdnotify.go | 0.714 | 0.667 | false | 3 | 10 |
| nomad/structs/scaling_status.go | new | nomad/structs/service_identities.go | 0.692 | 0.296 | false | 6 | 18 |
| nomad/release_requires_test.go | new | plugins/device/cmd/example/device_test.go | 0.677 | 0.664 | false | 8 | 113 |
| nomad/structs/rigger_registry.go | new | scheduler/structs/const.go | 0.667 | 0.658 | false | 3 | 18 |
| drivers/exec2/pkg/util/unix_test.go | new | helper/subproc/self_test.go | 0.667 | 0.516 | false | 7 | 14 |
| command/admission_policy_list.go | new | command/queue_status.go | 0.663 | 0.657 | false | 18 | 333 |
| nomad/release_requires_test.go | new | nomad/structs/constraint_test.go | 0.659 | 0.594 | false | 15 | 178 |
| api/secrets_delivery.go | new | client/allocrunner/cni/plugins.go | 0.653 | 0.414 | false | 12 | 62 |
| nomad/autoscaler/plugins/apm/nomadapm/job_test.go | new | nomad/structs/actions_test.go | 0.643 | 0.634 | false | 8 | 396 |
| nomad/release_requires_test.go | new | command/agent/log_levels_test.go | 0.640 | 0.594 | false | 14 | 126 |
| client/allocrunner/network_namespace_test.go | new | command/agent/log_levels_test.go | 0.639 | 0.594 | false | 11 | 101 |
| nomad/structs/autoscaler_usage.go | new | client/structs/host_volumes.go | 0.622 | 0.477 | false | 10 | 56 |
| command/service_intention.go | new | command/job_start.go | 0.621 | 0.610 | false | 22 | 775 |
| api/server_role.go | new | nomad/structs/service_identities.go | 0.619 | 0.296 | false | 5 | 13 |
| command/admission_policy_list.go | new | command/queue_jobs.go | 0.619 | 0.613 | false | 30 | 406 |
| api/server_role.go | new | client/structs/host_volumes.go | 0.618 | 0.477 | false | 7 | 34 |
| command/mtls_ca.go | new | command/volume_claim_delete.go | 0.616 | 0.608 | false | 17 | 351 |
| internal/tstorage/encoding_test.go | new | drivers/docker/util/util_test.go | 0.608 | 0.569 | false | 11 | 192 |
| nomad/structs/tenants.go | new | helper/winsvc/service.go | 0.607 | 0.405 | false | 4 | 17 |
| internal/tstorage/disk_partition_test.go | new | command/agent/log_levels_test.go | 0.603 | 0.594 | false | 8 | 82 |
| command/agent/network_policy_endpoint_test.go | new | command/agent/batch_job_queue_endpoint_test.go | 0.595 | 0.586 | false | 14 | 226 |
| nomad/structs/scaling_decision.go | new | client/structs/host_volumes.go | 0.594 | 0.477 | false | 7 | 38 |
| helper/diskusage/diskusage_other.go | new | helper/funcs_unix.go | 0.588 | 0.300 | false | 5 | 10 |
| drivers/exec2/pkg/util/unix_test.go | new | client/lib/cgroupslib/memory_test.go | 0.583 | 0.444 | false | 7 | 14 |
| nomad/structs/server_role.go | new | client/structs/host_volumes.go | 0.576 | 0.477 | false | 7 | 38 |
| internal/tstorage/fake_partition.go | new | nomad/structs/queue.go | 0.575 | 0.493 | false | 14 | 88 |
| drivers/exec2/pkg/util/io_test.go | new | client/lib/numalib/detect_test.go | 0.569 | 0.455 | false | 5 | 29 |
| nomad/structs/scaling_decision.go | new | nomad/structs/service_identities.go | 0.567 | 0.296 | false | 5 | 17 |
| jobspec/jobspec2_equivalence_test.go | new | nomad/job_endpoint_hook_numa_ce_test.go | 0.563 | 0.480 | false | 8 | 89 |
| drivers/shared/executor/broken_pipe_unix.go | new | helper/subproc/self_test.go | 0.556 | 0.516 | false | 5 | 10 |
| tools/logcheck/cmd/logcheck/main.go | new | helper/subproc/self_test.go | 0.556 | 0.516 | false | 5 | 10 |
| helper/telemetry/validate_test.go | new | nomad/structs/variables_test.go | 0.551 | 0.543 | false | 15 | 1036 |
| drivers/exec2/pkg/util/unix.go | new | helper/winsvc/privileged_windows.go | 0.545 | 0.400 | false | 3 | 6 |
| ui/app/components/ui/column-picker.js | new | ui/app/components/app-breadcrumbs.js | 0.545 | 0.533 | false | 6 | 12 |
| command/service_intention.go | new | command/operator_snapshot_inspect.go | 0.545 | 0.441 | false | 43 | 722 |
| nomad/structs/rigger_stack.go | new | client/structs/host_volumes.go | 0.544 | 0.477 | false | 8 | 62 |
| nomad/structs/node_resync.go | new | client/structs/host_volumes.go | 0.540 | 0.477 | false | 9 | 47 |
| nomad/state/state_store_quota.go | new | nomad/state/state_store_host_volumes.go | 0.539 | 0.539 | false | 27 | 921 |
| nomad/autoscaler/plugins/external/executable_windows.go | new | helper/funcs_windows.go | 0.538 | 0.522 | false | 3 | 14 |
| api/consul_kv.go | new | api/batch_job_queue.go | 0.538 | 0.480 | false | 13 | 135 |
| nomad/structs/csi_usage.go | new | client/structs/host_volumes.go | 0.528 | 0.477 | false | 8 | 47 |
| drivers/shared/executor/broken_pipe_unix.go | new | drivers/shared/executor/procstats/list_windows.go | 0.526 | 0.522 | false | 5 | 10 |
| drivers/shared/executor/broken_pipe_unix.go | new | helper/funcs_windows.go | 0.526 | 0.522 | false | 5 | 10 |
| drivers/shared/executor/broken_pipe_unix.go | new | helper/winsvc/event_logger_nonwindows.go | 0.526 | 0.522 | false | 5 | 10 |
| tools/logcheck/cmd/logcheck/main.go | new | drivers/shared/executor/procstats/list_windows.go | 0.526 | 0.522 | false | 5 | 10 |
| tools/logcheck/cmd/logcheck/main.go | new | helper/funcs_windows.go | 0.526 | 0.522 | false | 5 | 10 |
| tools/logcheck/cmd/logcheck/main.go | new | helper/winsvc/event_logger_nonwindows.go | 0.526 | 0.522 | false | 5 | 10 |
| command/mtls_link_ca.go | new | command/operator_snapshot_inspect.go | 0.524 | 0.441 | false | 29 | 854 |
| command/volume_register_parity_test.go | new | nomad/job_endpoint_hook_numa_ce_test.go | 0.523 | 0.480 | false | 13 | 58 |
| helper/raftbadger/store_test.go | new | helper/raftutil/migrate_test.go | 0.521 | 0.439 | false | 25 | 496 |
| ui/scripts/generate-icons.js | new | ui/testem.js | 0.520 | 0.500 | false | 4 | 106 |
| nomad/structs/certificates_test.go | new | nomad/structs/config/artifact_test.go | 0.511 | 0.487 | false | 19 | 1054 |
| helper/telemetry/config.go | new | nomad/structs/config/reporting.go | 0.505 | 0.480 | false | 16 | 403 |
| nomad/bus_anonymous_inbox_test.go | new | helper/winsvc/windows_service_windows_test.go | 0.504 | 0.463 | false | 11 | 1022 |
| nomad/job_endpoint_hook_vault_namespace_test.go | new | nomad/job_endpoint_hook_vault_ce_test.go | 0.503 | 0.427 | false | 10 | 165 |
| command/secret_engine.go | new | command/operator_snapshot_inspect.go | 0.502 | 0.441 | false | 43 | 864 |
| drivers/exec2/pkg/task/store_test.go | new | nomad/job_endpoint_hook_numa_ce_test.go | 0.500 | 0.480 | false | 8 | 54 |
| command/mtls_link_ca.go | new | command/setup_vault.go | 0.493 | 0.413 | false | 18 | 1245 |
| ui/scripts/generate-icons.js | new | ui/app/utils/wrapped-fetch.js | 0.492 | 0.274 | false | 1 | 94 |
| command/cdc.go | new | command/operator_snapshot_inspect.go | 0.491 | 0.441 | false | 21 | 505 |
| command/agent/mtls_endpoint.go | new | command/agent/job_endpoint_statuses.go | 0.489 | 0.420 | false | 9 | 440 |
| command/certificate_ca.go | new | command/operator_snapshot_inspect.go | 0.488 | 0.441 | false | 13 | 386 |
| command/deployment_run_test.go | new | command/node_identity_get_test.go | 0.487 | 0.419 | false | 16 | 208 |
| nomad/structs/metrics_store.go | new | client/structs/host_volumes.go | 0.484 | 0.477 | false | 7 | 75 |
| nomad/rigger_rpc_codec.go | new | nomad/queues/queue/workload.go | 0.483 | 0.374 | false | 4 | 218 |
| api/rigger_info.go | new | client/structs/host_volumes.go | 0.482 | 0.477 | false | 7 | 41 |
| nomad/structs/autoscaler_usage.go | new | nomad/structs/service_identities.go | 0.482 | 0.296 | false | 5 | 27 |
| command/agent/http_h2_test.go | new | helper/winsvc/windows_service_windows_test.go | 0.482 | 0.463 | false | 11 | 974 |
| nomad/structs/secret_engine.go | new | nomad/structs/host_volumes.go | 0.482 | 0.430 | false | 16 | 558 |
| nomad/event_endpoint_variables_test.go | new | helper/winsvc/windows_service_windows_test.go | 0.482 | 0.463 | false | 11 | 1081 |
| api/operator_seal.go | new | api/batch_job_queue.go | 0.481 | 0.480 | false | 11 | 161 |
| nomad/backup_full_restore_clients_test.go | new | helper/winsvc/windows_service_windows_test.go | 0.480 | 0.463 | false | 11 | 1219 |
| helper/users/dynamic/dynamic_test.go | new | helper/users/dynamic/pool_test.go | 0.479 | 0.438 | false | 23 | 271 |
| drivers/shared/executor/broken_pipe_unix.go | new | client/lib/cgroupslib/memory_test.go | 0.476 | 0.444 | false | 5 | 10 |
| tools/logcheck/cmd/logcheck/main.go | new | client/lib/cgroupslib/memory_test.go | 0.476 | 0.444 | false | 5 | 10 |
| command/certificate.go | new | command/operator_autopilot_health.go | 0.475 | 0.425 | false | 30 | 432 |
| command/agent/certificate_endpoint.go | new | command/agent/job_endpoint_statuses.go | 0.475 | 0.420 | false | 9 | 253 |
| helper/diskusage/diskusage_test.go | new | helper/escapingfs/copydir_test.go | 0.474 | 0.387 | false | 18 | 100 |
| command/mtls_ca.go | new | command/operator_snapshot_inspect.go | 0.473 | 0.441 | false | 21 | 384 |
| command/object_kind.go | new | command/operator_snapshot_inspect.go | 0.471 | 0.441 | false | 22 | 779 |
| command/service_intention.go | new | command/operator_autopilot_health.go | 0.470 | 0.425 | false | 30 | 609 |
| helper/raftutil/copy_test.go | new | helper/raftutil/migrate_test.go | 0.469 | 0.439 | false | 12 | 275 |
| command/operator_backup_restore_bootstrap.go | new | command/windows_service_install.go | 0.468 | 0.419 | false | 15 | 709 |
| command/agent/rigger_install_test.go | new | e2e/consulcompat/shared_run_test.go | 0.467 | 0.455 | false | 12 | 762 |
| command/mtls_ca.go | new | command/operator_autopilot_health.go | 0.466 | 0.425 | false | 18 | 365 |
| command/operator_metrics_store.go | new | command/operator_snapshot_inspect.go | 0.463 | 0.441 | false | 21 | 369 |
| command/mtls_link_ca.go | new | command/operator_autopilot_health.go | 0.463 | 0.425 | false | 20 | 741 |
| command/object_kind_ecosystem.go | new | command/operator_snapshot_inspect.go | 0.462 | 0.441 | false | 22 | 434 |
| command/certificate.go | new | command/operator_snapshot_inspect.go | 0.462 | 0.441 | false | 29 | 433 |
| command/secret_engine.go | new | command/windows_service_install.go | 0.461 | 0.419 | false | 18 | 896 |
| command/mtls_link_ca.go | new | command/windows_service_install.go | 0.460 | 0.419 | false | 14 | 851 |
| tools/logcheck/analyzer_test.go | new | client/lib/idset/idset_test.go | 0.455 | 0.429 | false | 18 | 91 |
| nomad/structs/backup.go | new | nomad/structs/host_volumes.go | 0.454 | 0.430 | false | 21 | 574 |
| command/operator_consul_kv_test.go | new | command/node_identity_get_test.go | 0.451 | 0.419 | false | 12 | 192 |
| command/object.go | new | command/operator_snapshot_inspect.go | 0.451 | 0.441 | false | 20 | 812 |
| command/operator_bus_status_test.go | new | command/node_identity_get_test.go | 0.450 | 0.419 | false | 10 | 162 |
| nomad/autoscaler/sdk/plugin.go | new | helper/winsvc/service.go | 0.450 | 0.405 | false | 4 | 9 |
| command/secret_engine.go | new | command/operator_autopilot_health.go | 0.449 | 0.425 | false | 19 | 761 |
| command/mtls_link_ca.go | new | command/var_lock.go | 0.449 | 0.371 | false | 12 | 822 |
| nomad/rigger_rpc_codec.go | new | nomad/queues/mocks/mocks.go | 0.449 | 0.368 | false | 5 | 297 |
| command/secret_engine.go | new | command/setup_vault.go | 0.448 | 0.413 | false | 20 | 1173 |
| command/operator_backup_restore_bootstrap.go | new | command/setup_vault.go | 0.447 | 0.413 | false | 13 | 977 |
| command/operator_bus_status.go | new | command/operator_snapshot_inspect.go | 0.446 | 0.441 | false | 21 | 382 |
| command/mtls_roots.go | new | command/operator_snapshot_inspect.go | 0.444 | 0.441 | false | 14 | 296 |
| command/service_intention.go | new | command/setup_vault.go | 0.443 | 0.413 | false | 28 | 983 |
| internal/tstorage/wal.go | new | nomad/leader_ce.go | 0.443 | 0.435 | false | 5 | 31 |
| client/allocrunner/checks_hook_thresholds_test.go | new | helper/safemath/safemath_test.go | 0.441 | 0.370 | false | 12 | 64 |
| drivers/shared/executor/broken_pipe_unix.go | new | drivers/shared/capabilities/defaults_windows.go | 0.435 | 0.370 | false | 5 | 10 |
| tools/logcheck/cmd/logcheck/main.go | new | drivers/shared/capabilities/defaults_windows.go | 0.435 | 0.370 | false | 5 | 10 |
| command/object.go | new | command/setup_vault.go | 0.434 | 0.413 | false | 22 | 1169 |
| command/certificate_ca.go | new | command/operator_autopilot_health.go | 0.431 | 0.425 | false | 20 | 329 |
| command/cdc.go | new | command/operator_autopilot_health.go | 0.430 | 0.425 | false | 17 | 430 |
| acl/review_fixes_test.go | new | nomad/lock/ttl_test.go | 0.428 | 0.289 | false | 6 | 227 |
| command/mtls_link_ca.go | new | command/setup_consul.go | 0.427 | 0.376 | false | 18 | 1077 |
| command/admission_policy_variable_test.go | new | command/node_identity_get_test.go | 0.426 | 0.419 | false | 13 | 196 |
| command/object_kind.go | new | command/setup_vault.go | 0.426 | 0.413 | false | 20 | 1085 |
| command/secret_engine.go | new | command/var_lock.go | 0.425 | 0.371 | false | 17 | 819 |
| drivers/exec2/pkg/util/io_test.go | new | lib/lang/stack_test.go | 0.424 | 0.416 | false | 4 | 36 |
| nomad/bus/config_test.go | new | lib/lang/stack_test.go | 0.421 | 0.416 | false | 7 | 56 |
| command/object.go | new | command/windows_service_install.go | 0.420 | 0.419 | false | 18 | 850 |
| internal/tstorage/wal.go | new | client/lib/proclib/testing.go | 0.419 | 0.348 | false | 12 | 44 |
| nomad/structs/csi_usage.go | new | nomad/structs/service_identities.go | 0.418 | 0.296 | false | 5 | 23 |
| nomad/structs/backup.go | new | nomad/structs/deployment.go | 0.417 | 0.352 | false | 24 | 450 |
| command/service_intention.go | new | command/var_lock.go | 0.417 | 0.371 | false | 15 | 636 |
| nomad/objectgc_server_test.go | new | nomad/structs/cpucompat_default_test.go | 0.416 | 0.353 | false | 8 | 47 |
| nomad/check_roles_test.go | new | nomad/locks_test.go | 0.414 | 0.401 | false | 14 | 361 |
| nomad/autoscaler/plugins/strategy/targetvalue/validate.go | new | client/lib/fifo/mkfifoat.go | 0.413 | 0.315 | false | 7 | 57 |
| nomad/job_endpoint_hook_alloc_affinity_test.go | new | nomad/locks_test.go | 0.408 | 0.401 | false | 13 | 313 |
| nomad/structs/server_role.go | new | nomad/structs/service_identities.go | 0.406 | 0.296 | false | 5 | 13 |
| nomad/fsm_quota_test.go | new | nomad/queues/runner/runner_test.go | 0.405 | 0.356 | false | 12 | 663 |
| command/secret_engine.go | new | command/setup_consul.go | 0.400 | 0.376 | false | 18 | 1048 |

### Other pairs at or above the threshold

Not candidates: HashiCorp's own MPL code resembles the HashiCorp file at least as much. The 50 highest; pairs.csv has all of them.

| Norca file | Kind | HashiCorp file | Similarity | MPL baseline | Same path |
| --- | --- | --- | --- | --- | --- |
| command/mtls.go | new | command/job_periodic.go | 1.000 | 1.000 | false |
| command/mtls.go | new | command/job_tag.go | 1.000 | 1.000 | false |
| command/mtls.go | new | command/node_intro.go | 1.000 | 1.000 | false |
| command/mtls.go | new | command/operator_autopilot.go | 1.000 | 1.000 | false |
| command/mtls.go | new | command/volume_snapshot.go | 1.000 | 1.000 | false |
| command/operator_bus.go | new | command/job_periodic.go | 1.000 | 1.000 | false |
| command/operator_bus.go | new | command/job_tag.go | 1.000 | 1.000 | false |
| command/operator_bus.go | new | command/node_intro.go | 1.000 | 1.000 | false |
| command/operator_bus.go | new | command/operator_autopilot.go | 1.000 | 1.000 | false |
| command/operator_bus.go | new | command/volume_snapshot.go | 1.000 | 1.000 | false |
| nomad/autoscaler/plugins/external/executable_unix.go | new | helper/pluginutils/loader/filter_unix.go | 1.000 | 1.000 | false |
| helper/telemetry/names.go | new | client/allocrunner/taskrunner/sched_hook.go | 1.000 | 1.000 | false |
| helper/telemetry/names.go | new | client/config/config_linux.go | 1.000 | 1.000 | false |
| helper/telemetry/names.go | new | plugins/device/versions.go | 1.000 | 1.000 | false |
| helper/telemetry/names.go | new | plugins/drivers/versions.go | 1.000 | 1.000 | false |
| ui/app/models/deployment-gate.js | new | ui/app/models/lifecycle.js | 1.000 | 1.000 | false |
| ui/tests/pages/components/alert.js | new | ui/tests/pages/components/notification.js | 1.000 | 1.000 | false |
| ui/app/routes/jobs/job/events.js | new | ui/app/routes/variables/variable/edit.js | 1.000 | 1.000 | false |
| ui/app/routes/jobs/job/placement.js | new | ui/app/routes/variables/variable/edit.js | 1.000 | 1.000 | false |
| ui/app/serializers/group-scaling.js | new | ui/app/serializers/node-event.js | 1.000 | 1.000 | false |
| ui/app/routes/certificates.js | new | ui/app/controllers/administration/sentinel-policies.js | 1.000 | 1.000 | false |
| ui/app/routes/certificates.js | new | ui/app/controllers/allocations/allocation/fs-root.js | 1.000 | 1.000 | false |
| ui/app/routes/certificates.js | new | ui/app/controllers/allocations/allocation/task/fs-root.js | 1.000 | 1.000 | false |
| ui/app/routes/certificates.js | new | ui/app/controllers/jobs.js | 1.000 | 1.000 | false |
| ui/app/routes/certificates.js | new | ui/app/controllers/jobs/job/dispatch.js | 1.000 | 1.000 | false |
| ui/app/routes/certificates.js | new | ui/app/controllers/jobs/job/services.js | 1.000 | 1.000 | false |
| ui/app/routes/certificates.js | new | ui/app/routes/jobs/job/services/index.js | 1.000 | 1.000 | false |
| ui/app/routes/endpoints.js | new | ui/app/controllers/administration/sentinel-policies.js | 1.000 | 1.000 | false |
| ui/app/routes/endpoints.js | new | ui/app/controllers/allocations/allocation/fs-root.js | 1.000 | 1.000 | false |
| ui/app/routes/endpoints.js | new | ui/app/controllers/allocations/allocation/task/fs-root.js | 1.000 | 1.000 | false |
| ui/app/routes/endpoints.js | new | ui/app/controllers/jobs.js | 1.000 | 1.000 | false |
| ui/app/routes/endpoints.js | new | ui/app/controllers/jobs/job/dispatch.js | 1.000 | 1.000 | false |
| ui/app/routes/endpoints.js | new | ui/app/controllers/jobs/job/services.js | 1.000 | 1.000 | false |
| ui/app/routes/endpoints.js | new | ui/app/routes/jobs/job/services/index.js | 1.000 | 1.000 | false |
| command/deployment_run.go | new | command/deployment_unblock.go | 0.967 | 1.000 | false |
| command/admission_policy_list.go | new | command/node_pool_list.go | 0.957 | 0.990 | false |
| command/deployment_run.go | new | command/deployment_resume.go | 0.954 | 1.000 | false |
| command/deployment_run.go | new | command/deployment_fail.go | 0.950 | 1.000 | false |
| ui/app/models/deployment-gate.js | new | ui/app/models/node-event.js | 0.949 | 1.000 | false |
| ui/tests/pages/components/switch.js | new | ui/tests/pages/components/two-step-button.js | 0.943 | 1.000 | false |
| ui/app/models/job-gate.js | new | ui/app/models/lifecycle.js | 0.923 | 1.000 | false |
| ui/tests/integration/components/jobs/task-groups-table-test.js | new | ui/tests/integration/components/job-page/parts/task-groups-test.js | 0.918 | 0.926 | false |
| ui/tests/pages/backups.js | new | ui/tests/pages/settings/tokens.js | 0.917 | 1.000 | false |
| ui/tests/pages/components/switch.js | new | ui/tests/pages/components/toggle.js | 0.909 | 1.000 | false |
| command/mtls.go | new | command/acl.go | 0.906 | 1.000 | false |
| command/mtls.go | new | command/alloc.go | 0.906 | 1.000 | false |
| command/mtls.go | new | command/config.go | 0.906 | 1.000 | false |
| command/mtls.go | new | command/deployment.go | 0.906 | 1.000 | false |
| command/mtls.go | new | command/eval.go | 0.906 | 1.000 | false |
| command/mtls.go | new | command/node_identity.go | 0.906 | 1.000 | false |

## fullmod

The lines Norca added to 1301 changed files (35026 lines; module path and Norca header lines aside) against the lines HashiCorp added to the same file between the base tag and the BSL release, character by character. 104 files the BSL release no longer has at their path were compared with its files of the same name. Only the pairs of a file with its own HashiCorp file count: 1658 cross pairs, 7 at or above 0.4; 3 candidates for the auditor (at or above the threshold with a common fragment of at least 10 k-grams). 4 pairs at or above the threshold share only shorter fragments (an import line, a brace): pairs.csv lists them.

| Norca file (added lines) | HashiCorp file (added lines) | Similarity | Same path | Longest fragment | Total overlap |
| --- | --- | --- | --- | --- | --- |
| api/deployments_test.go | api/deployments_test.go | 0.878 | true | 36 | 72 |
| nomad/structs/config/tls_test.go | nomad/structs/config/tls_test.go | 0.466 | true | 26 | 88 |
| ui/tests/integration/components/task-log-test.js | ui/tests/integration/components/task-log-test.js | 0.412 | true | 23 | 310 |
