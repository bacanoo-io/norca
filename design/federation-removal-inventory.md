<!--
SPDX-FileCopyrightText: 2026 Norca contributors
SPDX-License-Identifier: MPL-2.0
-->

# Federation removal: inventory

Written 2026-12-13 from the main checkouts. It went with `federation-removal-plan.md`, which was removed when the work was done.
Line numbers are those of the main checkouts on that day and drift as the work goes on: trust the symbol names.

Baseline of each repo, the commit before its first federation commit: norca `0abb950e8^` (F1a, 2026-12-10),
norca-deployer `b246411^`, norca-registry `1bace58^`, norca-lab `e1dcc6a^`, norca-doc `b31924c^`.

**Out of scope, stays** (this was so on 2026-12-13; what connected regions here was removed too, on 2026-12-14 and 15, see
[raft-topology-and-cross-region.md](raft-topology-and-cross-region.md)): the Nomad-style multi-region code (`mtls_ca.go` federate, `mtls.federation`,
`authoritative_region`, ACL replication, the `job_endpoint_single_region_test` "federation" helper,
`example/04-multi-region`, the UI `federated-list` and the dashboard "federation" strip of 2026-12-04, Nomad
text in the CHANGELOGs, the Consul WAN text, Serf WAN).

## 1. norca

### 1(a) Whole files and directories to delete

- `norca/norca/norca/`: `federation.go`, `federation_endpoint.go`, `federation_events.go`, `federation_health.go`,
  `federation_pins.go`, `federation_prune.go`, `federation_streams.go`; tests `federation_test.go`,
  `federation_endpoint_test.go`, `federation_events_test.go`, `federation_health_test.go`,
  `federation_kinds_test.go`, `federation_mirror_test.go`, `federation_origin_test.go`, `federation_pins_test.go`,
  `federation_prune_test.go`, `federation_store_test.go`, `federation_streams_test.go`, `federation_tls_test.go`,
  `namespace_endpoint_federation_test.go`, `node_pool_endpoint_federation_test.go`,
  `release_apply_federation_test.go`, `rigger_operation_federation_test.go`.
- `norca/norca/norca/stream/topics_federation.go` and its test.
- `norca/norca/norca/structs/federation.go` and its test; `structs/config/federation.go` and its test.
- `norca/norca/norca/bus/`: `federation.go`, `federation_link.go`, tests `federation_test.go`,
  `federation_link_test.go`, `federation_helpers_test.go`; `snapshot.go` and `snapshot_test.go` (the F1c
  carry-over: `CarryOverAccount` refuses any account but FEDERATION); `testing.go` (`TestPublish`, used only by
  `federation_mirror_test.go`).
- `bus/auth_test.go`: cut `TestAuth_FederationRefusalLogged`, `TestAuth_FederationRefusalLogCapped`,
  `TestAuth_FederationAccountPinned`; keep `TestAuth_GrantShape` without its federation cases.
- `norca/acl/federation.go` and test; `norca/api/federation.go` and test;
  `norca/command/agent/federation_endpoint.go` and test, `config_federation_test.go`.
- `rigger/federation.go` (`FederationCheck`, `FederationKinds`, `CheckFederationStack`,
  `StackPlan.CheckFederation`) and `federation_test.go`; `rigger/apply_federation_test.go`; `rigger/fedpackage/`;
  `rigger/cli/norcaapi/federation.go` (`FederationFields`) and test.
- **Kept by ruling R2:** `rigger/vendor.go`, `vendor_test.go` (vendoring stays and gets a command).
- `design/`: `final-regional-deployment.md` and the F1d, F2, F3, F4 plans. The user deletes them (R9).

### 1(b) Shared files with federation-only parts (norca)

**Agent `norca/command/agent`:**
- `agent.go`: the `validateFederation` call, `conf.Federation = ...Copy()`.
- `config.go`: `ServerConfig.Federation`, its Copy and Merge. Keep `Ports.BusLeafNode` (the CDC port, older).
- `config_bus.go`: `FederationMaxBytes` and its merge, the `federation bool` parameter of `toServerConfig` and
  `cfg.Federation`, the parse, the comments that name the federation.
- `config_norca_blocks.go`: the `s.Federation != nil` argument, the call, `validateFederation`.
- `config_parse.go`: `UnusedKeys` of `server.federation`.
- `http.go`: the five `/v1/federation/*` routes and `federationPackagePath`.
- `release_endpoint.go`: `Federation` and `PruneGuarded` of the HTTP body.
- Tests: `rigger_endpoint_test.go` (`federationRunStack`, `TestHTTP_RiggerStackFederationRun`, `...TakesOver`,
  `federationNamespacesStack`, `...HeldRerun`), `rigger_stack_test.go` (Unowned and fedrun fixtures),
  `rigger_refused_test.go` (comment).

**CLI:** `norca/command/operator_bus_status.go` "Federation Links" output and
`TestFormatBusStatus_FederationLinks`. There is no `norca federation` command.

**ACL:** `acl/acl.go` field `federation` and its merge; `acl/policy.go` `Federation *FederationPolicy`,
isEmpty, validation.

**API module `norca/api`:**
- `event_stream.go`: `TopicFederation`.
- `operator_bus.go`: `Domain`, `FederationLinks`, type `BusFederationLink`, `BusJetStream.Account`, comments.
- `releases.go`: `ReleaseResourceRef.Held/HeldReason`; `ReleaseApplyRequest.Federation/PruneGuarded`;
  change `Unowned/Held/HeldReason`.
- `rigger.go`: `RiggerResourceChange.Unowned/Held/HeldReason`. Keep the new `Namespace` field.
- `rigger_stack.go`: request `Federation`, `PruneGuarded`, `FederationObject`; the `Held/Holding` comments;
  operation spec fields; operation release `Held/Holds`. Delete `rigger_stack_test.go`
  (`TestRiggerOperationRelease_Holds`).

**Server `norca/norca/norca`:**
- `server.go`: fields `federation`, `busFedTrust`, `federationPins`, `federationPromotionHook`,
  `federationConn`, `federationPublish`; their `NewServer` init; `reloadFederation` in `Reload`; the
  registration `NewFederationEndpoint`; the Serf tag `bus_leaf`.
- `config.go`: `Federation`, `Federation{Reconcile,Prune,Remote}Interval`, `federationLoopsOff`,
  `federationPromotionHook`, `federationPublishIsLeader`, `federationPublishStep`, the Copy line.
- `leader.go`: `go s.federationLeader(stopCh)`.
- `bus_server.go`:
  - `busLeafTag`;
  - `JetStreamDomain = bus.FederationDomain(region)`, `cfg.Federation`, `FederationRegions`;
  - `busFedTrust`, `federationRemoteLoop`, `federationConn.close()`;
  - `reloadFederationTrust` in `reloadBusTLS`;
  - the `busFederationGrant` branch, `signalFederationRemote`.
  - **Coupling:** the route verifier calls `federationServerName`. Inline `"server."+region+".norca"` before
    deleting `federation.go`.
  - The `busPeerVerifier`/`verifyBusPeer` refactor is neutral; keep it.
- `bus_kv.go`:
  - cut `busFederationCarriedOverMarker`;
  - cut the federation half of `busCarryOverLoop` (`fedDone`, `fedFailure`, the `carryOverFederation` call);
  - cut `carryOverFederation`, `federationAsideStore`, `federationCarryPending`;
  - **keep** `repeatedFailure`/`failureClass` (the Consul KV carry-over uses them), and the loop must still
    end when the KV carry-over is done.
- `bus_events.go`: `busConnectFunc`, `busRetryLoopConn`, `withBusJetStreamConn` exist only to pass
  `ConnectFederation`. Revert them.
- `bus_redact.go`: the `TopicFederation` branch of `busEventUnique`. Keep the `JobVersionUpdated` branch.
- `bus_admin_events.go`: `{TopicFederation, AllowFederationRead}`. `consul_kv_events.go`: `TopicFederation` in
  `leaderEventTopics`. `audit.go`: `"Federation.Publish"` audit params. `cdc_leaf.go`: the refusal "leaf
  listener runs only for the federation". `testing.go`: `|| config.Federation != nil` in the port grab.
- `namespace_endpoint.go`, `node_pool_endpoint.go`: the `federationConfig()` branches ("regional mode").
  **Keep the node-pool bug fixes** of the same commit: the swapped `hasNonTerminal/hasNodes` returns and the
  missing `err` check.
- `release_apply.go` (+418 lines). Every hold path is gated on `in.federation`. Cut:
  - `releaseOp.holdGuarded/held`, `applyInput.federation/pruneGuarded`;
  - `unownedResources`, `unownedName`, `pruneGuardedOnlyFederation` and the hold reasons;
  - `releaseRefGuarded`, the NodeGroup shrink check, `hold`, `quotaOfHeldNamespace`, `withHeld`;
  - the federation request without resources, the unowned conflict, "keep held", the plan marks, `planHeld`,
    the holds in execute and in `deleteResources`, the `held` "being written by".
  - Keep `adopt`/`takeOwnership` of another release (older).
- `release_drift.go`: the skip of held refs. `release_endpoint.go`: the federation request checks.
  `release_resources.go`: the `held` hook. `object_delete_dependents.go`: `objectDeletionStopsWork` (its only
  caller is `releaseRefGuarded`).
- `rigger_host.go`: `riggerHosts.federation/pruneGuarded`, the interface asserts, `releaseGateAndHeld` (back to
  `releaseGateState`), `Forget` (`host.ReleaseForgetter`).
- `rigger_install.go`: the `riggerServerEngine(h *riggerHosts, ...)` refactor is neutral; keep it.
- `rigger_operation.go` (+251 lines). Cut:
  - `RiggerStackRequest.Federation/PruneGuarded/FederationObject`, `federationStackName/Namespace`, the
    `StackPlan` federation part;
  - in `riggerStack`, `checkFederationRun` in place of the region check. Restore a region check, but see R4 of
    the plan: `WithRegion` stays and is used for every run;
  - `planHeldRemovals`, `riggerStepHeld`, `checkFederationRequest`, `checkFederationRun`,
    `checkFederationPlan`, the apply re-check, the `Held` step;
  - `ApplyOptions{Federation, PruneGuarded}`, `DestroyStackWith` (back to `DestroyStack`), the `Held/Holds`
    outcomes;
  - the `keepLast` pin (`isPinnedFederationApply`).
- `rigger_operation_kinds.go`: schema keys, spec fields, release `Held/Holds`.
- `structs/release.go`: `ReleaseResourceRef.Held/HeldReason`, `ReleaseApplyRequest.Federation/PruneGuarded`,
  `ReleaseChange.Unowned/Held/HeldReason`.
- `structs/bus.go`: `BusStatus.Domain`, `FederationLinks`, `BusFederationLink`, `BusJetStream.Account`. Keep
  `BusAssetToken` and `BusReportedSubject*`.
- `structs/event_topics.go`: `TopicFederation`, its two types, `FederationEvent`.
- `structs/structs.generated.go`: regenerate with codecgen v1.1.5.

**Bus package:**
- `account.go`: the FEDERATION and FEDLINK accounts of `accountConfig`, `StoreReaderFederationUser` and the
  second store-reader account, `newAccounts(c)`.
- `auth.go`:
  - cut `KindFederation`, the `internalFedToken` case of `grantOf`, `ErrFederationLinkRefused`,
    `federationRefusal*`, the federation branch of `logRefusal`, `federationRefusalWarn`,
    `internalFederationName`, the FEDLINK/FEDERATION cases of `grantShapeError`;
  - **keep** the `onReloadPath`/`recheck`/`connectCredentials`/`grantOf` refactor (a general reload fix).
- `config.go`:
  - cut `Federation`, `FederationMaxBytes`, `FederationRegions`, `JetStreamDomain`, their default, Copy and
    Validate;
  - cut `PlannedStorage`'s federation part, `FederationBytes`, `DefaultFederationMaxBytes`;
  - `leafListener()` goes back to `LeafNodes.Enabled`.
- `server.go`: fields `internalFedToken`, `fedRemote`, `refusal*`; their `New` part; `JetStreamDomain`;
  `federationRemotes()`; the log text; `ConnectFederation`. The `SetRoutes` remote clone may stay.
- `status.go`: `FederationLinks`, `Domain`, `Account`, the leaf count that excludes FEDLINK.
- `store.go`: keep the `openStore` extraction; `storeReaderConfig` loses its FEDERATION account.
- `trust.go`: comment. Tests: `config_test.go` (`TestConfig_FederationBudget`, the Domain assertion),
  `account_test.go`. Keep `TestBus_ReloadWhileClientsConnect` and `TestBus_ReloadKeepsConnectionBeforeConnect`,
  adjusted.

**Server tests:** `bus_server_test.go` (`enableFederation`, `TestBusServer_LeafTag`), `bus_kv_test.go`
(`TestServer_FederationCarryPending`; keep `TestRepeatedFailure_Level` and `TestFailureClass`),
`cdc_leaf_test.go` (`TestCDCLeaf_AttachWithDomain` asserts `fed-global`: adjust to no domain;
`TestCDCLeaf_RefusedWhenLeafNodesOff`), `release_drift_test.go` (`TestRelease_DriftOfHeldResources`),
`audit_test.go` (`"Federation": &Federation{}`), `bus_admin_events_test.go`.

**Rigger `rigger/`:**
- `apply.go` (+398 lines). Cut:
  - `ApplyOptions.Federation/PruneGuarded`, `ReleaseOutcome.Held/Holds` and `hold()`;
  - the hold in `installRelease`;
  - `removal`, `ErrNoForget`, the federation branch of `pruneRelease`, `removeGuarded`, `releaseGone`,
    `removalPlan`, `PlanHeldRemovals`, `onlyHeldAs`;
  - `DestroyOptions`, `DestroyStackWith`, the federation branch of `destroyStack`.
- `stack.go`:
  - cut `ReleasePlan.Held/Holding`, `unownedResources` and the "resources no release owns" `TakesOver` text,
    the Unowned/Held plumbing of `planRelease`;
  - **keep** `NamedRegion()`, `Dir()`, `RegionFiles()` (R4), `loadedStack`; `TakesOver`/`takenFrom` predate.
- `rigger.go`: **keep** `WithRegion` and `Engine.region` (R4).
- `internal/lang/stack.go`: **keep** `HostRegion`, `RegionsDir`, the `regions/` and `vendor/` entries of
  `stackDirs` (R2, R4); reword their comments ("configuration package" goes).
- `internal/eval/stack.go` (HostRegion fallback), `internal/evalwire/protocol.go` (`StackRequest.HostRegion`),
  `childeval.go` (HostRegion pass-through): **keep** (R4).
- `stackfiles.go`: the archive of `regions/` and the local dirs: keep.
- `host/host.go`, `host/release.go`: cut `Revision.Held`, `ApplyRequest.Federation/PruneGuarded`,
  `Change.Unowned/Held/HeldReason`, `ReleaseForgetter`.
- `sign/sign.go`: cut `lineageKey`, `lineageStatement`, `ForLineage`, `signStatement`, `VerifyStatement`,
  `ValidLineage`, `Lineages`, the `accept` hook of `verify`. Keep `Statement`, `Sign`, `Verify`. Tests:
  `TestVerifyStatement`, `TestVerifyStatement_PlainStatement`, `TestLineage_OnlyAnID`.
- `cli/norcaapi/releases.go`: cut `HeldOf` and its uses, the `Unowned`/`Held` mapping, `Federation/PruneGuarded`
  of `applyRequest`. Check that the `ch.Owner == ""` condition and the `moduleRef` Signatures are general
  before cutting them. Tests: `TestFederation_MappedBothWays`, `TestHeld_Mapped`.
- `cli/command/stack.go`: the held change text, the `holds` lines of `writePlan`, the held outcome. Keep the
  `planAction` refactor.
- Tests: `apply_test.go` (`TestApplyStack_FederationKeepsHoldingRelease`, `...HoldingRelease`); `stack_test.go`
  (`TestStackPlan_TakesOverUnowned`, `TestPlanHeldRemovals`; keep and reword
  `TestStack_DigestCoversRegionValues`, `TestStack_RegionFiles`, `TestStack_RegionOfTheEngine`).

### 1(c) Kept although federation touched it (norca)

- **Held deletions, PruneGuarded, unowned take-over:** unreachable without `Federation`, so they go (R1).
- **Kept:**
  - the bus reload recheck;
  - `repeatedFailure`/`failureClass`;
  - the node-pool fixes;
  - the `childeval.go` `context.AfterFunc` fix (`2a80358c2`);
  - local parts (`parts.go`, `parsePart`, `checkOwnModules`, `isLocalSource`, `parts_local_test.go`, the
    local-part files of `evalwire/tree.go`);
  - `structs.BusAssetToken`, `bus.TelemetrySubjects`, `api.RiggerResourceChange.Namespace`;
  - the hcl/go-cty forks (`ed7c99d5f`) in norca.

### 1(d) Design docs to reword (mine to edit, the user commits)

- `design/README.md` (row 01b).
- `embedded-nats-system-bus.md`: "gateways dropped in favour of the FEDERATION leaf tree".
- `raft-topology-and-cross-region.md`, `core-operators-plan.md`, `single-region-jobs-approval-gate.md`,
  `dynamic-application-autoscaling-app-metrics-plan.md`.
- `patent-review-2026-11-26.md`: section 12 and table rows 1, 4-6, 9.
- `rigger/design/rigger-design.md` (a repo file; the worker edits it): the layout (`FederationFieldChecker`,
  `fedpackage/`), the host table row, the API sample, the `regions/` dir, the phase bullet "Configuration
  packages". Vendoring stays.

### 1(e) CI, (f) dependencies (norca)

- No federation-specific CI step on main.
- No external module came with the federation; `rigger/sign` and `rigger/cli/norcaapi` are general.

## 2. norca-deployer

### 2(a) Whole files and directories to delete

- `cmd/norca-federation/`, `internal/federation/`, `internal/fedverify/`.
- `internal/gitops/federation.go` and test; `internal/operator/federation_source.go` and test;
  `internal/engine/federation.go` and test; `pkg/plan/federation.go` and test.
- `examples/federation/`, `examples/federation_test.go`, `THIRD_PARTY_NOTICES-norca-federation.md`.
- `internal/engine/testdata/generator/{no,older}-federation-{server,client}.hcl`, unless the old-mode golden
  tests still use them.

### 2(b) Shared files with federation-only parts (deployer)

- **`pkg/plan/types.go`:**
  - cut `verifyHostnameWritten`;
  - cut the federation keys `Origin`, `Regions`, `Labels`, `Weight`, `AllowedKinds`, `CIDRs`, `TrustedKeys`,
    `ApplyMode`, `Adopt`, `BindingWithoutKeys`;
  - cut `GitOpsBinding.Federation`, `GitOpsFederation`, `IsFederation()`;
  - restore `authoritative_region` without `omitempty`.
- **`pkg/plan`, other files:**
  - `gitops.go`: the `IsFederation` branch and `validateFederationBinding`; keep `validateMode`.
  - `bus.go`: `LeafNodeListener` back to `Bus.LeafNodes`; its callers are `libvirt.go`, `network.go`,
    `generator.go`.
  - `loader.go`: the security key probe; the regional `verify_server_hostname`;
    `defaultManagementTokenOutput` back to `StateDirName+"/management-token"`; `federationWarnings`.
  - `validate.go`: `!p.FederationMode()`, `validateRegionalFederation`.
  - `rigger.go`: `riggerStackLacks`.
  - `SecretTokenItem` is used by `internal/operator/prepare.go`: move it back to `operator` (`a106ac8`).
- **`cmd/norca-deployer`:**
  - `apply.go`, `validate.go`: `FederationDirectoryWarnings`.
  - `plan.go`: `printFederationBinding`.
  - `gitops.go`: the federation rows of `writeStatusRows`, `--prune-guarded` of sync and destroy,
    `writeDestroyHeld`.
  - `gitops_object.go`: the federation source of `bindingObject.binding`, `pruneGuarded` of sync, the
    federation destroy. Keep `gitops destroy --object`.
  - Tests: `gitops_destroy_object_test.go` (split), `gitops_object_test.go`, `gitops_test.go`, `plan_test.go`.
- **`internal/gitops`:**
  - `reconciler.go`: `SetFederationVerifier`, `RunRequest.PruneGuarded` and its fields, the bound handling of
    `ScheduleRequest`, the federation branches of `ReconcileBinding`, `federationHead` of `PollOnce`,
    `stackKey`.
  - `status.go`:
    - cut the `BindingStatus` fields `LastAppliedDigest/Object/Lineage`, `Older`, `OlderCommit`?, `PlannedObject`,
      `SyncRequestCommit`, `SyncRequestOlderCommit`, `PruneGuardedRequest*`, `RequestEnded`, `Waits`,
      `WaitSince`;
    - cut `Waiting`, `unboundRevision`, `revisionOfObject`, `plannedForPointer`, `endedBeforeThePlan`,
      `boundRequest`, `forPackage`, `allowsOlder`, `settleRequests`, the prune-guarded part of `withdraw*`,
      the bound `takeRequest`, the federation branches of `Succeeded`/`Failed`;
    - **check `OlderCommit`/`OlderAllowed` before cutting:** if a Git binding uses them, they are general and
      stay.
  - `stack.go`: the federation fields of `Result`; `StackRun`/`stackRequest` `Federation`, `PruneGuarded`,
    `FederationObject`; `case IsFederation`; `newSync`; the held outcomes; `ended`, `reportPlan`, `holds`,
    `heldChanges`, `onlyHeld`, `takesOverText`, `takeOverRefused`.
  - `drift.go`: the federation part of `DestroyStacks`. `source.go`: the federation case.
  - Tests: `reconciler_test.go` (largely federation), `additions_test.go`, `fake_test.go`, `stack_test.go`.
  - **Keep** the general pending sync-request mechanism (`ScheduleRequest`, `syncRequestPending`,
    `syncRequestServed`, `ab60c54`).
- **`internal/operator`:**
  - `spec.go`: `BindingSpec.Federation`, `PruneGuardedRequest`, `FederationSpec`, `checkFederation` and its
    `riggersign.ParsePublicKey` import, the `GitOpsBinding` part.
  - `controller.go`: the federation source and the federation parts of the prune-guarded flow.
  - `status.go`: the federation fields.
  - `kind/binding.kind.hcl`: the rule "exactly one of repository, published, federation" becomes two sources.
  - `kind/binding.schema.json`: `spec.federation`, `prune_guarded_request`, the federation status fields. Keep
    `syncRequestPending`/`syncRequestServed`.
  - Tests: `controller_test.go`, `spec_test.go`, `status_test.go`.
- **`internal/engine`:**
  - `runner.go`: the `postClusterSteps` federation steps (`checkFederationBindingLeft`,
    `applyFederationBinding`, `deployFederationBinding`); the `FederationMode()` guards (back to
    `plan.Federation != nil` for the old mTLS federation block, if it still exists); the help text.
  - `generator.go`: `!FederationMode()`, `writeFederation`, `hclList`, `LeafNodeListener`.
  - `firewall.go`: `FederationCIDRs`; keep the `firewallSpec` refactor.
  - `postcluster.go`: `regionMarker` is harmless; keep it.
  - `internal/platform/firewall/firewall.go`: `Spec.FederationCIDRs`, `federationRules`, the Ports entry, and
    its test.
- **Other:**
  - `internal/tree/importer_storage.go`: the scheduler switches are never written, with a warning. Keep (R7).
  - `Makefile`: the norca-federation builds and notices line.
  - `.github/workflows/ci.yml`: the norca-federation notices step.
  - `README.md`: the example row, the management-token-<region> text.

### 2(d) Docs (deployer)

- `doc/multi-region.md`: "Regional mode" and "The norca-federation program".
- `doc/gitops-operator.md`, `doc/gitops.md`, `doc/configuration.md`, `doc/security.md`,
  `doc/how-apply-works.md`, `doc/secrets-and-policies.md`, `doc/workbook.md`: their federation parts.
- `CHANGELOG.md` Unreleased: the federation entries.

### 2(f) Dependencies (deployer)

- The deployer imports Rigger only for the federation. Drop from `go.mod`:
  - the `require`s of `norca/rigger` and `rigger/cli`;
  - the indirect `norca/jobspec2` and `helper/*`;
  - the `replace (...)` block to `../norca/...`;
  - the hcl/go-cty fork replace (`b246411`), if nothing else needs it.
- Run `go mod tidy`, then regenerate `THIRD_PARTY_NOTICES.md` and `THIRD_PARTY_NOTICES-norca-gitops.md`.

## 3. norca-registry (`modules/norca-gitops`)

- `binding.kind.hcl` (the `spec.federation` schema, the three-source rule, `prune_guarded_request`, the status
  fields). Re-copy it from the deployer after its edit.
- `gitops.acl.hcl`: the `dynamic "federation"` read rule and its comment.
- `README.md`: the federation paragraphs. `tests/norca-gitops.riggertest.hcl`.
- `metadata.hcl`: 0.3.0. The root `README.md`.
- 0.2.0 is signed and indexed, and it also restored the `awaiting-approval` and `rejected` notification
  events: publish 0.3.0, do not revert. The user tags and signs it.

## 4. norca-doc

- **Delete:** `content/docs/federation/` (10 pages) and `content/docs/deployer/examples/federation.md`.
- **Edit:**
  - `content/docs/_index.md` (card), `features/_index.md` (row);
  - `deployer/multi-region.md`, `deployer/configuration.md`, `deployer/security.md`,
    `deployer/examples/_index.md`, `deployer/_index.md`, `deployer/how-apply-works.md`,
    `deployer/secrets-and-policies.md` (synced from the deployer);
  - `api/events.md` (Federation topic), `api/rigger-stacks.md` ("A federation run"), `api/releases.md` (Held,
    Federation, PruneGuarded);
  - `commands/rigger/stack.md`, `other-specifications/acl-policy.md` (Federation rules);
  - `gitops/operator.md`, `gitops/status-and-lifecycle.md`, `gitops/platform-workbook.md`;
  - `rigger/norca-registry.md` (norca-gitops 0.2.0 text).
- `scripts/sync-deployer-docs.py`: the federation example.

## 5. norca-lab

- **Delete:** `cases/federation/`, `labctl/federation.go`, `labctl/federation_test.go`.
- **Edit:**
  - `labctl/main.go`: the `-set` flag and `parseSets` (keep them if general), the `federationCA`/
    `federationKey` template funcs, the `federation-*` token skip, the verify cases;
  - `labctl/main_test.go`;
  - `run-tests.ps1`: the help, the ValidateSet and default Cases, `New-FederationStacks`, the norca-gitops copy
    condition, the case block;
  - `README.md`.
- The `multiregion` case is the old mode; keep it.

## Risky coupling

1. **Route verifier:** it calls `federationServerName`; inline it first.
2. **JetStream domain:** `fed-<region>` is set on every server. Removing it changes `BusStatus.Domain` and
   `TestCDCLeaf_AttachWithDomain` (R5).
3. **Bus auth:** cut only the federation token, `KindFederation` and the FEDLINK/FEDERATION shape cases.
4. **Consul KV carry-over:** it shares `busCarryOverLoop` and `repeatedFailure`.
5. **Release apply:** the release apply and rigger apply holds are interleaved with the general adopt and
   take-over code (~400 lines each).
6. **Codec:** regenerate `structs.generated.go`.
7. **Deployer gitops:** federation is woven through `RunRequest`, `BindingStatus`, the Binding kind schema and
   the norca-registry copy of the kind. They change together; the pending-request mechanism stays.
8. **norca-gitops 0.2.0:** already signed and indexed, so a new version.
9. **Rigger:** `regions/`, `vendor/`, `parts/`, `HostRegion`, `WithRegion` and local parts all stay (R2, R3,
   R4).
10. **Other designs:** they point at the final-regional spec and need rewording, not just link removal.
