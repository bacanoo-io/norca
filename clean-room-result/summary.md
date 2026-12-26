# Clean room similarity audit

| Property | Value |
| --- | --- |
| norca_ref | `feat/batch-round` |
| norca_commit | `265aff7749f79f3b65b7f7356fca57db9790aed5` |
| base_tag | `v1.6.5` |
| bsl_tag | `v1.11.3` |
| bsl_commit | `173ab08a0210789da531847c4ce3c3518f7fb34b` |
| dolos | `2.10.0` |
| sets | `busl,bugfix` |
| threshold | `0.4` |
| date | `2026-12-26T11:09:34Z` |

Only pairs at or above the threshold (0.4) are listed, here and in pairs.csv; the counts cover every pair.

## busl

20898 cross pairs, 106 at or above 0.4; 0 candidates for the auditor: Norca-added files at or above the threshold and above the MPL baseline (the highest similarity of HashiCorp's own MPL files to the same BUSL file).

### Candidates

| Norca file | BUSL file | Similarity | MPL baseline | Character level | Longest fragment | Total overlap |
| --- | --- | --- | --- | --- | --- | --- |
| – | – | – | – | – | – | – |

### Restored MPL files

Not in the v1.6.5 tree, but the MPL anchor (the import's second parent) has the same path, and the Norca file differs from it in at most 10% of the lines once the module path and the Norca header lines are removed. A BUSL file that grew out of the MPL file resembles it; these are not candidates.

| Norca file | Highest BUSL pair | Similarity | Lines | Changed lines |
| --- | --- | --- | --- | --- |
| e2e/rescheduling/rescheduling.go | e2e/rescheduling/rescheduling_test.go | 0.497 | 503 | 9 |

### Other pairs at or above the threshold

Not candidates: HashiCorp's own MPL files of v1.6.5, or Norca files at or below the MPL baseline.

| Norca file | Kind | BUSL file | Similarity | MPL baseline | Character level | Same path |
| --- | --- | --- | --- | --- | --- | --- |
| ui/app/abilities/policy.js | mpl | ui/app/abilities/role.js | 1.000 | 1.000 | – | false |
| ui/tests/pages/variables.js | mpl | ui/tests/pages/access-control.js | 1.000 | 1.000 | – | false |
| ui/mirage/models/job-scale.js | mpl | ui/mirage/models/token.js | 1.000 | 1.000 | – | false |
| ui/mirage/models/task-group-scale.js | mpl | ui/mirage/models/token.js | 0.947 | 1.000 | – | false |
| ui/mirage/models/task-state.js | mpl | ui/mirage/models/token.js | 0.947 | 1.000 | – | false |
| ui/mirage/models/task.js | mpl | ui/mirage/models/token.js | 0.947 | 1.000 | – | false |
| ui/mirage/models/task-group.js | mpl | ui/mirage/models/token.js | 0.857 | 1.000 | – | false |
| ui/app/controllers/access-control/policies/policy.js | mpl | ui/app/controllers/access-control/roles/role.js | 0.832 | 0.832 | – | false |
| ui/mirage/models/evaluation.js | mpl | ui/mirage/models/token.js | 0.824 | 1.000 | – | false |
| ui/tests/pages/settings/tokens.js | mpl | ui/tests/pages/access-control.js | 0.803 | 1.000 | – | false |
| ui/tests/pages/allocations/task/logs.js | mpl | ui/tests/pages/access-control.js | 0.800 | 1.000 | – | false |
| ui/mirage/serializers/token.js | mpl | ui/mirage/serializers/role.js | 0.764 | 0.764 | – | false |
| ui/tests/pages/servers/detail.js | mpl | ui/tests/pages/access-control.js | 0.754 | 1.000 | – | false |
| ui/app/components/forbidden-message.js | mpl | ui/app/components/access-control-subnav.js | 0.750 | 0.750 | – | false |
| ui/tests/pages/backups.js | new | ui/tests/pages/access-control.js | 0.723 | 1.000 | – | false |
| ui/tests/pages/clients/detail.js | mpl | ui/tests/pages/access-control.js | 0.688 | 1.000 | – | false |
| ui/tests/pages/servers/list.js | mpl | ui/tests/pages/access-control.js | 0.677 | 1.000 | – | false |
| ui/tests/pages/components/lifecycle-chart.js | mpl | ui/tests/pages/access-control.js | 0.672 | 1.000 | – | false |
| ui/tests/pages/topology.js | mpl | ui/tests/pages/access-control.js | 0.671 | 1.000 | – | false |
| ui/app/abilities/token.js | mpl | ui/app/abilities/role.js | 0.645 | 1.000 | – | false |
| ui/tests/pages/jobs/run.js | mpl | ui/tests/pages/access-control.js | 0.640 | 1.000 | – | false |
| ui/mirage/models/job.js | mpl | ui/mirage/models/token.js | 0.636 | 1.000 | – | false |
| ui/tests/pages/jobs/job/deployments.js | mpl | ui/tests/pages/access-control.js | 0.624 | 1.000 | – | false |
| ui/tests/pages/components/job-editor.js | mpl | ui/tests/pages/access-control.js | 0.618 | 1.000 | – | false |
| ui/tests/pages/allocations/detail.js | mpl | ui/tests/pages/access-control.js | 0.618 | 1.000 | – | false |
| ui/app/components/policy-editor.js | mpl | ui/app/components/role-editor.js | 0.609 | 0.609 | – | false |
| ui/tests/pages/storage/plugins/detail.js | mpl | ui/tests/pages/access-control.js | 0.600 | 1.000 | – | false |
| ui/mirage/models/storage-controller.js | mpl | ui/mirage/models/token.js | 0.588 | 1.000 | – | false |
| ui/mirage/models/storage-node.js | mpl | ui/mirage/models/token.js | 0.588 | 1.000 | – | false |
| ui/tests/pages/allocations/task/detail.js | mpl | ui/tests/pages/access-control.js | 0.585 | 1.000 | – | false |
| ui/app/routes/access-control/policies/policy.js | mpl | ui/app/routes/access-control/roles/role.js | 0.571 | 0.571 | – | false |
| ui/tests/pages/jobs/job/services.js | mpl | ui/tests/pages/access-control.js | 0.571 | 1.000 | – | false |
| ui/tests/pages/jobs/list.js | mpl | ui/tests/pages/access-control.js | 0.566 | 1.000 | – | false |
| ui/tests/pages/clients/monitor.js | mpl | ui/tests/pages/access-control.js | 0.565 | 1.000 | – | false |
| ui/tests/pages/servers/monitor.js | mpl | ui/tests/pages/access-control.js | 0.565 | 1.000 | – | false |
| ui/mirage/models/csi-volume.js | mpl | ui/mirage/models/token.js | 0.560 | 1.000 | – | false |
| ui/tests/acceptance/token-test.js | mpl | ui/tests/acceptance/roles-test.js | 0.559 | 0.559 | – | false |
| ui/tests/pages/storage/volumes/list.js | mpl | ui/tests/pages/access-control.js | 0.548 | 1.000 | – | false |
| ui/tests/acceptance/objects-test.js | new | ui/tests/acceptance/roles-test.js | 0.543 | 0.559 | – | false |
| ui/tests/pages/components/allocations.js | mpl | ui/tests/pages/access-control.js | 0.534 | 1.000 | – | false |
| ui/tests/pages/allocations/fs.js | mpl | ui/tests/pages/access-control.js | 0.533 | 1.000 | – | false |
| ui/tests/acceptance/rigger-catalog-test.js | new | ui/tests/acceptance/roles-test.js | 0.530 | 0.559 | – | false |
| ui/tests/acceptance/certificates-test.js | new | ui/tests/acceptance/roles-test.js | 0.528 | 0.559 | – | false |
| ui/tests/acceptance/packages-test.js | new | ui/tests/acceptance/roles-test.js | 0.522 | 0.559 | – | false |
| ui/tests/pages/components/topo-viz/node.js | mpl | ui/tests/pages/access-control.js | 0.518 | 1.000 | – | false |
| ui/mirage/serializers/job.js | mpl | ui/mirage/serializers/role.js | 0.516 | 0.764 | – | false |
| ui/mirage/models/csi-volume.js | mpl | ui/tests/pages/access-control.js | 0.516 | 1.000 | – | false |
| ui/tests/pages/storage/plugins/list.js | mpl | ui/tests/pages/access-control.js | 0.515 | 1.000 | – | false |
| ui/tests/pages/jobs/job/definition.js | mpl | ui/tests/pages/access-control.js | 0.514 | 1.000 | – | false |
| ui/tests/acceptance/services-network-test.js | new | ui/tests/acceptance/roles-test.js | 0.507 | 0.559 | – | false |
| ui/tests/acceptance/rigger-stacks-test.js | new | ui/tests/acceptance/roles-test.js | 0.502 | 0.559 | – | false |
| ui/app/components/trigger.hbs | mpl | ui/app/templates/access-control/roles.hbs | 0.500 | 0.500 | – | false |
| ui/mirage/models/allocation.js | mpl | ui/tests/pages/access-control.js | 0.500 | 1.000 | – | false |
| ui/mirage/models/csi-plugin.js | mpl | ui/tests/pages/access-control.js | 0.500 | 1.000 | – | false |
| ui/mirage/models/service-fragment.js | mpl | ui/tests/pages/access-control.js | 0.500 | 1.000 | – | false |
| ui/tests/pages/clients/list.js | mpl | ui/tests/pages/access-control.js | 0.496 | 1.000 | – | false |
| ui/tests/acceptance/object-lifecycle-test.js | new | ui/tests/acceptance/roles-test.js | 0.495 | 0.559 | – | false |
| ui/tests/acceptance/backups-test.js | new | ui/tests/acceptance/roles-test.js | 0.493 | 0.559 | – | false |
| ui/mirage/serializers/deployment.js | mpl | ui/mirage/serializers/role.js | 0.492 | 0.764 | – | false |
| ui/mirage/serializers/job-scale.js | mpl | ui/mirage/serializers/role.js | 0.492 | 0.764 | – | false |
| ui/tests/acceptance/deployments-test.js | new | ui/tests/acceptance/roles-test.js | 0.491 | 0.559 | – | false |
| ui/tests/pages/storage/volumes/detail.js | mpl | ui/tests/pages/access-control.js | 0.486 | 1.000 | – | false |
| ui/tests/acceptance/quotas-test.js | new | ui/tests/acceptance/roles-test.js | 0.486 | 0.559 | – | false |
| ui/tests/acceptance/secrets-test.js | new | ui/tests/acceptance/roles-test.js | 0.486 | 0.559 | – | false |
| ui/app/components/trigger.hbs | mpl | ui/app/templates/access-control/policies.hbs | 0.483 | 0.483 | – | false |
| ui/app/components/trigger.hbs | mpl | ui/app/templates/access-control/tokens.hbs | 0.483 | 0.483 | – | false |
| ui/app/templates/settings.hbs | mpl | ui/app/templates/access-control/roles.hbs | 0.483 | 0.500 | – | false |
| ui/tests/acceptance/endpoints-test.js | new | ui/tests/acceptance/roles-test.js | 0.480 | 0.559 | – | false |
| ui/tests/acceptance/acl-tokens-test.js | new | ui/tests/acceptance/roles-test.js | 0.479 | 0.559 | – | false |
| ui/tests/pages/components/task-groups.js | mpl | ui/tests/pages/access-control.js | 0.475 | 1.000 | – | false |
| ui/app/templates/settings.hbs | mpl | ui/app/templates/access-control/policies.hbs | 0.467 | 0.483 | – | false |
| ui/app/templates/settings.hbs | mpl | ui/app/templates/access-control/tokens.hbs | 0.467 | 0.483 | – | false |
| ui/tests/acceptance/policies-test.js | mpl | ui/tests/acceptance/roles-test.js | 0.467 | 0.559 | – | false |
| ui/mirage/models/job.js | mpl | ui/tests/pages/access-control.js | 0.464 | 1.000 | – | false |
| ui/tests/pages/components/topo-viz.js | mpl | ui/tests/pages/access-control.js | 0.462 | 1.000 | – | false |
| ui/app/components/page-layout.js | mpl | ui/app/components/access-control-subnav.js | 0.462 | 0.750 | – | false |
| ui/app/components/providers/actors-relationships.js | mpl | ui/app/components/access-control-subnav.js | 0.462 | 0.750 | – | false |
| ui/tests/acceptance/variables-test.js | mpl | ui/tests/acceptance/roles-test.js | 0.452 | 0.559 | – | false |
| ui/tests/pages/storage/plugins/plugin/allocations.js | mpl | ui/tests/pages/access-control.js | 0.451 | 1.000 | – | false |
| ui/app/components/job-editor/alert.js | mpl | ui/app/components/access-control-subnav.js | 0.450 | 0.750 | – | false |
| ui/tests/pages/components/alert.js | new | ui/tests/pages/access-control.js | 0.448 | 1.000 | – | false |
| ui/app/components/exec/open-button.js | mpl | ui/app/components/access-control-subnav.js | 0.447 | 0.750 | – | false |
| ui/tests/pages/components/topo-viz/datacenter.js | mpl | ui/tests/pages/access-control.js | 0.444 | 1.000 | – | false |
| ui/tests/pages/jobs/detail.js | mpl | ui/tests/pages/access-control.js | 0.440 | 1.000 | – | false |
| ui/tests/acceptance/scaling-test.js | new | ui/tests/acceptance/roles-test.js | 0.437 | 0.559 | – | false |
| ui/app/routes/access-control/policies/new.js | mpl | ui/app/routes/access-control/tokens/new.js | 0.436 | 0.436 | – | false |
| ui/tests/acceptance/job-approval-gate-test.js | new | ui/tests/acceptance/roles-test.js | 0.432 | 0.559 | – | false |
| ui/app/components/placement-failure.js | mpl | ui/app/abilities/role.js | 0.429 | 1.000 | – | false |
| ui/mirage/models/token.js | new | ui/tests/pages/access-control.js | 0.429 | 1.000 | – | false |
| ui/tests/acceptance/acl-roles-test.js | new | ui/tests/acceptance/roles-test.js | 0.428 | 0.559 | – | false |
| ui/tests/pages/exec.js | mpl | ui/tests/pages/access-control.js | 0.427 | 1.000 | – | false |
| ui/app/routes/access-control/policies/new.js | mpl | ui/app/routes/access-control/roles/new.js | 0.427 | 0.427 | – | false |
| ui/app/controllers/access-control/policies/policy.js | mpl | ui/app/controllers/access-control/tokens/token.js | 0.426 | 0.426 | – | false |
| ui/tests/acceptance/dashboard-test.js | new | ui/tests/acceptance/roles-test.js | 0.426 | 0.559 | – | false |
| ui/tests/acceptance/job-run-test.js | mpl | ui/tests/acceptance/roles-test.js | 0.425 | 0.559 | – | false |
| ui/app/routes/csi/plugins/plugin/index.js | mpl | ui/app/abilities/role.js | 0.422 | 1.000 | – | false |
| client/structs/allochook.go | mpl | testutil/mock_calls.go | 0.420 | 0.420 | – | false |
| ui/tests/pages/jobs/job/versions.js | mpl | ui/tests/pages/access-control.js | 0.418 | 1.000 | – | false |
| nomad/state/state_store_restore_test.go | mpl | nomad/state/iterator_test.go | 0.411 | 0.411 | – | false |
| ui/app/routes/csi/plugins/index.js | mpl | ui/app/abilities/role.js | 0.404 | 1.000 | – | false |
| ui/app/components/providers/actors-relationships.hbs | mpl | ui/app/templates/access-control/roles.hbs | 0.400 | 0.500 | – | false |
| ui/mirage/models/deployment-task-group-summary.js | mpl | ui/mirage/models/token.js | 0.400 | 1.000 | – | false |
| ui/mirage/models/scale-event.js | mpl | ui/mirage/models/token.js | 0.400 | 1.000 | – | false |
| ui/mirage/models/task-event.js | mpl | ui/mirage/models/token.js | 0.400 | 1.000 | – | false |
| ui/mirage/models/task-resources.js | mpl | ui/mirage/models/token.js | 0.400 | 1.000 | – | false |

## bugfix

820519 cross pairs, 40 at or above 0.4.

| Norca commit and file | HashiCorp file | Similarity | Same path | Longest fragment | Total overlap |
| --- | --- | --- | --- | --- | --- |
| b8fd5e0e6895 nomad/structs/structs.generated.go | client/structs/structs.generated.go | 0.639 | false | 221 | 5601 |
| 77aa0af7e00e nomad/structs/structs.generated.go | client/structs/structs.generated.go | 0.627 | false | 119 | 6217 |
| aea038a4f358 nomad/structs/structs.generated.go | client/structs/structs.generated.go | 0.584 | false | 140 | 14858 |
| 112ee67371bc nomad/structs/structs.generated.go | client/structs/structs.generated.go | 0.579 | false | 140 | 6577 |
| aea038a4f358 nomad/structs/structs.generated.go | nomad/structs/structs.generated.go | 0.573 | true | 432 | 236645 |
| abf20de3cbca nomad/structs/structs.generated.go | client/structs/structs.generated.go | 0.547 | false | 40 | 3650 |
| 1ae821d0c226 nomad/structs/structs.generated.go | nomad/structs/structs.generated.go | 0.546 | true | 424 | 223121 |
| 76f935c9b70b nomad/structs/structs.generated.go | nomad/structs/structs.generated.go | 0.542 | true | 352 | 217657 |
| 6cecfcb12bff client/structs/structs.generated.go | client/structs/structs.generated.go | 0.533 | true | 326 | 6376 |
| 32e5db0980b2 nomad/structs/structs.generated.go | client/structs/structs.generated.go | 0.533 | false | 40 | 3504 |
| 76f935c9b70b nomad/structs/structs.generated.go | client/structs/structs.generated.go | 0.527 | false | 106 | 7390 |
| 133d998e9573 nomad/structs/structs.generated.go | client/structs/structs.generated.go | 0.518 | false | 52 | 2789 |
| 2914fa12fb95 nomad/structs/structs.generated.go | client/structs/structs.generated.go | 0.515 | false | 40 | 3024 |
| 112ee67371bc nomad/structs/structs.generated.go | nomad/structs/structs.generated.go | 0.512 | true | 432 | 204418 |
| ba20a5370914 nomad/structs/structs.generated.go | client/structs/structs.generated.go | 0.512 | false | 40 | 4532 |
| 997c99dcd239 nomad/structs/structs.generated.go | client/structs/structs.generated.go | 0.510 | false | 44 | 3529 |
| 1ae821d0c226 nomad/structs/structs.generated.go | client/structs/structs.generated.go | 0.508 | false | 127 | 10609 |
| 77aa0af7e00e nomad/structs/structs.generated.go | nomad/structs/structs.generated.go | 0.507 | true | 361 | 201544 |
| 8dd43588bbb7 nomad/structs/structs.generated.go | client/structs/structs.generated.go | 0.502 | false | 40 | 3599 |
| 6cecfcb12bff client/structs/structs.generated.go | nomad/structs/structs.generated.go | 0.502 | false | 148 | 200508 |
| b8fd5e0e6895 nomad/structs/structs.generated.go | nomad/structs/structs.generated.go | 0.499 | true | 433 | 197866 |
| 50a5c862f5a1 nomad/structs/structs.generated.go | client/structs/structs.generated.go | 0.494 | false | 44 | 3817 |
| aa0b3daec683 client/structs/structs.generated.go | client/structs/structs.generated.go | 0.489 | true | 72 | 2155 |
| 2081803025ed command/var.go | command/var.go | 0.480 | true | 18 | 36 |
| 17fcccaec70d nomad/structs/structs.generated.go | client/structs/structs.generated.go | 0.477 | false | 40 | 2579 |
| 3322c428f533 nomad/structs/structs.generated.go | client/structs/structs.generated.go | 0.475 | false | 40 | 3334 |
| d803ce6443e3 nomad/structs/structs.generated.go | client/structs/structs.generated.go | 0.455 | false | 40 | 3769 |
| 16f9f5914859 nomad/structs/structs.generated.go | client/structs/structs.generated.go | 0.455 | false | 40 | 2616 |
| 50a5c862f5a1 nomad/structs/structs.generated.go | nomad/structs/structs.generated.go | 0.449 | true | 249 | 177713 |
| 33984514ed41 nomad/structs/structs.generated.go | client/structs/structs.generated.go | 0.445 | false | 40 | 2403 |
| 51dca5cb31c8 nomad/structs/structs.generated.go | client/structs/structs.generated.go | 0.432 | false | 44 | 2069 |
| 28d61c6825e5 nomad/structs/structs.generated.go | client/structs/structs.generated.go | 0.431 | false | 40 | 2093 |
| 32e5db0980b2 nomad/structs/structs.generated.go | nomad/structs/structs.generated.go | 0.427 | true | 346 | 168467 |
| d803ce6443e3 nomad/structs/structs.generated.go | nomad/structs/structs.generated.go | 0.421 | true | 163 | 166747 |
| 0a926616752b nomad/structs/structs.generated.go | client/structs/structs.generated.go | 0.418 | false | 40 | 2409 |
| ba20a5370914 nomad/structs/structs.generated.go | nomad/structs/structs.generated.go | 0.411 | true | 338 | 163180 |
| 8dd43588bbb7 nomad/structs/structs.generated.go | nomad/structs/structs.generated.go | 0.410 | true | 346 | 161841 |
| 2914fa12fb95 nomad/structs/structs.generated.go | nomad/structs/structs.generated.go | 0.406 | true | 346 | 160008 |
| 997c99dcd239 nomad/structs/structs.generated.go | nomad/structs/structs.generated.go | 0.404 | true | 338 | 159341 |
| c70006ac1aaf nomad/structs/structs.generated.go | client/structs/structs.generated.go | 0.402 | false | 40 | 2785 |
