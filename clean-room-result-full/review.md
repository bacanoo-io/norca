# Review of the full run of 2026-12-19

The run of `summary.md` and `pairs.csv`: Norca `e5b97898d` (main), base v1.6.5,
BSL release v2.1.1 (`d0f210429`), Dolos 2.10.0, threshold 0.4, `-Sets full`.
The review of the previous full run (2026-11-11, Norca `7b6609684`) is this
file as of commit `1f8a3ccb7`.

**Result: 145 candidates (142 `full`, 3 `fullmod`).**

- **83 were candidates in the run of 2026-11-11** and keep the verdicts of its
  review. They include the 3 `fullmod` candidates, mechanical edits of
  imported lines. 29 candidates of that run are no longer candidates.
- **62 are new**, from Norca work since 2026-11-11:
  - 35 are let go by the auditor's rule (below);
  - 27, in 18 files, are open for a later review.

## The rule for new candidates (the auditor, 2026-12-19)

A new candidate is let go when one of these holds:

- its similarity is at most 0.01 above its MPL baseline (`summary.md`);
- its longest common fragment is shorter than 10 k-grams.

In both cases the pair is no closer than the MPL baseline the audit reports,
or the common part is a few tokens of boilerplate (a build tag, a package
clause, an import block).

The 35 pairs let go include the 6 pairs of
`drivers/shared/executor/broken_pipe_unix.go`. That is a 20-line build-tag
file that ignores `SIGPIPE`; the auditor kept it as it is.

## Rewritten before they reached `main`

During the work of `FURTHER_FIXES.md`, the similarity audit of the working
clone flagged files that were then rewritten with another structure before
the work was merged. None of their earlier forms is in the history of `main`:

- `nomad/job_endpoint_dispatch_token_test.go`;
- `client/allocdir/secret_dir_linux_test.go`;
- `drivers/shared/executor/oom_score_linux_test.go`;
- the `UnmountVolume` and `ExpandVolume` signatures of
  `client/pluginmanager/csimanager/interface.go`, which now take request
  structs.

Two files that were already on `main` were rewritten in a new commit
(`000a8e5e4`):
- `nomad/job_endpoint_register_request_test.go`;
- the lines Norca added to `nomad/client_fs_endpoint_test.go`.

Neither is a candidate any more.

## Open: 27 pairs in 18 files

Most are CLI commands (`Help`, `Synopsis`, the flag set, `Run`) and test
files built on a common shape. They wait for the auditor's review.

| Norca file | Paired file | Similarity | MPL baseline | Longest fragment |
| --- | --- | --- | --- | --- |
| `api/consul_kv.go` | `api/batch_job_queue.go` | 0.538 | 0.480 | 13 |
| `client/allocrunner/network_namespace_test.go` | `command/agent/log_levels_test.go` | 0.639 | 0.594 | 11 |
| `command/agent/rigger_install_test.go` | `e2e/consulcompat/shared_run_test.go` | 0.467 | 0.455 | 12 |
| `command/cdc.go` | `command/operator_snapshot_inspect.go` | 0.491 | 0.441 | 21 |
| `command/certificate.go` | `command/operator_autopilot_health.go` | 0.475 | 0.425 | 30 |
| `command/certificate.go` | `command/operator_snapshot_inspect.go` | 0.462 | 0.441 | 29 |
| `command/certificate_ca.go` | `command/operator_snapshot_inspect.go` | 0.488 | 0.441 | 13 |
| `command/mtls_ca.go` | `command/job_tag_unset.go` | 0.799 | 0.755 | 40 |
| `command/mtls_ca.go` | `command/operator_autopilot_health.go` | 0.466 | 0.425 | 18 |
| `command/mtls_ca.go` | `command/operator_snapshot_inspect.go` | 0.473 | 0.441 | 21 |
| `command/mtls_link_ca.go` | `command/operator_autopilot_health.go` | 0.463 | 0.425 | 20 |
| `command/mtls_link_ca.go` | `command/operator_snapshot_inspect.go` | 0.524 | 0.441 | 29 |
| `command/mtls_link_ca.go` | `command/setup_consul.go` | 0.427 | 0.376 | 18 |
| `command/mtls_link_ca.go` | `command/setup_vault.go` | 0.493 | 0.413 | 18 |
| `command/mtls_link_ca.go` | `command/var_lock.go` | 0.449 | 0.371 | 12 |
| `command/mtls_link_ca.go` | `command/windows_service_install.go` | 0.460 | 0.419 | 14 |
| `command/volume_register_parity_test.go` | `nomad/job_endpoint_hook_numa_ce_test.go` | 0.522 | 0.480 | 13 |
| `helper/raftutil/copy_test.go` | `helper/raftutil/migrate_test.go` | 0.469 | 0.439 | 12 |
| `helper/telemetry/config.go` | `nomad/structs/config/reporting.go` | 0.505 | 0.480 | 16 |
| `nomad/backup_full_restore_clients_test.go` | `helper/winsvc/windows_service_windows_test.go` | 0.480 | 0.463 | 11 |
| `nomad/bus_anonymous_inbox_test.go` | `helper/winsvc/windows_service_windows_test.go` | 0.504 | 0.463 | 11 |
| `nomad/fsm_quota_test.go` | `nomad/queues/runner/runner_test.go` | 0.405 | 0.356 | 12 |
| `nomad/release_requires_test.go` | `command/agent/log_levels_test.go` | 0.640 | 0.594 | 14 |
| `nomad/release_requires_test.go` | `nomad/structs/constraint_test.go` | 0.659 | 0.594 | 15 |
| `nomad/structs/certificates_test.go` | `nomad/structs/config/artifact_test.go` | 0.511 | 0.487 | 19 |
| `nomad/structs/tenants.go` | `scheduler/structs/const.go` | 1.000 | 0.658 | 13 |
| `tools/logcheck/analyzer_test.go` | `client/lib/idset/idset_test.go` | 0.455 | 0.429 | 18 |
