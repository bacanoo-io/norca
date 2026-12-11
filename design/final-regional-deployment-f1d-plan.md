<!--
SPDX-FileCopyrightText: 2026 Norca contributors
SPDX-License-Identifier: MPL-2.0
-->

# Final-Regional Deployment F1d Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** The federation links carry only what each pair of regions needs:
- Leaf links bind the account `FEDLINK`, which has no JetStream.
- Mirrors follow per-pair durables `FEDM_<src>_<dst>` on per-pair delivery subjects. The source owns the durables and keeps them in step with the region list.
- The API calls cross the links as service imports, so their answers return on `_R_` subjects.

This closes the three known limits of §3.2: the reply-subject write, the consumers in another region, and the deliveries and replies through the hub. R1 stays a known limit (U2).

The durables can't lose a message the source still keeps, and they can't make the mirror skip one. A durable that makes no progress is reported once, and never deleted.

**Architecture:**
- **One subject list.** `FederationLinkPlan` lists every subject a link carries, per ordered pair of regions (source, destination) and per stream the source can hold: the packages, the config, its capacity, its registry. The hub's grant for a peer and the exports, imports and mappings of `FEDERATION` and `FEDLINK` are all built from that one list (C4).
- **No origin dependence.** The list depends only on the region list, never on the origin, so an origin move changes no account and no grant.
- **Durables.** The Raft leader of a region makes the durables on every stream the region is the source of, one per other listed region (C2). It owns their configuration: it updates what NATS can update, and deletes and re-creates the rest (C13).
- **Mirror position.** A mirror's position comes from the mirror itself (C11). The leader resets the durable to 1 before it creates the mirror. It resets the durable to the mirror's own last sequence + 1 whenever the mirror reports an error. NATS stores a mirror by source sequence, so a repeat stores nothing.
- **Health checks.** The leader watches its mirrors (`Mirror.Error`, lag) and its durables (pending, ack floor). It logs a warning once per change of state (C12, C14).
- **Region-list changes.** The bus applies a region-list change as an options reload with the new accounts, and the Norca server then revalidates the links (C6).

**Tech Stack:** Go module `github.com/bacanoo-io/norca/norca` (`norca/`), embedded nats-server v2.15.3 and nats.go v1.55.0 (`jetstream` package), `shoenig/test/must`.

**Spec:** `design/final-regional-deployment.md`: §3.2 ("Known limits, hardened in phase F1d"), §3.3, §3.4 and the F1d row of §10, as amended by ruling U1.
- **U1:** durable sourcing (`StreamSource.Consumer`, nats-server 2.14+) replaces the spec's "`CONSUMER.CREATE` exported as a service + `External.DeliverPrefix`". This plan argues from the amended text.
- **Rulings and spike:** the rulings U1-U2 and C1-C16 are in `.superpowers/f1d-spike/rulings.md` of the worktree. The spike, in the same folder, holds the measured behaviour, S1-S10 and R1-R3: `spike-report.md` and `spike_f1d_test.go.txt`.
- **Before every task:** read the rulings (including "User-reported durable problems" and "The user's durable checklist"), §3.2 and the spike report.
- **NATS references:** file:line references are in `github.com/nats-io/nats-server/v2@v2.15.3/server/` of the module cache. nats.go ones are in `github.com/nats-io/nats.go@v1.55.0/jetstream/`.

## Global Constraints

- **Go skills:** load `cc-skills-golang:golang-how-to` first, then the skills it names: testing, error handling, concurrency for the loops, code style. Load `nats` for every task.
- **Commits:**
  - Commit with `git commit -s`; the commit-msg hook adds the sign-off.
  - The message says what changed and why. A fix names the failing check and its cause.
  - The message ends with a `Manually reviewed: <what you checked>` line and `Co-Authored-By: Claude Opus 5.5 <noreply@anthropic.com>`.
  - Write the message to a file and use `-F`.
- **Staging:** stage files by path, never `git add -A` or `git add .`. The `design/` folder is the user's to commit.
- **Files:** write files with Write/Edit, never heredocs.
- **Wording:** no mention of patents, legal reasons or "clean room" in code, comments, tests or commits. Code comments never point to design documents; they state the rule itself.
- **Docs:** doc comments only. norca-doc waits for F5.
- **Events:** F1d changes no state-store object and adds no event topic. Durables, mirrors, health states and account reloads live in the bus, which emits no events (as in F1).
- **Codec:** no struct with codec tags changes, so `structs.generated.go` is not regenerated. If a task does change one, regenerate it in the container.
- **Tests:**
  - **Package `bus` link tests** use no TLS and run on Windows, from `E:/orchestrate/wt/norca-fed-f1d/norca`: `go test ./norca/bus/ -run '<re>' -count=1 -timeout <t>`.
  - **Package `norca` federation tests** (TLS) and every `-race` run go through the Linux container: `DT_CPUS=8 DT_BUILD=0 bash "$TEMP/dt.sh" E:/orchestrate/wt/norca-fed-f1d go test [-race] ./norca/<pkg>/ -run '<re>' -count=1 -timeout <t>`.
  - Every run line has `-run` and `-timeout`.
  - Lab VMs and containers together use at most 24 vCPU.
  - There is no `make` in Git Bash. Before the push, run `go vet ./...`, `gofmt -l .` and `golangci-lint run ./...` from `norca/`.
- **Timing:**
  - A mirror with a durable sends `CONSUMER.RESET` and waits 5 s, not 30 s (`srcDurableConsumerWaitTime`, `stream.go:3823`), then backs off. After a timeout it subscribes to the deliver subject and retries as soon as a delivery arrives (`stream.go:4036-4062, 4300-4321`).
  - A permission violation on a leaf delays its re-dial by 30 s (`leafnode.go:49, 53`).
  - Tests that wait across a link change use `waitFederation`, which waits 3 minutes.
  - Three-region tests are not `ci.Parallel`.
- **Branch:** `feat/federation-f1d` in the worktree `E:/orchestrate/wt/norca-fed-f1d`, already made from `main`. Push the branch only; never push or merge `main`.

### Exact values

These come from U1, C1, C3, C8, C11, C13, C15 and the spike.

**Account `FEDLINK`** (`FederationLinkAccountName`):
- It has no JetStream. It is declared in `accountConfig` beside `NORCA` and `FEDERATION`, always.
- Both ends of every federation leaf link bind to it: the spoke's remote `LocalAccount`, and the hub's grant `Account`.
- Its configured mappings are exactly `"$JS.fed-<own>.API.CONSUMER.>": "$JS.API.CONSUMER.>"` and `"$JS.fed-<own>.API.STREAM.>": "$JS.API.STREAM.>"`.
- A leaf connect adds the whole mapping table (`leafnode.go:2253`, `jetstream_api.go:391-400`). The seven other entries are unused.

**Source streams:** `OBJ_fed-packages`, `KV_fed-config`, `FED_CAPACITY_<r>` and `FED_REGISTRY_<r>` keep `Retention: LimitsPolicy`, so several consumers are allowed and none removes a message (C13). The registry has the capacity shape (C8).

**Durable** on the source stream `<stream>` of `<src>` for `<dst>` (`FederationDurableConfig`). The values are the same for all four stream kinds.

| Field | Value | Reason |
| --- | --- | --- |
| `Durable` | `FEDM_<src>_<dst>` | C1: one name per pair. |
| `DeliverSubject` | `_NORCA_FEDD.<src>.<dst>.<stream>` | C1: one delivery subject per pair. |
| `DeliverPolicy` | `DeliverAllPolicy` | C11. A reset to any sequence is allowed with it (`consumer.go:2966-3040`). `DeliverNew` and `DeliverLast` are never used. |
| `AckPolicy` | `AckFlowControlPolicy` | A mirror's durable needs it (`stream.go:4142-4144`). |
| `FlowControl` | `true` | The policy needs it. |
| `Heartbeat` | `1s` | The policy needs it. |
| `AckWait` | `0` | The only allowed value (see below). |
| `MaxDeliver` | `-1` | With a limit, a delivery the mirror can't store would be given up, and the mirror would fill the gap with skip markers (C15). |
| `MaxAckPending` | `1000` | Explicit, see below. |
| `Replicas` | `0` | The stream's replicas: R3 in a clustered region. |
| Filter, `OptStartSeq`, `InactiveThreshold`, `BackOff` | none | |

**How `AckFlowControl` meets `AckWait`** (C15):
- **What the server enforces** (`consumer.go:787-810`): a push consumer with flow control, `Heartbeat` 1 s, `MaxAckPending > 0`, `AckWait == 0` and no `BackOff`, and `MaxDeliver <= 0`.
- **Defaults:** the server sets `FlowControl` and `Heartbeat` itself (`consumer.go:726-729`). It fills `AckWait` in only for `AckExplicit` and `AckAll` (`consumer.go:679-681`).
- **No ack timer:** the ack floor moves only when a flow-control answer carries the mirror's last consumer and stream sequence (`processFlowControl`, `consumer.go:6078-6118`).
- **When the consumer asks for an answer:**
  - when half its byte window is used, or `len(pending) >= MaxAckPending` (`consumer.go:6060-6070`);
  - on an idle heartbeat while messages are pending (`consumer.go:5821-5823`).
- **Hence no time-based redelivery:** a message goes out again only after a reset. The mirror's own setup sends an empty reset, which goes back to the ack floor (`stream.go:4012-4014`, `consumer.go:4776-4786`); the reconcile's reset (C11) is the other source. "AckWait too low" can't happen.
- **What `MaxAckPending` bounds:** the deliveries between two answers. A lost answer stalls the consumer, and the mirror then sets `Mirror.Error` "stalled on flow control" (`stream.go:4905-4920`), which C12 reports.
- **Why 1000:** it is the server default (`JsDefaultMaxAckPending`, `consumer.go:702-710`), which the spike ran with, now set explicitly.
  - KV, capacity and registry messages are small and few: one per subject.
  - OBJ chunks of 128 KiB fill the byte window long before 1000.
  - A lower count only adds flow-control round trips through the hub.
  - Task 3's object of 72 chunks checks it.

**Mirror** of `<stream>` of `<src>` in `<dst>`: `Mirror{Name: <stream>, Domain: fed-<src>, Consumer: &StreamConsumerSource{Name: FEDM_<src>_<dst>, DeliverSubject: _NORCA_FEDD.<src>.<dst>.<stream>}}`.
- It has no `OptStartSeq` and no filter (`stream.go:2192-2204`).
- **What NATS does in setup:** NATS resets the durable with an empty body, which goes back to the ack floor. If the durable was delivered past the mirror's last sequence, the mirror skips or purges (`stream.go:4187-4214`).
- **How a mirror stores** (`stream.go:3585-3615`):
  - a source sequence at or below its last is ignored;
  - a jump with the next delivery sequence fills skip markers.
- **Position rule (C11):** the leader of the mirror's region resets the durable to the mirror's own `State.LastSeq + 1`:
  - before it creates the mirror (`LastSeq` 0, so 1);
  - on every pass where the mirror's `Mirror.Error` is set.

**Per pair `(src, dst)` and stream `S`** (`FederationPair`):
- `Reset = $JS.fed-<src>.API.CONSUMER.RESET.<S>.FEDM_<src>_<dst>`
- `LocalReset = $JS.API.CONSUMER.RESET.<S>.FEDM_<src>_<dst>`
- `FC = $JS.FC.<S>.FEDM_<src>_<dst>.*`
- `Deliver = _NORCA_FEDD.<src>.<dst>.<S>`
- `Info = $JS.fed-<src>.API.STREAM.INFO.<S>` and `LocalInfo = $JS.API.STREAM.INFO.<S>`, for all four streams. KV and OBJ need it for the C17 subject check, a read-only answer that a body with `subjects_filter` may page.

**Accounts of the server of region `r`:**
- `FEDERATION` exports to `FEDLINK`, for the pairs with `src == r`: the services `LocalReset`, `FC` and `LocalInfo` (deduplicated), and the streams `Deliver`.
- `FEDERATION` imports from `FEDLINK`, for the pairs with `dst == r`: the services `Reset`, `FC` and `Info` (deduplicated), and the streams `Deliver`.
- `FEDLINK` imports what `FEDERATION` exports, and exports what it imports. The local subject equals the remote one.

**Grant of the hub for the leaf of peer `d`** (`Account FEDLINK`, `Kind federation`, `Name d`):
- `Publish`: the literal `Reset`, `Info` and `FC` of the pairs with `dst == d`, plus `_NORCA_FEDD.<d>.>` and `_R_.>`.
- `Subscribe`: the literal `FC` of the pairs with `src == d`, plus `$JS.fed-<d>.API.>`, `_NORCA_FEDD.*.<d>.>` and `_R_.>`.
- `PublishDeny` and `SubscribeDeny`: `FederationLinkDeny()` (`$O.>`, `$KV.>`, `norca.federation.>`).
- Both lists are sorted. With 3 regions there are 26 publish entries and 11 subscribe entries.
- The entries must be literal: a reset subject under a wildcard is refused (S3), and one subject outside the grant closes the whole link (S6).

**Removed from F1:**
- From the grant: `CONSUMER.CREATE`, `CONSUMER.DELETE`, `$JS.M.>`, `$JSC.R.>`, the broad `$JS.FC.>` and `_NORCA_FED_INBOX.>`.
- `FederationInboxRoot`, `FederationInboxPrefix`, and the custom inbox prefix of `ConnectFederation`.
- No reply subject a caller chooses crosses a link any more: NATS rewrites it to `_R_` at the service import.

**Lifecycle (C2, C13, C14):**
- The leader makes `FEDM_<own>_<d>` for every `d` in the list except the own region.
- It deletes one only when `d` has left the list, never because of an outage, an error or a lack of progress.
- It updates an editable difference of the config, and deletes and re-creates the durable when the server refuses the update. Each change is logged once.
- Promotion and stream deletion never delete a provided consumer (`stream.go:2794, 8877`).

**Loss check and heal (C17), in the reconcile of the mirror's region:**
- **When it runs:** on each pass where a mirror is caught up. The reconcile reads the source's `STREAM.INFO` first, then the mirror's, both with `subjects_filter: ">"` (nats.go `Stream.Info(ctx, jetstream.WithSubjectFilter(">"))`). The mirror counts as caught up when its `LastSeq` is at least the source's.
  - The source is read through the service import (`$JS.fed-<src>.API.STREAM.INFO.<S>`).
- **What counts as a loss:** a subject the source holds that the mirror lacks, or a subject the mirror holds with fewer messages than the source.
  - The count matters for OBJ. Every chunk of an object shares one subject, `$O.<bucket>.C.<object nuid>` (nats.go `object.go:483, 655`), so a skipped chunk shows only as a lower count.
  - A mirror holding more than the source is fine: the source's purges are not mirrored.
- **Paging:** the server answers at most `JSMaxSubjectDetails` = 100 000 subjects per page, sorted when it pages (`jetstream_api.go:498-500, 2209-2245`). nats.go asks again with `offset` until `total` is reached (`stream.go:437-500`).
  - The streams hold few subjects: two per object and about ten history keys after pruning, plus `current`, plus one capacity or registry subject. So one page always serves, and the full check is used.
  - The check is skipped, at debug level, when the source's `Total` exceeds `federationLossCheckMax = 10 000`. That bounds the answer size on a link.
- **The heal:**
  - Log one Warn with the stream, the source region and the missing count.
  - Delete the mirror, then `createFederationMirror`: reset to 1, then create.
  - This is the only mirror delete F1d starts by itself. It rests only on a successful answer from both reads, never on an error or a timeout.
- **Rate:** at most one heal per mirror per `federationHealInterval = 10 * time.Minute`. A mismatch inside the window logs one Warn and rebuilds nothing.

### Rulings on the plan writer's decisions (accepted 2026-12-10)

- P1: imports, exports and the grant depend on (own region, region list) only, never on the origin or a hub/spoke role (Tasks 1, 3).
- P2: `FEDLINK` has configured mappings for `STREAM.>` and `CONSUMER.>` only (Task 3). If the reload test can't reproduce the loss without them, the implementer reports that and keeps the test as written.
- P3: validation refuses region lists whose durable names collide (Task 1).
- P4: the federation inbox prefix and its constants are deleted (Task 3).
- P5: `Publish` and `Subscribe` of the grant differ, and the delivery entries are per-region wildcards (Task 1).
- P6: `SetFederationRegions` is a new bus API. A region-list change reloads the accounts, and `Revalidate` closes every link as in F1 (Tasks 3, 6).
- P7: 10039 counts as no answer in `sourceGeneration` too (Task 5).
- P8: `MaxAckPending` is 1000 for all four kinds, checked by the 72-chunk test (Tasks 1, 3).
- P9: C14 warns after 3 passes without ack-floor progress, on `NumPending + NumAckPending`. A down region warns once (Task 7).
- P10: C12's states are an error code or `stalled`, and the remedy names `bus.federation_max_bytes` near the limit (Task 7).
- P11: the C9 error class is the `%T` chain, plus the `APIError` code, plus the innermost text with its digits masked (Task 10).
- P12: past 1024 hosts, a refusal from a new host is logged at debug level and not recorded (Task 10).
- P13: the reset on `Mirror.Error` has a unit test. The race it can lose is covered end to end by C17 (Tasks 4, 7).

### Known limits that stay

Record them in the doc comments of `FederationLinkPlan` and `reconcileFederation`.

- **R1 (U2):** any spoke can read the `_R_` answers that pass the hub, but can't forge them (S5).
- **R3:** the hub region is a trusted transit.
- **Store move:** the move of a single-server store carries no consumers over (`NoConsumers: true`, `bus/snapshot.go`). The reconcile makes them again (C11 makes this harmless).
- **A skip can still happen, and is healed (C17):** a durable reset ahead by hand at the source, or a clustered mirror that acks ahead of what it stored, can make a mirror skip. NATS's own setup retry, which goes to the ack floor, can run before the reconcile's reset. F1d detects the loss and rebuilds the mirror (Task 7); it does not prevent it. Only the destination region may reset a durable over the links (C1).

### Out of scope

§4.3 endpoints, the `Federation` event topic, F2a and later phases, norca-doc, and the registry-notice ids of F5 (C12; the spec carries them).

## Review Focus

1. **A reload of the bus on a server must not stop the reads and mirror setups that go into that server.** This covers a route change, a TLS reload, a reader compaction and a remote change.
   - NATS treats the accounts as changed on every reload (`reload.go:1770-1772`), and copies the configured mappings over the live ones (`accounts.go:401-453`).
   - It re-adds the JetStream domain mappings only for accounts with JetStream (`jetstream.go:818-833`). So `FEDLINK` loses the mappings the leaf added until that leaf reconnects, and its imports keyed on `$JS.API…` match nothing.
   - The fix is the configured mappings. Test: `TestFederationLink_ReloadKeepsMappings` (Task 3).
2. **A durable recreated or moved ahead must never make a mirror skip a message the source still keeps.**
   - NATS's setup retry resets to the ack floor, and it can run before the reconcile's reset to `LastSeq + 1`.
   - The source therefore replaces any durable whose config differs (C13) before the mirror can use it.
   - Test: `TestFederation_DurableAheadNeverSkips` (Task 4). The remaining race (NATS's own setup retry) can't be prevented. C17 finds and heals it (Review Focus 6).
3. **An object of many chunks must arrive whole**, with no stall and no repeat delivery, under the explicit `MaxAckPending`. Test: `TestFederationLink_ObjectOfManyChunks` with 72 chunks (Task 3).
4. **Two region names joined with `_` must not give two pairs the same durable.**
   - Example: `a_b` → `c` and `a` → `b_c` both give `FEDM_a_b_c`.
   - Region names may contain `_` (`structs.BusAssetToken`).
   - For KV and OBJ, the FC subject holds no other region token, so one region's grant would cover another pair's flow-control answers.
   - Test: `TestFederationConfig_Validate` row `durable names collide` (Task 1).
5. **A mirror that can't store, or a durable without progress, must show up once in the log, not on every pass and not never.**
   - A full account doesn't set `Mirror.Error`. NATS only rate-limits a warning of its own and retries (`stream.go:3700-3703`). So the check also watches the lag and `LastSeq`.
   - Tests: `TestFederation_MirrorStorageFullWarnsOnce` and `TestFederation_DurableNoProgressWarnsOnce` (Task 7).
6. **A mirror that skipped a message the source still holds must be found and rebuilt, not left with a silent hole.**
   - The check must not mistake a lagging mirror for a lossy one. It must not loop on a mismatch that persists.
   - It must not delete a mirror because a read failed.
   - Tests: `TestFederation_MirrorLossHealed` and `TestFederation_DurableResetAheadHealed` (Task 7), plus the end states of Task 9.

### Durable consumer risks

| Risk (user checklist) | Rule | Test (task) |
| --- | --- | --- |
| Stuck consumer | C14: warn once, never delete. C12: surface `Mirror.Error`. | `TestFederation_DurableNoProgressWarnsOnce`, `TestFederation_MirrorStorageFullWarnsOnce` (7) |
| Lost ack, redelivery | The mirror stores by source sequence. `AckFlowControl` has no ack timer. | `TestFederation_DurableRecreatedKeepsMirror` (4): no duplicates. `TestFederationLink_ObjectOfManyChunks` (3): `NumRedelivered == 0`. |
| AckWait too low | `AckWait` is 0, the only allowed value. | `TestFederationDurableConfig` (1), `TestFederationLink_ObjectOfManyChunks` (3) |
| Accumulating consumer state | C2: (N-1) durables per source stream. `MaxAckPending` bounds what is pending. | `TestFederation_MirrorDurables` (2), `TestFederation_RegionDropped` (6) |
| Deleting a durable loses state | C11: the position comes from the mirror. | `TestFederation_DurableRecreatedKeepsMirror` (4) |
| Wrong MaxAckPending | C15: 1000, explicit. | `TestFederationLink_ObjectOfManyChunks` (3) |
| Several consumers, or an existing one blocks | One durable per destination. C13: the source replaces a durable that differs. | `TestFederation_DurableConfigOwnedBySource` (2), `TestFederation_DurableReplacedMirrorContinues` (4) |
| Retention deletes unexpectedly | `LimitsPolicy` is asserted. C16: skip markers only for what the source dropped. | `TestFederationStreamSpec_Configs` (1), `TestFederation_LaggingMirrorAfterPrune` (4) |
| Durable moved ahead | C11, C13, C17 | `TestFederation_DurableAheadNeverSkips` (4), `TestFederation_DurableResetAheadHealed` (7) |
| Skipped message | C17: detect, warn once, rebuild at most once per 10 min | `TestFederation_MirrorLossHealed` (7) |
| Undeliverable message | `MaxDeliver` -1. C12. | `TestFederationDurableConfig` (1), `TestFederation_MirrorStorageFullWarnsOnce` (7) |
| Raft leader change | C7, C16, C17 | `TestFederation_ClusteredDurableStepdown`, `TestFederation_ClusteredMirrorStepdown` (9) |

---

## File Structure

| File | Responsibility |
| --- | --- |
| `norca/norca/bus/federation_link.go` (new) | `FederationLinkAccountName`, the durable and delivery names, `FederationDurableConfig`, `FederationDurableDiffers`, `FederationLinkPlan` (pairs, grant, account entries), `FederationLinkGrant` (moved here) |
| `norca/norca/bus/federation.go` | `MirrorConfig(own, replicas)` with the consumer; the remote binds `FEDLINK`; `FederationLinks` lists `FEDLINK` leaves; `SetFederationRegions`; the inbox prefix is removed |
| `norca/norca/bus/account.go` | `FEDLINK` declared; exports, imports and mappings rendered from the plan |
| `norca/norca/bus/config.go` | `Config.FederationRegions` |
| `norca/norca/bus/auth.go` | `grantShapeError` for `FEDLINK`; the refusal-log cap (C9) |
| `norca/norca/bus/server.go`, `status.go`, `trust.go` | `ConnectFederation` without an inbox prefix; the status counts `FEDLINK` leaves as links; doc comments |
| `norca/norca/bus_server.go` | `setupBus` sets `FederationRegions` |
| `norca/norca/federation.go` | `reloadFederation` calls `SetFederationRegions` before `Revalidate`; `federationState.health` |
| `norca/norca/federation_streams.go` | durables (create, update or replace, delete), the resets of C11, the mirror check, the no-answer classification, the old-origin state reset |
| `norca/norca/federation_health.go` (new) | `federationHealth`: once-per-change warnings for mirrors (C12) and durables (C14) |
| `norca/norca/bus_kv.go` | `failureClass` for `repeatedFailure` (C9) |
| `norca/norca/structs/config/federation.go` | the durable-name collision check; `validateLeafAddress` with `url.Parse` (C9) |
| tests | in `bus`: `federation_link_test.go`, `federation_test.go`, `federation_helpers_test.go`, `auth_test.go`, `account_test.go`. In `norca`: `federation_*_test.go`, `federation_health_test.go` (new), `bus_kv_test.go`. In `structs/config`: `federation_test.go`. |

---

### Task 1: The link plan, the durable config and the subjects of every pair

**Files:**
- Create: `norca/norca/bus/federation_link.go`
- Modify: `norca/norca/structs/config/federation.go` (`Validate`)
- Test: `norca/norca/bus/federation_link_test.go`, `norca/norca/bus/federation_test.go`, `norca/norca/structs/config/federation_test.go`

**Interfaces:**
- Consumes: from F1, `FederationDomain`, the stream names, `FederationLinkDeny`, `Grant` and `KindFederation`.
- Produces:
  - `const FederationLinkAccountName = "FEDLINK"`, `const FederationDeliverRoot = "_NORCA_FEDD"`, `const FederationDurableMaxAckPending = 1000`.
  - `func FederationMirrorConsumer(src, dst string) string` and `func FederationDeliverSubject(src, dst, stream string) string`.
  - `func FederationDurableConfig(src, dst, stream string) jetstream.ConsumerConfig`, with the table of Global Constraints.
  - `func FederationDurableDiffers(have, want jetstream.ConsumerConfig) bool`.
    - It compares the fields the source sets: `DeliverSubject`, `DeliverPolicy`, `OptStartSeq`, `AckPolicy`, `FlowControl`, `Heartbeat`, `AckWait`, `MaxDeliver`, `MaxAckPending`, `FilterSubject(s)` and `BackOff`.
    - For `Replicas`, it compares only a non-zero `want`.
    - The doc comment states that the source owns these fields.
  - `type FederationPair struct { Src, Dst, Stream, Reset, LocalReset, FC, Deliver, Info, LocalInfo string }`.
  - `type FederationLinkPlan struct` and `func NewFederationLinkPlan(regions []string) *FederationLinkPlan`, which sorts and deduplicates the regions.
  - `func (p *FederationLinkPlan) Pairs() []FederationPair`:
    - every ordered pair `src != dst`, times the four streams of `src`;
    - sorted by (Src, Dst, Stream);
    - the one list behind all the others (C4).
  - `func (p *FederationLinkPlan) Grant(peer string) *Grant`.
  - `type FederationLinkAccounts struct { ServiceExports, StreamExports, ServiceImports, StreamImports []string }`, the entries of `FEDERATION`, each sorted and deduplicated. `func (p *FederationLinkPlan) Accounts(own string) FederationLinkAccounts`.
  - `func FederationLinkMappings(own string) map[string]string`.
  - Nothing outside the tests uses the plan until Task 3. The F1 `FederationLinkGrant` stays until then.

- [ ] **Step 1: Write the failing tests.**
  - **`TestFederationNames`:** `FederationMirrorConsumer("eu","us") == "FEDM_eu_us"` and `FederationDeliverSubject("eu","us","KV_fed-config") == "_NORCA_FEDD.eu.us.KV_fed-config"`.
  - **`TestFederationDurableConfig`:** for each of the four streams of `eu`, with `dst` `us`:
    - `Durable == "FEDM_eu_us"`, and the deliver subject of the pair;
    - `DeliverPolicy == DeliverAllPolicy`, `AckPolicy == AckFlowControlPolicy`, `FlowControl`, `Heartbeat == time.Second`;
    - `AckWait == 0`, `MaxDeliver == -1`, `MaxAckPending == 1000`;
    - `OptStartSeq == 0`, `FilterSubject == ""`, no `FilterSubjects`, no `BackOff`, `Replicas == 0`.
  - **`TestFederationDurableDiffers`:** a config equal to `want` gives false. Each of these gives true: another `DeliverSubject`; `DeliverPolicy` `DeliverNewPolicy`; `AckPolicy` `AckExplicitPolicy`; `MaxDeliver` 5; `MaxAckPending` 10. A `have` with `Replicas` 3 against `want` 0 gives false.
  - **`TestFederationStreamSpec_Configs`:** every `SourceConfig` and `MirrorConfig` has `Retention == jetstream.LimitsPolicy` (C13).
  - **`TestFederationLinkPlan_Pairs`:** with `[eu us ap]`:
    - there are 24 entries;
    - `(ap, us, FED_REGISTRY_ap)` has `Reset == "$JS.fed-ap.API.CONSUMER.RESET.FED_REGISTRY_ap.FEDM_ap_us"`, `FC == "$JS.FC.FED_REGISTRY_ap.FEDM_ap_us.*"` and `Info == "$JS.fed-ap.API.STREAM.INFO.FED_REGISTRY_ap"`;
    - `(eu, us, KV_fed-config)` has `Info == "$JS.fed-eu.API.STREAM.INFO.KV_fed-config"`;
    - `[ap eu us eu]` gives the same pairs.
  - **`TestFederationLinkPlan_Grant`:** `Grant("us")` of `[eu us ap]`:
    - `Account == FederationLinkAccountName`;
    - `Publish` holds `$JS.fed-eu.API.CONSUMER.RESET.KV_fed-config.FEDM_eu_us`, `$JS.fed-ap.API.STREAM.INFO.FED_CAPACITY_ap`, `$JS.FC.OBJ_fed-packages.FEDM_eu_us.*`, `_NORCA_FEDD.us.>` and `_R_.>`;
    - `Subscribe` holds `$JS.fed-us.API.>`, `_NORCA_FEDD.*.us.>`, `$JS.FC.KV_fed-config.FEDM_us_ap.*` and `_R_.>`;
    - neither holds `…RESET.KV_fed-config.FEDM_eu_ap` or `$JS.FC.KV_fed-config.FEDM_eu_ap.*`;
    - no entry holds `CREATE`, `DELETE`, `$JS.M`, `$JSC.R` or `_NORCA_FED_INBOX`;
    - the lengths are 26 and 11;
    - the deny lists equal `FederationLinkDeny()`;
    - `[ap eu us]` gives an `Equal` grant.
  - **`TestFederationLinkPlan_Complete`** (C4) uses `natsserver.SubjectMatchesFilter`, with `x1` as the sample last token of a wildcard. For every pair of a 3-region plan:
    - the reset and the FC answer are in `Grant(Dst).Publish` and `Grant(Src).Subscribe`, in `Accounts(Src).ServiceExports` (`LocalReset`/`FC`) and in `Accounts(Dst).ServiceImports` (`Reset`/`FC`);
    - the delivery is in `Grant(Src).Publish` and `Grant(Dst).Subscribe`, `Accounts(Src).StreamExports` and `Accounts(Dst).StreamImports`;
    - the info read, for all four streams, follows the reset's rows;
    - `_R_.x1` is in both lists of every grant;
    - no other peer's `Publish` matches a pair's `FC`, and no other peer's `Subscribe` matches its `Deliver`.
  - **`TestFederationConfig_Validate`:**
    - row `durable names collide`: `[a_b c a b_c]` is refused, and the error names both pairs;
    - row `underscore without collision`: `[eu-west us_east ap]` is accepted.
- [ ] **Step 2: Run, expect FAIL:**
  - `go test ./norca/bus/ -run 'FederationNames|FederationDurable|FederationLinkPlan|FederationStreamSpec_Configs' -count=1 -timeout 2m`
  - `go test ./norca/structs/config/ -run TestFederationConfig_Validate -count=1 -timeout 2m`
- [ ] **Step 3: Implement.**
  - The doc comment of `FederationDurableConfig` states the table's reasons in short, with the `AckFlowControl`/`AckWait` rule.
  - The doc comment of `FederationLinkPlan` states:
    - the pair rule;
    - the literal-entry rule;
    - R1 and R3.
  - `Validate` refuses two ordered pairs that join to the same `a + "_" + b`. The comment says the bus names a durable and its flow-control subject after that text.
- [ ] **Step 4: Run, expect PASS** with the same lines.
- [ ] **Step 5: Commit** `bus: the subjects of every federation pair, the durable config and the plan of the links`.

### Task 2: Durables on every source, owned by the source

**Files:**
- Modify: `norca/norca/federation_streams.go` (`reconcileFederation`, new `ensureFederationDurables`)
- Test: `norca/norca/federation_streams_test.go`

**Interfaces:**
- Consumes: `FederationMirrorConsumer`, `FederationDurableConfig`, `FederationDurableDiffers` (Task 1).
- Produces: `func (s *Server) ensureFederationDurables(ctx context.Context, js jetstream.JetStream, stream, src string, regions []string) ([]*jetstream.ConsumerInfo, error)`.
  - It lists the consumers once, with `ListConsumers`.
  - For every `d` in `regions`, `d != src`:
    - a missing `FEDM_<src>_<d>` is created with `CreatePushConsumer`;
    - one that `FederationDurableDiffers` from the wanted config is updated (`UpdatePushConsumer`). If the server refuses the update, it is deleted and created in the same pass (C13).
    - Each action is logged at Info, with the stream, the consumer and what differed.
  - A consumer named `FederationMirrorConsumer(src, "")…` that is not wanted is deleted. Names are compared whole and never parsed.
  - If the listing fails, it creates, updates and deletes nothing, and returns the error.
  - It returns the infos of the wanted durables for Task 7.
  - `reconcileFederation` calls it after its loop over the specs, for the four streams a region can be the source of: packages, config, `FED_CAPACITY_<own>` and `FED_REGISTRY_<own>`.
    - It reads each with `js.Stream` and skips one that is missing or a mirror.
    - So an old origin that keeps its sources keeps their durables, and a promoted stream gets its durables in the same pass.

- [ ] **Step 1: Write the failing tests.** Both run on a single server `eu` with `Origin eu`, `Regions [eu us ap]` and `federationLoopsOff`. Passes are run by hand with `s.reconcileFederation`.
  - **`TestFederation_MirrorDurables`** (C2):
    - After a pass, each of the four streams holds exactly `FEDM_eu_ap` and `FEDM_eu_us`, each with the config of `TestFederationDurableConfig`.
    - A consumer `OTHER` made by hand on `KV_fed-config` stays.
    - Each source stream's `Config.Retention == LimitsPolicy`.
    - A pass with `[eu us]` removes `FEDM_eu_ap` from all four streams, and keeps `FEDM_eu_us` with the same `Created`, and `OTHER`.
    - Another pass with the same list changes nothing.
  - **`TestFederation_DurableConfigOwnedBySource`** (C13):
    - `FEDM_eu_us` on `FED_CAPACITY_eu` is made by hand with `DeliverSubject: _NORCA_FEDD.eu.us.wrong`. After one pass its config equals `FederationDurableConfig`.
    - `FEDM_eu_ap` on `KV_fed-config` is made by hand with `AckPolicy: AckExplicitPolicy`, which can't be updated. After one pass it has the wanted config and a new `Created`.
    - The log holds one Info line for each of the two.
- [ ] **Step 2: Run, expect FAIL:** `DT_CPUS=8 DT_BUILD=0 bash "$TEMP/dt.sh" E:/orchestrate/wt/norca-fed-f1d go test ./norca/ -run 'TestFederation_MirrorDurables|TestFederation_DurableConfigOwnedBySource' -count=1 -timeout 10m`.
- [ ] **Step 3: Implement.** The doc comment of `ensureFederationDurables` states C2 and C13: the durables follow the region list only, and the source owns their config.
- [ ] **Step 4: Run, expect PASS.** Run the same line, then the F1 set: `… -run 'Federation' -count=1 -timeout 45m`. F1's mirrors still use their own consumers, and push durables with no interest deliver nothing.
- [ ] **Step 5: Commit** `norca: the federation leader owns one durable per peer region on every source`.

### Task 3: The cut-over: links in `FEDLINK`, durable mirrors, a reset before a mirror is made

**Files:**
- Modify:
  - `norca/norca/bus/federation_link.go`: `FederationLinkGrant` moves here and returns `NewFederationLinkPlan(regions).Grant(name)`;
  - `norca/norca/bus/federation.go`: `MirrorConfig`, the `LocalAccount` of `leafRemote`, `FederationLinks`, the inbox removed, `SetFederationRegions`;
  - `norca/norca/bus/account.go`, `config.go`, `auth.go` (`grantShapeError`), `server.go` (`ConnectFederation`), `status.go`, `trust.go` (a comment);
  - `norca/norca/bus_server.go:62`;
  - `norca/norca/federation.go` (`reloadFederation`);
  - `norca/norca/federation_streams.go`: `createFederationMirror`, `federationMirrorOK`, and the doc comment of `federationStreamInfo`.
- Test:
  - in `bus`: `federation_link_test.go`, `federation_helpers_test.go`, `federation_test.go`, `auth_test.go`, `account_test.go`;
  - in `norca`: `federation_mirror_test.go`, `federation_origin_test.go`, `federation_streams_test.go`, `federation_store_test.go`, `federation_tls_test.go`.

**Interfaces:**
- Consumes: Tasks 1 and 2.
- Produces:
  - **Region list in the bus:** `Config.FederationRegions []string`. `setupBus` sets it from `s.config.Federation.Regions`.
  - **`accountConfig(c)`:**
    - It declares `FEDLINK { exports, imports, mappings }`.
    - It gives `FEDERATION` the entries of `NewFederationLinkPlan(c.FederationRegions).Accounts(c.Region)`, with `accounts: [FEDLINK]` / `account: FEDLINK`.
    - `FEDLINK` always has `FederationLinkMappings(c.Region)`.
    - Without a federation, or with one region, there are no entries.
    - `storeReaderConfig` is unchanged.
  - **`func (s *Server) SetFederationRegions(regions []string) error`:**
    - It sorts and deduplicates the regions. The same set returns nil without a reload.
    - Otherwise it calls `s.reload`, under `routesLock`, with `opts.Accounts` from `newAccounts` of a copy of the config that has the new regions. After success, it stores them in `s.config.FederationRegions` under `nsLock`, for `start` and `becomeClustered`.
    - NATS keeps the leaf links and updates the configured accounts in place (`server.go:1239+`). Its clients reconnect, as on every bus reload.
  - **`func (f FederationStreamSpec) MirrorConfig(own string, replicas int) jetstream.StreamConfig`** adds `Consumer`.
  - **`grantShapeError`:**
    - `KindFederation` must be in `FEDLINK`;
    - nothing else gets into `FEDLINK`;
    - only the internal `server-federation` grant gets into `FEDERATION`.
  - **`FEDLINK` leaves:** `FederationLinks` and `status.go` use `FederationLinkAccountName`.
  - **`ConnectFederation`** sets no inbox prefix. `FederationInboxRoot` and `FederationInboxPrefix` are deleted.
  - **`reloadFederation`:** when `federationGrantChanged`, it calls `s.bus.SetFederationRegions(cfg.Regions)` and then `s.bus.Revalidate()`. A reload error is logged at error level and returned joined; `Revalidate` still runs.
  - **`func resetFederationDurable(ctx context.Context, js jetstream.JetStream, spec bus.FederationStreamSpec, own string, seq uint64) error`:**
    - `jetstream.NewWithDomain(js.Conn(), FederationDomain(spec.SourceRegion)).ResetConsumerToSequence(ctx, spec.Name, FederationMirrorConsumer(spec.SourceRegion, own), seq)` under `federationProbeTimeout`;
    - it wraps the error with the durable and the region.
  - **`createFederationMirror`** first calls `resetFederationDurable(…, 1)`. On an error it makes no mirror, and the next pass tries again. This covers a durable not made yet, and a source that doesn't list this region.
  - **`federationMirrorOK(info *jetstream.StreamInfo, spec bus.FederationStreamSpec, own string) bool`** also requires the consumer name and deliver subject of the pair. A mirror of F1 shape is recreated.
  - **Bus test helpers:**
    - `startFederationTree` sets `FederationRegions = federationLinkRegions`;
    - `waitFederationLeafs` and `federationLeafID` read `Leafz` of `FEDLINK`;
    - new `federationMirror(t *testing.T, src, dst jetstream.JetStream, spec FederationStreamSpec, dstRegion string)` makes the durable on the source and then the mirror. The F1 tests use it.

- [ ] **Step 1: Write the failing tests** in package `bus`.
  - Delete the F1 `TestFederationLinkGrant_Subjects`; Task 1's `TestFederationLinkPlan_Grant` replaces it.
  - **`TestFederation_Account`:** `FEDLINK` exists and `JetStreamEnabled()` is false. **`TestBus_Account`:** still 2 JetStream accounts.
  - **`TestFederation_LinkAccounts`:** on `eu` with `[eu us ap]`, `FEDERATION.NumServiceImports() == 24` and `FEDLINK.NumServiceImports() == 20`.
  - **`TestAuth_GrantShape`:**
    - a federation link in `FEDLINK` is allowed;
    - a federation link in `FEDERATION` is refused;
    - a token, internal or leaf-reader grant in `FEDLINK` is refused;
    - `server-federation` in `FEDERATION` is allowed.
  - **Migrated with their assertions**, onto `federationMirror`: `MirrorThroughHub`, `SpokeToSpoke`, `PlumbingTowardsEveryDomain` (durables `FEDM_us_ap` and `FEDM_us_eu` on `us`'s KV), `HubReloadKeepsLinks`, `ClusteredKeepsRemote`, `Links`, `SetRemoteUnchanged` and `Status`.
  - **`TestFederationLink_Boundaries`** keeps:
    - the positive control;
    - the no-answer and unchanged checks: `STREAM.DELETE`, `STREAM.UPDATE`, `CONSUMER.CREATE.NOTFED` and `STREAM.INFO.NOTFED`. `STREAM.INFO.OBJ_fed-packages` now answers (C17);
    - the publish and isolation checks.

    Its `_NORCA_INBOX` row now asserts that `fc.PublishRequest(<positive control>, "_NORCA_INBOX.test", nil)` gets its answer in `us`: only an `_R_` subject crosses.
  - **`TestFederationLink_ReplySubjectWriteRefused`** replaces `TestFederationLink_KnownLimitReplySubjectWrite` (C10).
    - `us` sends the allowed reads of `eu`'s and `ap`'s capacity with the replies `$KV.fed-config.current`, `$O.fed-packages.M.x` and `norca.federation.capacity.eu`.
    - `eu`'s `KV_fed-config` and the capacity streams of `eu` and `ap` keep their last sequence.
  - **`TestFederationLink_ReloadKeepsMappings`** (Review Focus 1):
    - Setup: `eu`'s `KV_fed-config` is mirrored in `us`, and `FED_CAPACITY_ap` exists. `ap` and `eu` are reloaded the way `HubReloadKeepsLinks` does it.
    - `us` still reads `$JS.fed-ap.API.STREAM.INFO.FED_CAPACITY_ap`.
    - `us` deletes its KV mirror, resets `FEDM_eu_us` to 1 over the link, and makes the mirror again. The mirror then holds every message.
    - The hub's leaf IDs are unchanged.
    - Check that the test fails without the configured mappings. If it can't be made to fail without them, report that, and keep the test and the mappings as written (P2).
  - **`TestFederationLink_ObjectOfManyChunks`** (C15, Review Focus 3):
    - A 9 MiB object (72 chunks of 128 KiB) in `eu`'s `OBJ_fed-packages` reads back byte-equal from `us` and `ap` within `waitFederation`.
    - Then `FEDM_eu_us` has `NumRedelivered == 0`, `NumAckPending == 0` and `AckFloor.Stream ==` the source's `LastSeq`.
    - Its `Config` shows the table's values: `AckWait 0`, `MaxDeliver -1`, `MaxAckPending 1000`, `AckFlowControl`, `DeliverAll`, `Heartbeat 1s`.
  - **`TestFederation_SetRegionsUnchanged`:**
    - the same set reordered leaves an in-process `Connect` client with `Reconnects == 0`;
    - a new set changes `FEDERATION.NumServiceImports()` and keeps the hub's leaf of `us`.
- [ ] **Step 2: Update the `norca` tests.**
  - Every `MirrorConfig(1)` call takes the mirror's region.
  - **`TestFederationMirrorOK`** rows: no consumer → false; another region's consumer → false; the right one → true.
  - **`TestServer_BusFederationGrant`:** `Account == FEDLINK`.
  - **`federation_tls_test.go:371-375`:** the stand-in hub declares `FEDLINK`.
  - **`TestFederation_MirrorsFollow`:** every mirror in `us` and `ap`, registry included (C8), names `FEDM_<src>_<own>`.
  - **New helper `mirrorEqualsSource(ctx context.Context, src, dst jetstream.JetStream, stream string) error`** (in `federation_mirror_test.go`) holds when:
    - `LastSeq` is equal on both;
    - for each sequence in `[FirstSeq_src, LastSeq]`, the source and the mirror have the same subject and data, or both lack it (a skip marker reads as not found);
    - the mirror holds nothing below `FirstSeq_src` that the source holds.
  - **`TestFederation_GenerationRecreatesMirror`:** the recreated mirror passes `mirrorEqualsSource` and holds the source's `State.Msgs` (S7).
- [ ] **Step 3: Run, expect FAIL:**
  - `go test ./norca/bus/ -run 'Federation|Auth_GrantShape|Bus_Account' -count=1 -timeout 15m`
  - `DT_CPUS=8 DT_BUILD=0 bash "$TEMP/dt.sh" E:/orchestrate/wt/norca-fed-f1d go test ./norca/ -run 'TestFederationMirrorOK|TestServer_BusFederationGrant|TestFederation_MirrorsFollow|TestFederation_GenerationRecreatesMirror' -count=1 -timeout 20m`
- [ ] **Step 4: Implement.** The doc comments state:
  - why `FEDLINK` has configured mappings;
  - that `SetFederationRegions` reconnects the clients and keeps the links;
  - that the reset to 1 comes first;
  - that answers return on `_R_`.
- [ ] **Step 5: Run, expect PASS:**
  - the bus line of Step 3;
  - `DT_CPUS=8 DT_BUILD=0 bash "$TEMP/dt.sh" E:/orchestrate/wt/norca-fed-f1d go test -race ./norca/bus/ -run 'Federation|Auth_|Bus_' -count=1 -timeout 20m`;
  - `… go test ./norca/ -run 'Federation|BusFederation' -count=1 -timeout 45m`. Every F1 federation test passes.
- [ ] **Step 6: Commit** `bus, norca: federation links bind FEDLINK and mirrors follow per-region durables`.

### Task 4: The mirror owns its position (C11, C13, C16)

**Files:**
- Modify: `norca/norca/federation_streams.go` (`keepFederationMirror`)
- Test: `norca/norca/federation_mirror_test.go`

**Interfaces:**
- Consumes: `resetFederationDurable` (Task 3) and `ensureFederationDurables` (Task 2).
- Produces:
  - `federationPass.resetDurable func(context.Context, jetstream.JetStream, bus.FederationStreamSpec, string, uint64) error`, set to `resetFederationDurable` by `newFederationPass`. Tests replace it.
  - `keepFederationMirror` reads the mirror's info, as it already does. When `info.Mirror != nil && info.Mirror.Error != nil` and the source region is ready in this pass, it calls `pass.resetDurable(…, info.State.LastSeq+1)` once per pass.
  - A reset error is logged at debug level. The error itself is reported by Task 7.
  - The doc comment states C11: the mirror's own last sequence is the position, so a lost or recreated durable replays nothing and skips nothing.
  - It also states the limit: NATS's own setup retry resets to the ack floor, and can run first.

- [ ] **Step 1: Write the tests.** Three regions, `eu` the origin. Each test checks a mirror against its source with `mirrorEqualsSource` (Task 3).
  - **`TestFederation_DurableRecreatedKeepsMirror`** (C11 test 1):
    - `us`'s KV mirror holds N = 5 puts.
    - `eu`'s `FEDM_eu_us` is deleted by hand, and `eu`'s next pass makes it again.
    - 3 more puts follow.
    - `us`'s mirror holds exactly N + 3 messages, `mirrorEqualsSource` holds, and the mirror's `Created` is unchanged.
  - **`TestFederation_DurableAheadNeverSkips`** (C11 test 2, Review Focus 2; the race it can't order is Task 7's `TestFederation_DurableResetAheadHealed`):
    - `us` is taken down as `TestFederation_RegionDownKeepsMirrors` does.
    - `eu` deletes `FEDM_eu_us` and makes it by hand with `DeliverByStartSequencePolicy` and `OptStartSeq` = the mirror's `LastSeq + 5`.
    - `eu`'s next pass replaces it with `DeliverAll` (C13).
    - 6 more puts follow, and `us` comes back.
    - `us`'s mirror passes `mirrorEqualsSource`: it holds no skip marker.
  - **`TestFederation_DurableReplacedMirrorContinues`** (C13 test 1):
    - while `us` follows, `FEDM_eu_us` on `FED_CAPACITY_eu` is replaced by hand with one whose `DeliverSubject` is `_NORCA_FEDD.eu.us.wrong`;
    - `eu`'s next pass restores the config;
    - 3 capacity messages published after that reach `us`;
    - `mirrorEqualsSource` holds.
  - **`TestFederation_LaggingMirrorAfterPrune`** (C16 test 1):
    - `us` is down.
    - `eu` publishes 12 versions: objects and pointers.
    - The pruning loop of `eu` keeps the 10 newest objects and history keys, so old chunks and history are purged, and `current` is replaced 12 times.
    - `us` comes back.
    - `mirrorEqualsSource` holds for `KV_fed-config` and `OBJ_fed-packages`. Every sequence the source no longer holds is missing in the mirror too: a skip marker, which `GetMsg` reports as not found.
    - `us`'s `current` equals `eu`'s.
    - Every object `eu` still lists reads back byte-equal in `us`.
- [ ] **Step 2: Run:** `DT_CPUS=8 DT_BUILD=0 bash "$TEMP/dt.sh" E:/orchestrate/wt/norca-fed-f1d go test ./norca/ -run 'TestFederation_(DurableRecreatedKeepsMirror|DurableAheadNeverSkips|DurableReplacedMirrorContinues|LaggingMirrorAfterPrune)' -count=1 -timeout 30m`. These pin the outcome of C11, C13 and C16, and they should pass before Step 3 too: a fresh `DeliverAll` durable replays from 1, and the mirror drops what it holds.
  - The reset of Step 3 removes that replay, so a recreated durable sends only the new messages.
  - It races with NATS's own setup retry (Global Constraints, Timing), so no test can assert it.
  - Add a unit test `TestFederationKeepMirror_ResetsOnError` in `federation_streams_test.go` next to `TestFederationKeepMirror`. With a mirror info whose `Mirror.Error` is set and `LastSeq` 7, `keepFederationMirror` calls the reset hook once with 8. With no error, it never calls the hook. Give `federationPass` a `resetDurable` field, as `readGeneration` has one.
- [ ] **Step 3: Implement** the reset on `Mirror.Error`.
- [ ] **Step 4: Run, expect PASS:** the line of Step 2, plus `-run 'TestFederationKeepMirror|TestFederation_RegionDownKeepsMirrors|TestFederation_MirrorsFollow'`. `TestFederationKeepMirror_ResetsOnError` fails before Step 3.
- [ ] **Step 5: Commit** `norca: a federation mirror resumes its durable from its own last sequence`.

### Task 5: Probes and reads that get no answer from JetStream (C5)

**Files:**
- Modify: `norca/norca/federation_streams.go` (`federationProbeRegion`, `federationPass.sourceGeneration`, new `federationNoAnswer`)
- Test: `norca/norca/federation_mirror_test.go`, `norca/norca/bus/federation_link_test.go`

**Interfaces:**
- Produces: `func federationNoAnswer(err error) bool`.
  - It is true for an error that is not a `*jetstream.APIError` (no responders, a timeout), and for `errors.Is(err, jetstream.ErrJetStreamNotEnabledForAccount)`, which is error 10039.
  - `FEDLINK` answers 10039 for a `$JS.fed-<r>.API…` request that `r` does not import: a pair whose source doesn't list the asker.
  - `federationProbeRegion` fails when `federationNoAnswer` is true or the stream is not found.
  - `sourceGeneration` marks the region not ready when `federationNoAnswer` is true.

- [ ] **Step 1: Write the failing tests.**
  - **`TestFederationNoAnswer`** table:
    - `nats.ErrNoResponders` → true;
    - `context.DeadlineExceeded` → true;
    - a wrapped `&jetstream.APIError{Code: 503, ErrorCode: 10039}` → true;
    - `jetstream.ErrStreamNotFound` → false;
    - an `APIError` with `ErrorCode` 10077 → false.
  - **`TestFederationProbeRegion`** keeps its rows.
  - **`TestFederationLink_UnlistedPairAnswersNotEnabled`** (bus): `ap` has `[eu ap]`, and `eu` and `us` have `[eu us ap]`.
    - From `us`, `$JS.fed-ap.API.CONSUMER.RESET.FED_CAPACITY_ap.FEDM_ap_us` answers error code 10039.
    - `$JS.fed-ap.API.STREAM.INFO.FED_CAPACITY_ap` answers the info.
- [ ] **Step 2: Run, expect FAIL:**
  - `DT_CPUS=8 DT_BUILD=0 bash "$TEMP/dt.sh" E:/orchestrate/wt/norca-fed-f1d go test ./norca/ -run 'TestFederationNoAnswer|TestFederationProbeRegion' -count=1 -timeout 10m`
  - `go test ./norca/bus/ -run TestFederationLink_UnlistedPairAnswersNotEnabled -count=1 -timeout 5m`
- [ ] **Step 3: Implement.** The doc comment of `federationProbeRegion` lists 10039 and says why.
- [ ] **Step 4: Run, expect PASS** with the same lines.
- [ ] **Step 5: Commit** `norca: a federation read that JetStream does not serve counts as unreachable`.

### Task 6: Region-list changes and origin moves (C6)

**Files:**
- Test: `norca/norca/federation_mirror_test.go`, `norca/norca/federation_origin_test.go`, `norca/norca/federation_test.go` (helper)
- Modify: production code only where a test shows a gap. The commit names it.

**Interfaces:**
- Produces: the test helper `startFederationRegionLists(t *testing.T, p *federationPKI, origin string, lists map[string][]string) map[string]*Server`. `startFederationRegionsPKI` calls it with the full list for every region.
- The doc comment of `reloadFederation` states what C6 asks:
  - an origin move changes no account and no grant;
  - a region-list change reloads the accounts of each server (`SetFederationRegions`), and its clients reconnect;
  - `Revalidate` then closes every link whose grant changed, which is all of them, as in F1, and the spokes dial again;
  - no mirror is recreated;
  - an added region's durables are made on the next pass, and a dropped region's durables are deleted.

- [ ] **Step 1: Write the tests.**
  - **`TestFederation_RegionAdded`:**
    - Start `eu` (the origin) and `us` with `[eu us]`, and `ap` with `[eu us ap]`. `eu` refuses `ap`'s link.
    - Put a pointer and an object in `eu`. Record the `Created` of `us`'s mirrors of `KV_fed-config` and `FED_CAPACITY_eu`.
    - Reload `eu` to `[eu us ap]`:
      - `ap` links and mirrors `eu`'s four streams with all messages (`mirrorEqualsSource`);
      - `ap` has no mirror of `FED_CAPACITY_us`, because `us`'s reset answers 10039 (Task 5);
      - `eu`'s sources gain `FEDM_eu_ap`.
    - Reload `us` to `[eu us ap]`: `ap` mirrors `us`'s capacity and registry, and `us` mirrors `ap`'s.
    - `us`'s two recorded mirrors keep their `Created` and follow a new put.
    - `waitFederationTree` holds.
  - **`TestFederation_RegionDropped`** also asserts:
    - `FEDM_eu_ap` and `FEDM_us_ap` are gone;
    - `FEDM_eu_us` keeps its `Created`;
    - `us`'s mirrors of `eu` keep their `Created` and follow a new put.
  - **`TestFederation_OriginChange`** also asserts:
    - `us`'s KV and OBJ hold `FEDM_us_eu` and `FEDM_us_ap`;
    - `eu`'s and `ap`'s mirrors name them;
    - `eu`'s KV and OBJ, now mirrors, have no consumers.
- [ ] **Step 2: Run:** `DT_CPUS=8 DT_BUILD=0 bash "$TEMP/dt.sh" E:/orchestrate/wt/norca-fed-f1d go test ./norca/ -run 'TestFederation_RegionAdded|TestFederation_RegionDropped|TestFederation_OriginChange' -count=1 -timeout 30m`. If a test fails, fix the cause in production code within the rules above.
- [ ] **Step 3: Run the F1 reload tests:** `… -run 'TestFederation_RemoteLoopDoesNotReload|TestFederation_ReloadRevalidatesLinks|TestServer_BusFederationGrant|TestFederation_OriginChangeNotPromoted' -count=1 -timeout 20m`.
- [ ] **Step 4: Commit** `norca: tests of region-list changes and origin moves with durable mirrors` (plus a fix line if one was needed).

### Task 7: Health of mirrors and durables, and the loss heal (C12, C14, C17)

**Files:**
- Create: `norca/norca/federation_health.go`
- Modify:
  - `norca/norca/federation.go`: `federationState.health *federationHealth`, made with the state;
  - `norca/norca/federation_streams.go`: the calls from the mirror path (`keepFederationMirror`) and from `ensureFederationDurables`'s caller.
- Test: `norca/norca/federation_health_test.go`, `norca/norca/federation_mirror_test.go`

**Interfaces:**
- Produces:
  - `const federationStallPasses = 3`.
  - `type federationHealth struct` keeps the last state per mirror stream and per durable `<stream>/<consumer>`. Only the reconcile uses it: the leader goroutine, or a test with the loops off.
  - `func (h *federationHealth) mirror(logger log.Logger, info *jetstream.StreamInfo, account *jetstream.AccountInfo)`. Its states:
    - `error:<ErrorCode>` when `info.Mirror.Error != nil`;
    - `stalled` when `info.Mirror.Lag > 0` and `State.LastSeq` has not changed for `federationStallPasses` passes;
    - `ok` otherwise.
  - On a change to a state other than `ok`, it logs one Warn with the stream, the source region, the cause, and a remedy:
    - for an error, the error;
    - for `stalled`, the lag and the account's `Store`/`Limits.MaxStore` (read with `js.AccountInfo` at most once per pass, only when needed), plus "raise `bus.federation_max_bytes`" when the store is within the largest message of the limit, otherwise "check the link and the source region".
  - On a change back to `ok`, it logs one Info.
  - `func (h *federationHealth) durable(logger log.Logger, stream string, info *jetstream.ConsumerInfo)`. Its states:
    - `stuck` when `NumPending + NumAckPending > 0` and `AckFloor.Stream` has not changed for `federationStallPasses` passes;
    - `ok` otherwise.
  - On a change to `stuck`, it logs one Warn with the stream, the consumer, the pending count, `PushBound`, and the remedy: "the mirror in `<dst>` takes nothing: check that region, its link and its mirror's errors; the durable is kept, and it is removed only when `<dst>` leaves the region list". It never deletes. A change back logs one Info.
  - States of streams and durables that are gone are forgotten, so the map stays bounded by the region list.
  - C17:
    - `const federationHealInterval = 10 * time.Minute`, `const federationLossCheckMax = 10_000`.
    - `func federationMirrorLoss(src, mirror *jetstream.StreamInfo) (missing int, checked bool)`. It is pure:
      - `checked` is false unless `mirror.State.LastSeq >= src.State.LastSeq` and `src.State.NumSubjects <= federationLossCheckMax`;
      - `missing` counts the source subjects that are absent from the mirror or have a lower count there.
    - `func (s *Server) checkFederationMirrorLoss(ctx context.Context, js jetstream.JetStream, spec bus.FederationStreamSpec, pass *federationPass) error`.
      - It runs from `keepFederationMirror` once the mirror is kept, and only when the source region is ready.
      - It reads the source (`federationStreamInfo` with the subject filter) and then the mirror. Any read error returns without acting.
      - On `missing > 0` it calls `h.loss(stream, missing, now)`. That reports whether a heal is allowed (none in the last `federationHealInterval`) and logs the one Warn.
      - When allowed, it deletes the mirror and calls `createFederationMirror`. The generation metadata is kept, as in `keepFederationMirror`.
    - `federationStreamInfo` takes `opts ...jetstream.StreamInfoOpt`.

- [ ] **Step 1: Write the failing tests.** They use the log buffer (`syncBuffer`) as `TestFederation_OriginChangeNotPromoted` does.
  - **`TestFederation_DurableNoProgressWarnsOnce`** (C14):
    - a single server `eu` with `[eu us]`, the loops off, and one capacity message published;
    - after 6 passes the log holds exactly one Warn naming `FEDM_eu_us`, and the durable still exists;
    - after 3 more passes there is still one Warn.
  - **`TestFederation_MirrorStorageFullWarnsOnce`** (C12):
    - `eu` is the origin; `us`'s bus has `FederationMaxBytes` of 1 MiB;
    - `eu` puts a 2 MiB object;
    - within `waitFederation`, `us`'s log holds exactly one Warn naming `OBJ_fed-packages` with the account storage, and still exactly one after 5 more passes;
    - `eu`'s `FEDM_eu_us` on `OBJ_fed-packages` still exists.
  - **`TestFederationMirrorLoss`** (unit, C17) table:
    - equal subject maps → 0, checked;
    - the mirror lacks `$KV.fed-config.history.1.2` → 1;
    - the mirror holds 2 of 3 messages on one `$O.fed-packages.C.<nuid>` → 1;
    - the mirror has an extra subject → 0;
    - mirror `LastSeq` below the source's → not checked;
    - a source with 10 001 subjects → not checked.
  - **`TestFederation_MirrorLossHealed`** (C17 test 1):
    - `us`'s mirrors of `eu`'s `OBJ_fed-packages` (one 3-chunk object) and `FED_CAPACITY_eu` are caught up;
    - delete one chunk message from the OBJ mirror and the only message of the capacity mirror. The KV mirror has `DenyDelete`, so it can't be used;
    - within `waitFederation`, each mirror gets a new `Created` and passes `mirrorEqualsSource`, and the log holds one loss Warn per stream;
    - delete another chunk inside the window: one more Warn, and `Created` stays the same.
  - **`TestFederation_DurableResetAheadHealed`** (C17 test 2):
    - while `us`'s KV mirror is caught up at `LastSeq` L, reset `FEDM_eu_us` by hand at `eu` to L+3, then put 5 history keys;
    - within `waitFederation`, `us`'s KV mirror passes `mirrorEqualsSource`, with every history key and `current`, whichever of NATS's retry, the C11 reset or a C17 heal came first;
    - at most one heal happens.
  - **`TestFederationHealth_Mirror`** (unit) table over successive infos:
    - an error, then the same error, logs one Warn;
    - then another error code logs a second Warn;
    - then `ok` logs one Info;
    - lag > 0 with the same `LastSeq` warns on the 3rd pass, not before;
    - lag > 0 with a growing `LastSeq` never warns.
- [ ] **Step 2: Run, expect FAIL:** `DT_CPUS=8 DT_BUILD=0 bash "$TEMP/dt.sh" E:/orchestrate/wt/norca-fed-f1d go test ./norca/ -run 'TestFederation_DurableNoProgressWarnsOnce|TestFederation_MirrorStorageFullWarnsOnce|TestFederationHealth|TestFederationMirrorLoss|TestFederation_MirrorLossHealed|TestFederation_DurableResetAheadHealed' -count=1 -timeout 25m`.
- [ ] **Step 3: Implement.** The doc comment of `federationHealth` covers three points:
  - why a full account shows only as a lag that doesn't shrink;
  - that a down region looks the same as a stuck durable, which is why nothing is deleted;
  - that readers above the mirrors are idempotent;
  - for the loss check: why the count matters for OBJ, and why only a successful answer may lead to a delete.
- [ ] **Step 4: Run, expect PASS** with the same line, plus `-run 'TestFederation_RegionDownKeepsMirrors'`. A region that is down warns once, and that is expected.
- [ ] **Step 5: Commit** `norca: report federation mirrors and durables without progress, and rebuild a mirror that lost a message`.

### Task 8: The closed limits and the R1 pin

**Files:**
- Test: `norca/norca/bus/federation_link_test.go`, `norca/norca/bus/federation_helpers_test.go`

**Interfaces:**
- Produces: the test helpers `rawLeaf`, `dialRawLeaf(t, port, user)`, `send`, `lmsg(subject, reply, hdr, data)`, `received()` and `isClosed()`, ported from `spike_f1d_test.go.txt:1109-1183`.
- Each forgery goes on a fresh raw leaf (S6). The tests assert on the streams and log whether the link was closed.

- [ ] **Step 1: Write the tests.**
  - **`TestFederationLink_ForeignConsumersRefused`** (F1d row).
    - Setup: `eu`'s KV source has `FEDM_eu_us` and `FEDM_eu_ap`, both are mirrored, and 3 puts have arrived.
    - Each check is sent from `us`'s `ConnectFederation` and from a raw leaf as `ap`:
      - `$JS.fed-eu.API.CONSUMER.CREATE.OBJ_fed-packages` with delivery to `$KV.fed-config.history.9.9` adds no consumer, and no region has `history.9.9`;
      - `…CONSUMER.DELETE.KV_fed-config.FEDM_eu_us` leaves the durable in place;
      - `…CONSUMER.RESET.KV_fed-config.FEDM_eu_us` with `{"seq":1}`, sent as `ap`, leaves `Delivered.Stream >= 3` and `us`'s message count unchanged;
      - `$JS.fed-us.API.CONSUMER.DELETE.FED_CAPACITY_us.FEDM_us_eu` leaves the durable in place.
  - **`TestFederationLink_ForeignDeliveriesRefused`** (F1d row).
    - A sniffer raw `ap` with `LS+` on `_NORCA_FEDD.>`, `_NORCA_FEDD.*.us.>`, `$JS.FC.>`, `$KV.>`, `norca.federation.>` and `>` stays connected.
    - While traffic flows between `eu` and `us`, it receives no `_NORCA_FEDD.<s>.<d>.…` and no `$JS.FC.<S>.FEDM_<s>_<d>.…` with `d != ap`.
    - A forged delivery `_NORCA_FEDD.eu.us.KV_fed-config` and a forged FC answer `$JS.FC.KV_fed-config.FEDM_eu_us.abcd` leave `us`'s `current` and `FEDM_eu_us`'s `AckFloor` unchanged.
  - **`TestFederationLink_KnownLimitReplyRead`** (R1, U2):
    - the sniffer `ap` subscribes to `_R_.>`;
    - `us` sends `PublishRequest($JS.fed-eu.API.STREAM.INFO.FED_CAPACITY_eu, inbox)`;
    - the sniffer sees the answer on an `_R_.…` subject, which is the pin;
    - forged answers on that subject and on `_R_.abcdef.ghijkl` leave `us`'s inbox with exactly one message.
- [ ] **Step 2: Run:** `go test ./norca/bus/ -run 'TestFederationLink_(ForeignConsumersRefused|ForeignDeliveriesRefused|KnownLimitReplyRead)' -count=1 -timeout 10m`, then the same with `-race` in the container.
- [ ] **Step 3: Commit** `bus: tests that the federation links refuse foreign consumers and deliveries, and pin the readable service answers`.

### Task 9: Clustered regions and TLS (C7, C16)

**Files:**
- Test: `norca/norca/federation_store_test.go`, `norca/norca/federation_mirror_test.go`
- Modify: if needed, extract the clustered setup of `TestFederation_StoreMoveKeepsMirrors` into the helper `startClusteredFederationRegion(t, p, region string, fed *config.FederationConfig, n int) []*Server`.

- [ ] **Step 1: Write the tests.**
  - **`TestFederation_StoreMoveKeepsMirrors`** also asserts:
    - after the move, the reconcile has made `FEDM_us_eu` again on `us`'s capacity and registry;
    - a capacity message of `us` published after the move reaches `eu`, and `mirrorEqualsSource` holds.
  - **`TestFederation_ClusteredDurableStepdown`** (C16 test 2):
    - `us` is a 3-server origin with R3 streams; `eu` is a single server.
    - `FEDM_us_eu` on `KV_fed-config` has two entries in `Cluster.Replicas`.
    - While `us` writes 50 history keys and a 72-chunk object, the test steps down the leader of `FEDM_us_eu` (`$JS.API.CONSUMER.LEADER.STEPDOWN.KV_fed-config.FEDM_us_eu`) and of `FEDM_us_eu` on `OBJ_fed-packages`.
    - `eu`'s mirrors pass `mirrorEqualsSource`: no loss, and no duplicate (equal message counts). The object reads back byte-equal.
  - **`TestFederation_ClusteredMirrorStepdown`:**
    - `eu` is the origin on one server; `us` has 3 servers.
    - While `eu` writes 50 history keys, the test steps down the stream leader of `us`'s `KV_fed-config` mirror.
    - `mirrorEqualsSource` holds, and `FEDM_eu_us` reaches `NumPending == 0`.
    - Each `us` server has its own `FEDLINK` leaf.
- [ ] **Step 2: Run:** `DT_CPUS=8 DT_BUILD=0 bash "$TEMP/dt.sh" E:/orchestrate/wt/norca-fed-f1d go test ./norca/ -run 'TestFederation_StoreMoveKeepsMirrors|TestFederation_ClusteredDurableStepdown|TestFederation_ClusteredMirrorStepdown' -count=1 -timeout 30m`.
- [ ] **Step 3: Run the TLS link tests:** `… -run 'TestFederation_LinksFormWithTLS|TestFederation_RefusedLeaves|TestFederation_SpokeRefusesWrongHub|TestFederation_SpokeDropsDistrustedHub|TestFederation_ReloadRevalidatesLinks|TestBusFederationTrust' -count=1 -timeout 20m`.
- [ ] **Step 4: Commit** `norca: tests of durable mirrors in clustered regions and after a store move`. The clustered mirror answers flow control from proposed state (`stream.go:3557, 3662-3670`), so an ack can run ahead of what a new leader holds. A gap that results is healed by C17 (Task 7), so the stepdown tests assert the complete end state (`mirrorEqualsSource` within `waitFederation`). A test may see one C17 heal, but not two.

### Task 10: The residual minors of F1 (C9)

**Files:**
- Modify:
  - `norca/norca/federation_streams.go`: the end of `reconcileFederation`, and the comments at `:330, :553`;
  - `norca/norca/bus/auth.go:250-272`;
  - `norca/norca/bus_kv.go:358-380`;
  - `norca/norca/structs/config/federation.go:188-212`.
- Test:
  - `norca/norca/federation_origin_test.go`;
  - `norca/norca/federation_mirror_test.go` (`federationStreamMarks`);
  - `norca/norca/bus/auth_test.go`;
  - `norca/norca/bus_kv_test.go`;
  - `norca/norca/structs/config/federation_test.go`.

**Interfaces:**
- **The old-origin state:** at the end of `reconcileFederation`, `if pass.discardOld == nil { s.federation.oldOriginState.Store(nil) }`.
- **The refusal log:**
  - add `Server.refusalSwept time.Time` and `const federationRefusalHosts = 1024`;
  - the sweep runs at most once per `federationRefusalInterval`;
  - with 1024 hosts recorded, a new host is logged at debug level and not recorded.
- **`func failureClass(err error) string`**, which `repeatedFailure.level` keys on. It is made of:
  - the `%T` of each error along `errors.Unwrap` (the first of a joined error);
  - the `ErrorCode` of a `*jetstream.APIError`;
  - the innermost text, with each run of digits replaced by `#`.
- **`validateLeafAddress`** parses `url.Parse(LeafURLScheme + addr)`:
  - it refuses a user, a path, a query, a fragment, an empty `Hostname()`, or a `Port()` outside 1-65535;
  - it keeps the whitespace and scheme errors.
- **The two comments** drop "mirror lags" and say "a mirror behind its source".

- [ ] **Step 1: Write the failing tests.**
  - **`TestFederation_OldOriginStateResets`:** `noteOldOriginState("closed")` is true, and is true again after a pass that never asks the gate.
  - **`TestAuth_FederationRefusalLogCapped`:**
    - 1100 hosts in one interval give 1024 warnings and 76 debug lines, and the map holds at most 1024 entries;
    - after the interval, one call sweeps the map and a new host warns.
  - **`federationStreamMarks`** reads `MetaFederationSourceGeneration` for mirrors, and its users assert the value is not empty.
  - **`TestRepeatedFailure_Level`** rows:
    - `fmt.Errorf("pass %d: %w", n, errA)` for n = 1..5 is one class;
    - `errA` and then `errB` start the count again;
    - two 10039 `APIError`s with different descriptions are one class.
  - **`TestFederationConfig_Validate`** rows:
    - `host:4652/x`, `host:4652?a=1`, `host:4652#f`, `nats-leaf://u@h:1` and `h:0` are refused;
    - `[::1]:4652` and `nats-leaf://h:4652` are accepted.
- [ ] **Step 2: Run, expect FAIL:**
  - `go test ./norca/bus/ -run TestAuth_FederationRefusal -count=1 -timeout 2m`
  - `go test ./norca/structs/config/ -run TestFederationConfig_Validate -count=1 -timeout 2m`
  - `DT_CPUS=8 DT_BUILD=0 bash "$TEMP/dt.sh" E:/orchestrate/wt/norca-fed-f1d go test ./norca/ -run 'TestFederation_OldOriginStateResets|TestRepeatedFailure_Level|TestFederation_RegionDownKeepsMirrors' -count=1 -timeout 15m`
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run, expect PASS** with the same lines. Then run everything once:
  - `… go test ./norca/ -run 'Federation|BusFederation|RepeatedFailure' -count=1 -timeout 60m`
  - `… go test -race ./norca/bus/ -run 'Federation|Auth_|Bus_' -count=1 -timeout 20m`
- [ ] **Step 5: Commit** `norca, bus: the residual minors of the federation links`.
- [ ] **Step 6: Before the push,** run `go vet ./...`, `gofmt -l .` and `golangci-lint run ./...` from `norca/`. Then push `feat/federation-f1d`.
