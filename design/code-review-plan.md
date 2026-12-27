<!--
SPDX-FileCopyrightText: 2026 Norca contributors
SPDX-License-Identifier: MPL-2.0
-->

# Code review plan: the `norca` directory

Status: in progress; the stages 1 to 6 (B01 to B25) are reviewed. Written 2026-12-20 against `origin/main` d100d4dcf.
The maintainer decided the open questions on 2026-12-20 (section 12). The UI track is deferred: it comes last, on a separate request.
Updated 2026-12-21: the rebalancer is in the plan (decision D12): block B25, link block K2, links N21 and N22, and its files in the blocks of section 3.4. Its numbers are from `origin/main` 2cc276d95 with the branch of rebalancer phase 2; the numbers of the other blocks are still from d100d4dcf and are counted again before the review starts (section 13).
Updated 2026-12-22: the review of the scheduler and of the calculations around it runs **first**, by its own plan: [scheduler-review-plan.md](scheduler-review-plan.md). It covers B18 as a whole, and the calculations in B07, B09, B15, B16, B19, B21, B25 and S3 to S6. When these blocks are reviewed here, the covered formulas are taken as given (contracts used) and only read again where the code changed since; the rest of the blocks is reviewed as planned. Which files are covered and what is left for each block is in section 8 of that plan. The session numbers below do not contain this yet.
Updated 2026-12-27: the blocks B01 to B17 and B19 to B25 are reviewed, and most of their findings are fixed; the state of each is in [code-review/INDEX.md](code-review/INDEX.md). B18 was covered as a whole by the scheduler review (SR0 to SR11) and has no file of its own; what section 8 of that plan leaves for it (the changes since, the link N18, and logging, tracing, metrics names and the API of the package) is done together with S3. Next is stage 7 (S1 to S8). The UI blocks stay deferred. The state of each block is the last column of the block list.

This plan covers a full, bottom-up review of the `norca` directory. The review looks for logic defects, code defects and runtime defects. It moves block by block, from the foundations up. A block is reviewed only on stable code, and every block is read together with its links to the earlier blocks.

The block list in machine-readable form is [code-review-blocks.csv](code-review-blocks.csv). The scripts that made the numbers are in [code-review-tools/](code-review-tools/) (section 13).

## Contents

1. Scope and size
2. The method
3. The dependency picture
4. The links that are not imports
5. Stages
6. The block list
7. The checklist per block
8. Findings: format and place
9. Generated code, the UI, the e2e tests and the test helpers
10. Tooling per block
11. Estimate
12. Decisions
13. How the numbers were made

---

## 1. Scope and size

The `norca` directory holds the Go module `github.com/bacanoo-io/norca/norca` and seven modules of its own:

| Module | Directory | Imported by the main module |
| --- | --- | --- |
| API client | `api` | yes (replace `./api`) |
| Upstream API stand-in | `compat/upstreamapi` | yes (aliases the API types for consul-template) |
| External service spec | `helper/externalspec` | yes |
| Resource spec | `helper/resourcespec` | yes |
| HCL2 job parser | `jobspec2` | yes |
| Controller SDK | `controller` | no (uses `api`) |
| Build tools | `tools` | no |

The Ember UI is in `ui/`.

Counted with `go list` for linux, windows and darwin together, and with a line count of every `.go` file (section 13):

| What | Amount |
| --- | --- |
| Packages | 321 |
| Non-test Go files | 1,908 |
| Test Go files | 1,512 |
| Hand-written non-test lines | 495,697 |
| Generated non-test lines | 498,623 |
| Test lines | 484,908 |
| UI app (JS, HBS, SCSS) | about 76,000 lines, plus 11,900 lines of Mirage and 48,600 lines of UI tests |

The directory also holds non-Go files: build files and scripts (`GNUmakefile`, `Dockerfile`, `Vagrantfile`, `scripts/`, `dev/`), reviewed in B05, and documentation (`contributing/`, `integrations/`, the changelogs), which this plan does not review.

Half of the non-test lines are generated. One file alone, `norca/structs/structs.generated.go`, has 471,000 lines of msgpack codec. The review reads the hand-written half. Generated code is reviewed through its generator and its inputs (section 9).

Outside the scope:
- **The `rigger` modules in `../rigger`.** The server, the agent and the CLI import them (about 48,000 non-test lines). This plan treats them as a third-party dependency whose contract is checked at the use site (blocks S8, A1, L3). Rigger gets a plan of its own later (decision D2, section 12).
- **The UI in `ui/`.** It will still change, so its review comes last and starts only on a separate request (decision D3). Its blocks U1-U4 are kept in section 6, under "Deferred: the UI track", so that the track is ready when it is asked for. They are not in the stages or the estimate.

## 2. The method

### 2.1 What a block is

A block is a set of packages, or a set of files of one large package, that one reviewer reads as a unit. It has:

- one concern (for example "the state store tables of the Norca features");
- a size of roughly 10,000 to 25,000 hand-written non-test lines. A few blocks are smaller because their concern is narrow and risky (the FSM, the secret store core, the local storage engines);
- a list of the earlier blocks it depends on;
- the links to check from its side.

A block is read with its tests. Tests are not reviewed line by line. The reviewer reads them to learn the intended behaviour and to see what is not covered.

### 2.2 The order rule

A block comes only after every block it depends on.

- "Depends on" means a production import of a package in the other block. Test-only imports do not count for the order. They are listed in the CSV (`test_only_deps`) because they matter for test runs: the client tests start a server, so a failing client test may come from a server block.
- For a split package, the parts are ordered so that the fewest name references point forward (section 3.3). A later part depends on all earlier parts of the same package.
- A non-import link adds an order dependency when both ends must be stable before the link can be checked (blocks K1, K2, E1).

The CSV column `depends_on_all` lists the full set. `depends_on_direct` lists the transitive reduction. The script checks the rule: no block depends on a later block.

### 2.3 What "stable" means

A block is stable when:

1. every finding of the block is fixed (the fix is merged, with a test where a test can show it, and its impact on the upper blocks is checked, section 2.7), or parked with a decision of the maintainer (the reason and the date are in the findings file), or rejected with a reason;
2. the tooling baseline of the block (section 10) is clean, or every remaining warning is itself a recorded finding;
3. its findings file lists the contracts it offers to later blocks (section 8.2).

A later block may rely on what a stable block's contract list says. It still checks that the earlier block's behaviour fits its own use (section 7.5).

### 2.4 A defect found later in a stable block

When the review of a later block X finds a defect in an earlier, stable block Y:

1. The finding is written into the findings file of Y, with "found during X". Its id is a Y id.
2. Y goes back to the state "reopened". The defect is fixed in Y, not worked around in X.
3. The impact check of section 2.7 runs for the fix. The blocks between Y and X that depend on Y and are already stable are checked again, for that change only. The CSV column `depends_on_all` gives the set: every block that lists Y and comes before X. The re-check reads the changed functions and their callers in those blocks; it is not a new review.
4. Y is stable again when the fix is merged and the re-checks are done. X goes on meanwhile, against the fixed contract.

A contract change (a new error value, a changed invariant) is written into Y's contract list, so later blocks see it.

### 2.5 Links

Every block is checked together with the earlier blocks it uses: how it calls them, which of their contracts and invariants it relies on, whether it keeps them, and whether the earlier block's behaviour fits this use.

A link that is not an import (an RPC, a Raft log entry, an event, a config value) is checked in the later of its two ends. At that point the earlier end is stable. When the two ends sit in parallel tracks (the server and the client), a link block (K1) joins them after both tracks are done. Section 4 says where each link is checked.

### 2.6 A session

A session is one reviewer with one fresh working context. In one session a reviewer reads about 5,000 hand-written non-test lines with their tests and links, runs the block's tools and writes the findings. That is about half a day of focused work, or one agent run with a clean context. The size is checked again after stage 1 (decision D6).

**The reviewer:** every review session runs as an agent on Opus 5.6 (`claude-opus-5-6`) at medium effort (decision D10). A session that needs more, for example a block with cryptography or a hard concurrency question, asks the maintainer first.

A block gets one extra session when it is a link hub, needs a generated-code check, holds cryptography, is a leader-side controller with hard concurrency (B25), or has weak tests (at least 2,000 non-test lines and fewer test lines than 40 % of them).

### 2.7 The impact of a fix on the upper blocks

A fix in a low-level block can change the behaviour that the blocks above it rely on, also when the fix is right. So every fix in a block that other blocks depend on gets an impact check before it is merged (decision D11):

1. **What changed for the callers.** The fix commit is compared against the contract list of its block (section 8.2): a changed return value or error, a new or removed check, a changed invariant, ordering, locking, timing, a default, a field in the stored or wire format.
2. **Who uses it.** The callers of the changed functions and types are listed across the whole module (`gopls` references or `go run code-review-tools/xref.go`), together with the non-import links of section 4 that pass through the change (RPC, the state store, the event stream, the HTTP API, files on disk). The CSV column `depends_on_all` gives the blocks to look in.
3. **The callers are read for the change.** For each caller: does it still work with the new behaviour, did it depend on the old (wrong) behaviour, does it now handle a case it never saw before (a new error, a refused input). A caller in a stable block that needs a change is a finding of its own block (section 2.4). A caller in a block not reviewed yet gets a note in that block's row of the findings index, so its reviewer reads it with the change in mind.
4. **The tests of the callers run.** The fix runs the tests of its own block and of the dependent packages that use the changed code (`go test` of those packages, `-race` where the change touches concurrency).
5. **It is written down.** The finding gets an `Impact:` line: the contract change (or "none"), the callers checked, the blocks touched and the tests run. A contract change also goes into the block's contract list.

A fix whose impact reaches many blocks, or changes a stored or wire format, is decided with the maintainer before it is merged.

## 3. The dependency picture

### 3.1 Layers

The longest import chain inside the `norca` directory has 24 levels (level 0 to 23). The packages with no internal imports (level 0) are the helpers, `lib/...`, `acl`, `version`, `ci`, the protobuf packages and the uBixVault subtree. The main package is at level 23.

The real order differs from the intuitive one in a few places. The plan follows the real one:

| Edge | What it means for the order |
| --- | --- |
| `norca/structs` imports `plugins/shared/structs`, `command/agent/host`, `command/agent/pprof` | These three go into the first block (B01), with the helpers. |
| `norca/structs/config` imports `helper/tpmkey`; `helper/tlsutil` imports `norca/structs/config` | TPM keys are a foundation; the shared config types come after the model. |
| `norca/state` imports `norca/mock` and `helper/testlog` in non-test code (`state/testing.go`) | The test fixtures (B14) come before the state store. |
| `plugins/drivers` imports `client/allocdir` and `client/structs` | The driver interface (B20) comes after the client base (B17). |
| `client/structs` imports `client/pluginmanager/csimanager` | The client structs sit in the client base block, not with the model. |
| The server package `norca/norca` imports `client/structs`, `client/taskenv`, `command/agent/consul` and the autoscaler | The server comes after the driver interface (B20) and the autoscaler (B21). |
| `client/fingerprint` imports `command/agent/consul` and `client/allocrunner/netpolicy` | Network policy goes into the client base block. |
| `helper/pluginutils/catalog` imports every built-in driver | The catalog comes after the drivers (B23). |
| The client imports the server package only in tests | The server track and the client track are independent. They run in parallel (stages 6 to 8). |

### 3.2 Facts for the test runs

- CI runs the unit tests of a subset only: `acl`, `client/allocrunner/netpolicy`, `client/mtlsproxy`, `helper/...`, `jobspec/...`, `lib/...`, `norca/state/...`, `norca/structs/...`, `scheduler/...`, `secretstore/...`, `version/...`, the submodules, and a few server tests under the `codegen_generated` tag. The tests of the server package, of `client/...`, `command/...` and `drivers/...` do not run in CI. Their state is unknown. The first run of each block records which tests fail on `main` (section 10.3).
- CI has no race-detector run for the `norca` module. Only the Rigger modules run with `-race`.
- CI runs golangci-lint only for Rigger. The `norca` module has a `.golangci.yml` (govet, staticcheck, gocritic, bodyclose and others), but its baseline is not known.
- The release build (tags `ui codegen_generated release`) links `norca/mock`, `testutil`, `ci` and `helper/testlog` into the binary. The `testing.go` files of `norca/state`, `norca`, `client/config`, `command/agent/testagent.go` and `command/agent/consul/structs.go` pull them in. Block B14 decides whether that is intended.

### 3.3 How the large packages are split

Seven packages are larger than a block or hold several concerns. They are split by file name (rules in `blocks.py`, `SPLIT`). The test files go with the part whose file name they extend (`job_endpoint_hook_test.go` goes with `job_endpoint_hook*.go`).

The order of the parts comes from a name-based cross reference (`xref.go`): for each pair of parts, how often files of one part use the top-level names of the other. The order with the fewest forward references was chosen.

| Package | Parts in order | Forward references left |
| --- | --- | --- |
| `norca/structs` (46,462) | B07 core model, B08 services/CSI/ACL/diff/events, B09 Norca platform types | 504 of 2,434 |
| `norca/state` (18,111) | B15 schema and core tables, B16 Norca tables | 152 of 1,487 |
| `norca` server (105,978) | S1 core, S2 security, S3 evaluation pipeline, S4 job and service endpoints, S5 FSM, S6 platform endpoints, S7 backup and restore, S8 releases and Rigger | 1,921 of 9,359 |
| `command/agent` (25,446) | A1 agent core and config, A2 HTTP server and handlers | 94 of 662 |
| `command` (52,119) | L1 core and workload commands, L2 security and resource commands, L3 operator and platform commands with the registry and `main` | 49 of 3,026 |
| `client` | not split (11,359, one block C4) | |
| `scheduler` | not split (13,084, one block B18) | |

The FSM (S5) comes after the endpoint parts S1 to S4 because it calls into the evaluation broker, the blocked evaluations and the endpoints' helpers (134 + 82 references). This also places the Raft link well: the FSM block checks the log entries written by S1 to S4, which are stable then, and S6 to S8 check theirs against the stable FSM. The order with S6 before S5 has 6 fewer forward references; the plan keeps S5 first for the Raft link.

### 3.4 The rebalancer across the blocks

The rebalancer moves allocations off fragmented nodes by draining them, and moves the `ephemeral_disk` data of a migrating allocation through the server or directly between the clients. Its own package is block B25. Its other files sit in the blocks of their packages and are read there with the rest of the block. Link block K2 reads the feature as one, after both tracks (section 6). The spec is `design/rebalancer.md`; the reviewers check the code against its rules R1 to R13 and its decisions.

| Part | Files | Block |
| --- | --- | --- |
| Types: plan, skip kinds, events, status, drain meta keys | `norca/structs/rebalance*.go`, `rebalancer_status.go`; `DrainMetadata` in `structs.go` | B09; B07 |
| Migration settings | `norca/structs/config/alloc_migrate.go`; `client/config/alloc_migrate.go`, `client/config/drain.go` | B10; C1 |
| Event topic `Rebalance` | `norca/stream/topics_rebalance.go` | B12 |
| Drain ownership rules at apply time (`CheckRebalanceDrainUpdate`, the start guard, `SelfDrainMarkApplies`, the `CountedStartedAt` carry, the takeover strip) | `norca/state/state_store.go` | B15 |
| Snapshot request types | `client/structs/alloc_snapshot.go` | B17 |
| Migrate hints | `scheduler/migrate_hint.go`, `scheduler/stack.go`; `norca/drainer/migrate_hint.go`, `norca/drainer/watch_jobs.go` | B18; B19 |
| The controller: config, view builder, planner, loop, supervision, manual move, status report | `norca/rebalancer` | B25 |
| Server glue: leadership set-up, the applier with the rebalancer's secret, the operator endpoints, the snapshot relay | `norca/rebalancer_server.go`, `operator_rebalancer_endpoint.go`, `client_alloc_snapshot.go`; the drain marks in `node_endpoint.go` | S3 |
| Job hook | `norca/job_endpoint_hook_rebalance.go` | S4 |
| Raft apply of drain updates | `norca/fsm.go` | S5 |
| Data migration on the client | `client/allocwatcher`; `client/allocrunner/migrate_hook.go`; `client/alloc_migrate_listener.go`, `client/alloc_snapshot.go`, `client/drain.go` | C1; C3; C4 |
| Agent config and HTTP | `command/agent/config_rebalancer.go`; `command/agent/operator_rebalancer_endpoint.go` | A1; A2 |
| API client | `api/operator_rebalancer.go`, `api/nodes.go` | B04 |
| CLI | `command/job_status_rebalance.go`, `command/node_status.go`; `command/operator_rebalancer*.go` | L1; L3 |
| UI | `ui/app/components/rebalancer`, `components/clients/drain-origin.*`, `components/jobs/placement.*`, `models/drain-metadata.js` | U3 (deferred) |

The lab case `rebalance` of `norca-lab` runs the feature on VMs; like the e2e suites, it is outside this plan. Later phases of the rebalancer (the scoring weights, the evaluation on an observer) join B25 and K2 when they are built.

## 4. The links that are not imports

These links tie blocks together that do not import each other. Each is checked from both ends. "Defined" is where the contract lives. "Checked" is the block where the link review happens, against the stable earlier end.

| Id | Link | Contract (defined in) | End 1 | End 2 | Checked in |
| --- | --- | --- | --- | --- | --- |
| N1 | Wire encoding: msgpack (`structs.MsgpackHandle`, `codec` tags, the generated codec) and JSON (`structs.JsonHandle`, `json` tags) | B07-B09, B01 (`helper/codec`) | every RPC sender | every RPC receiver | B07-B09 (the tags and the generator), then every endpoint block for its own types |
| N2 | Server RPC: 45 endpoint structs registered in `setupRpcServer`, `structs.RPCInfo`, `QueryOptions`, `WriteRequest`, `QueryMeta`, forwarding to the leader and to regions, blocking queries (`rpcHandler.blockingRPC`) | B07, B08, B10 (`helper/pool`, connection prefixes in B01 `helper/connprefix`) | callers: client (C4), agent (A1, A2), other servers (S1) | S1 (dispatch, forwarding, rate limits), S2-S8 (each endpoint) | S1-S8 for the server end; K1 for every client call; A2 for every HTTP-to-RPC call |
| N3 | Client RPC: the 6 client endpoints (`ClientStats`, `ClientCSI`, `FileSystem`, `Allocations`, `Agent`, `NodeMeta`) the servers call over the node connection; 7 streaming RPCs on the servers (`FileSystem.Logs`, `FileSystem.Stream`, `Allocations.Exec`, `Agent.Monitor`, `Event.Stream`, `Operator.SnapshotSave`, `Operator.SnapshotRestore`), the first four of them also on the clients | B07, B17 (`client/structs`) | S3 (`client_*_endpoint.go`), S1 (`client_rpc.go`) | C4 (`client/rpc.go` and the endpoints) | K1 |
| N4 | Raft log entries: about 120 `MessageType` values, `raftApply` and `raftApplyFuture`, the `IgnoreUnknownTypeFlag` | B07 (`MessageType`), S1 (`raftApply`) | writers: S1-S4, S6-S8 | FSM `Apply` (S5) and the state store methods (B15, B16); offline reader `helper/raftutil` (A1) | S5 for the writers in S1-S4; S6, S7, S8 for their own writers; A1 for `raftutil` (its generated `msgtypes.go` must list every type) |
| N5 | FSM snapshots: about 55 `SnapshotType` record kinds, `Persist` and `Restore`, the restore reconcile entries | S5 | `nomadSnapshot.Persist` (S5) | `Restore` (S5) with `StateStore.Restore` (B15, B16); backup archives (B19 `norca/backup`, S7); `helper/snapshot` (B02) | S5 (persist versus restore, every table); S7 (backup and restore paths) |
| N6 | State store schema: about 52 memdb tables (30 in `schema.go`, the rest registered by `init` in the Norca table files), their indexes, the `index` table | B15, B16 | writers: FSM (S5) | readers: scheduler (B18), watchers and backup (B19), autoscaler (B21), every server part, the event publication (B15) | B15 and B16 (schema against indexers and queries), then every reader block for its queries and for the rule "never change an object read from the store" |
| N7 | Event stream: 31 topics, `eventsFromChanges` and `tableEventFromChange` (state), `stream.EventBroker` with ACL checks | B08 (`event.go`, `event_topics.go`), B12 (`norca/stream`), B15, B16 | producers: the state store change tracker (B15, B16), server-side publishers (S6) | consumers: `Event.Stream` RPC (S4 `event_endpoint.go`), HTTP `/v1/event/stream` (A2), `api` (B04 `event_stream.go`, `event_topics.go`), CLI (L3), UI (U1), controller SDK (B06) | B15 and B16 (every write emits its event), S4 (topic ACL filter), A2 (HTTP framing and the `api` types), U1 |
| N8 | HTTP API: about 150 routes in `command/agent/http.go`, the `api` module types, the `Api*ToStructs` converters (`ApiJobToStructJob` and kin), blocking query headers, error codes | A2 and B04 | server end: A2 | client ends: `api` (B04), CLI (L1-L3), controller SDK (B06), `compat/upstreamapi` (B04), UI (U1) and Mirage (U1), e2e (E1), `internal/testing/apitests` (A2) | A2 against B04 (every route, every converter field); L1-L3, U1, E1 for their own use |
| N9 | Plugin gRPC: 14 `.proto` files (base, driver, device, hclspec, shared structs, executor, logmon, docker logger, the four autoscaler plugin protos), the go-plugin handshake (`helper/pluginutils/loader`) | B01, B13, B20, B21, B22 | plugin side (driver, device, logmon, executor, docker logger, external autoscaler plugins) | host side (driver manager, device manager, task runner, autoscaler) | B13 (base, device, logmon, docker logger: both ends), B20 (driver proto: both ends), B22 (executor: both ends), B21 (autoscaler plugins), B23 (driver and device managers), C2 (task runner use of drivers and logmon) |
| N10 | CSI: the CSI gRPC spec to external plugins, the CSI node and controller RPCs between server and client | B13 (`plugins/csi`), B08 (CSI structs) | `client/pluginmanager/csimanager` (B17), `csi_hook` (C3) | server `csi_endpoint.go`, `client_csi_endpoint.go` (S3, S4), `volumewatcher` (B19) | B17 (plugin client), K1 (server to client) |
| N11 | Agent configuration: HCL parse (`ParseConfigFile`, `LoadConfig`), `DefaultConfig`, `Config.Merge`, `convertServerConfig` to `norca.Config`, `convertClientConfig` to `client/config.Config`, `convertNorcaServerBlocks`, the shared config types, plugin config, reload | A1, B10 (`norca/structs/config`) | A1 | S1 (`norca/config.go`), C1 (`client/config`), B20 (plugin loader), B10 (TLS, telemetry, Vault, Consul types) | A1: every field parsed, merged, defaulted, converted and consumed; reload path against S1 and C4 |
| N12 | Client state database on disk: `client/state.StateDB` (BoltDB and Badger), its buckets and versions | B24 | writers: alloc runner (C3), task runner (C2), driver and device managers (B23), check store (B24), dynamic plugins (B17) | reader: client restore at start (C4) | B24 (schema, upgrade), C2 and C3 (each persisted value round-trips), C4 (restore order) |
| N13 | System bus: embedded NATS with JetStream, subjects `norca.<region>...`, accounts and JWT auth, the Consul KV bucket | B12 (`norca/bus`), B02 (`helper/consulkv`) | server: B12, S6 (`bus_*.go`), S2 (`consul_kv_*.go`) | client: C4 (`client/bus.go`), C1 (`client/consulcompat`); metrics reports (C4 `taskgroup_usage*.go`, B20 `client/appmetrics`) read by B12 (`norca/metricsstore`) and B21 | B12 (server side), S6 and S2 (server publishers), K1 (client publishers and readers) |
| N14 | Workload identity and tokens: JWTs signed by the server keyring, verified by the client and by the compatible APIs | S2 (`encrypter.go`), B10 (`lib/auth/jwt`) | S2 | C2 (`identity_hook`), C1 (secrets, Vault and Consul compatible APIs), B11 (`norca/seal` for key protection) | K1 |
| N15 | Native mTLS: the region CA, the link CA, certificates, Envoy sidecar configuration | S2 (`mtls_ca.go`, `mtls_link_ca.go`, `certificate_*.go`), B04 (`api/mtls`, `linkca`) | S2 | C1 (`client/mtlsproxy`), C2 (`mtls_hook`, `mtls_envoy_hook`), L2 (CLI) | K1 (server to client), L2 (CLI) |
| N16 | Secret delivery: secrets, secret engines, leases | S2 (`secrets_*.go`), B03 and B19 (`secretstore`) | S2 | C1 (`client/secrets`, `client/vaultcompat`), C2 (`secret_hook`, `template`) | K1 |
| N17 | Backup archives: the backup manifest and object layout in S3-compatible stores and directories | B19 (`norca/backup`) | B19 (writer) | S7 (restore, browse), L3 (`operator backup`), U4 (backups UI) | S7, then L3 and U4 |
| N18 | Scheduler interfaces implemented elsewhere: `scheduler.State` (by the state store snapshot), `scheduler.Planner` (by the server worker) | B18 | B15 (state snapshot) | S3 (`worker.go`, `plan_apply.go`) | B18 (against B15), S3 (plan submit, refresh index, partial commits, eval updates) |
| N19 | Client hook interfaces: `RunnerHook` and kin, `TaskHook` and kin, the driver `DriverPlugin` interface | B24 (`client/allocrunner/interfaces`), B17 (`taskrunner/interfaces`), B20 (`plugins/drivers`) | the hooks (C2, C3) | the runners (C2, C3), the drivers (B22, B23) | C2, C3, B22, B23 |
| N20 | Rigger library and its stack and operation records | `../rigger` (out of scope) | S8, A1 (`config_rigger.go`), L3 (`rigger` commands) | Raft (S8 writers, S5 FSM), HTTP (A2) | S8, A1, L3 |
| N21 | Drain ownership: the drain meta keys `norca.rebalance.*`, the rebalancer's secret and the self-drain mark `node:<node ID>` set by `Node.UpdateDrain`, `LastDrain` and `CountedStartedAt`, the checks at apply time, the `Rebalance` event topic | B09, B15 | writers: B25 (through the applier of S3), S3 (`Node.UpdateDrain`), C4 (the shutdown drain and its restore), operators through A2 and L1 | readers: B25 (supervision, cooldown, restore), S5 (apply), the status and events read by A2, L1, L3, U3 | B15 (the rules), S3 (the endpoint), K2 (the whole cycle) |
| N22 | Allocation data migration: the migrate hint, the snapshot RPC and the server relay, the direct mode with the migrate listener, the tar stream of the allocation directory | B17 (`client/structs/alloc_snapshot.go`), B10 and C1 (settings) | sender: C4 (`alloc_snapshot.go`, `alloc_migrate_listener.go`) | receiver: C1 (`client/allocwatcher`), C3 (`migrate_hook.go`); relay: S3 (`client_alloc_snapshot.go`); hints: B18, B19 | K1 (the RPCs), K2 (the whole path) |

## 5. Stages

A stage groups the blocks of one layer or a few. Inside a stage, the blocks without a dependency between them can be reviewed in parallel. Stages 6 and 8 (the client track) run in parallel with stage 7 (the server track).

| Stage | Name | Blocks | In parallel | Sessions |
| --- | --- | --- | --- | --- |
| 1 | Foundations | B01, B02, B03, B04, B05 | B01, B03, B04, B05 at once; B02 after B01 | 14 |
| 2 | Data model and spec parsers | B06, B07, B08, B09 | B06 next to the chain B07 then B08 then B09 | 17 |
| 3 | Shared services on the model | B10, B11, B12, B13, B14 | B10, B12, B13 at once; B11 and B14 after B10 | 11 |
| 4 | Persistence and client base | B15, B16, B17 | B17 next to the chain B15 then B16 | 9 |
| 5 | Server subsystems and the driver interface | B18, B19, B20, B21, B25 | all five at once | 14 |
| 6 | Client track, part 1: drivers and local state | B22, B23, B24 | chain B22, B23, B24 | 7 |
| 7 | Server track: the server package | S1 to S8 | chain S1 to S8 | 28 |
| 8 | Client track, part 2: client services, runners, agent | C1, C2, C3, C4 | chain C1 to C4 | 12 |
| 9 | Joining the tracks | K1, K2, A1, A2 | K1 and K2 next to the chain A1 then A2 | 14 |
| 10 | Consumers of the HTTP API: the CLI | L1, L2, L3 | chain L1, L2, L3 (see below) | 13 |
| 11 | End to end | E1 | | 3 |

The UI blocks U1-U4 are not in a stage: the UI track is deferred and starts on a separate request (section 1). When it starts, it reads the stable HTTP contract of A2 and K1, like the CLI.

With unlimited reviewers, the longest chain is 79 sessions: B01, B07, B08, B09, B10, B14, B15, B16, B21, S1 to S8, A1, A2, L1, L2, L3. The server package is the critical path. With two reviewers, one on the server track and one on the client track, the review takes about 80 to 85 sessions of calendar time.

L2 and L3 may run in parallel after L1 if a second reviewer is free: L3 uses 142 names of L2, which L3's reviewer checks at the end.

### 5.1 The first three stages in short

- **Stage 1, foundations (14 sessions).** The helpers and libraries with no internal imports: `acl`, path containment, redaction, TPM keys, user pools, connection prefixes, the shared plugin types (B01). The local storage engines: Badger, the Raft store on Badger, Raft snapshots, the time-series store, the Consul KV mapping (B02). The uBixVault subtree of the secret store with `tools/ubixsync` (B03). The `api` module (B04). The build tools and the generators (B05).
- **Stage 2, data model and spec parsers (17 sessions).** `norca/structs` in three parts: the core model of jobs, nodes, allocations and resources (B07, with the codec generator), services, CSI, ACL objects, diff and events (B08), the Norca platform types (B09). In parallel: `jobspec`, `jobspec2`, the external service and resource specs, and the controller SDK, all on top of `api` (B06).
- **Stage 3, shared services on the model (11 sessions).** The shared config types, TLS, the RPC connection pool, telemetry and auth methods (B10). Admission, object schemas, the seal and the secret engines (B11). The system bus, the event broker and the metrics store (B12). The plugin SDK: base, device, CSI client, logmon, docker logger (B13). The test fixtures that production code imports (B14).

## 6. The block list

Numbers: hand-written non-test lines / test lines (test ratio); generated lines in brackets. "Contracts used" names what to check from this block's side. "Links" names the non-import links of section 4 checked here. Sessions follow section 2.6.

### Stage 1: foundations

#### B01 Core helpers and libraries

- **Packages:** `acl`, `ci`, `version`, `helper` (root), `helper/{args, broker, bufconndialer, clienv, codec, connprefix, constraints/semver, crypto, defaultroute, discover, diskusage, envoy, escapingfs, escapingio, flags, flatmap, gated-writer, grpc-middleware/logging, ipaddr, iterator, logging, mount, noxssrw, pointer, redact, stats, subproc, telemetry/otlptest, testlog, tpmkey, tpmkey/tpmtest, useragent, users, users/dynamic, uuid, winsvc}`, `lib/{cpuset, file, kheap, lang}`, `client/lib/{cpustats, fifo, nsutil, streamframer}`, `command/agent/{host, monitor, pprof}`, `drivers/shared/capabilities`, `plugins/base/structs`, `plugins/shared/hclspec`, `plugins/shared/structs` (+ `proto`).
- **Size:** 11,521 / 9,785 (0.85); [1,600 protobuf]. **Sessions:** 3.
- **Depends on:** nothing.
- **Contracts used:** standard library and third-party only. Record the contracts offered: the ACL decision rules of `acl.ACL` (deny wins, management, namespace globs, `AllowNamespaceOperation` and kin); `escapingfs.PathEscapesAllocDir`, `PathEscapesSandbox`, `PathEscapesAllocViaRelative` (symlinks, `..`, absolute paths); the copy depth of `helper.CopySlice`, `DeepCopyMap`, `CopyMapOfSlice`; `helper.NewSafeTimer` and `NewStoppedTimer`; `uuid.Generate` (random source); the redaction rules of `helper/redact` and `URLSecrets`; the connection prefix bytes of `helper/connprefix`; the UID and GID pool of `helper/users/dynamic`; the attribute units of `plugins/shared/structs`.
- **Links:** half of N9 (the shared plugin types and `hclspec` proto).
- **Risk focus:** security boundary (`acl`, path containment, `noxssrw`, `redact`, `tpmkey`); numeric limits (`cpuset`, `kheap`, `stats`, attribute units); platform code (`fifo` on Windows, `nsutil` on Linux, `winsvc`, `command/agent/host`, TPM on Linux); concurrency (`broker`, `gated-writer`, `streamframer`).

#### B02 Local storage engines

- **Packages:** `helper/badgerdb`, `helper/raftbadger`, `helper/snapshot`, `helper/consulkv`, `internal/tstorage` (+ `internal/encoding`, `internal/syscall`, `internal/timerpool`).
- **Size:** 4,844 / 3,147 (0.65). **Sessions:** 1.
- **Depends on:** B01.
- **Contracts used (B01):** `diskusage`; the copy helpers.
- **Contracts offered:** the Raft `LogStore` and `StableStore` semantics of `raftbadger` (index gaps, `DeleteRange`, sync on write, close); the snapshot archive format and its checksums (`helper/snapshot`); the time-series insert and select semantics and the retention of `tstorage`; the key mapping of `consulkv` and its backup export format.
- **Links:** half of N5 (snapshot archive), half of N13 (KV bucket layout).
- **Risk focus:** persistence (crash in the middle of a write, fsync, partial files, file locks), resource lifecycle (Badger value log GC, open files, memory-mapped files in `tstorage`), numeric limits (timestamps, overflow of indexes), platform code (`tstorage/internal/syscall`, Windows file locking).

#### B03 Secret store core (uBixVault subtree)

- **Packages:** `secretstore/ubix/internal/{audit, barrier, core, database, kv, seal, shamir, snapshot, storage, storage/storagetest, token, transit}`, `secretstore/ubix/export/*` (facades generated by `tools/ubixsync`), `tools/ubixsync`.
- **Size:** 5,549 / 4,768 (0.86); [359 generated facades]. **Sessions:** 3 (cryptography).
- **Depends on:** nothing inside the `norca` directory.
- **Contracts offered:** the seal and unseal state machine of `core`; the barrier encryption (key derivation, nonces, key rotation, authenticated data); Shamir split and combine (thresholds, share count limits); token lifetimes; transit key versions; the storage interface and its error values.
- **Links:** none outside; `tools/ubixsync -check` keeps the subtree equal to what the sync makes of it.
- **Risk focus:** cryptography (nonce reuse, constant-time compares, zeroing of key material, random source), error paths (a failed unseal must not leave a half-open barrier), concurrency (seal during a request), the boundary between the subtree and Norca: which upstream fixes the sync brings in; a finding is fixed in the subtree and `ubixsync` keeps the fix (decision D4).

#### B04 API client module

- **Packages:** `api`, `api/contexts`, `api/mtls`, `api/mtls/linkca`, `api/internal/testutil` (+ `discover`), `compat/upstreamapi`.
- **Size:** 23,082 / 13,775 (0.60). **Sessions:** 5.
- **Depends on:** nothing.
- **Contracts offered:** the client configuration (address, TLS, token, region, namespace from the environment); blocking queries (`WaitIndex`, `WaitTime`, `LastIndex` in `QueryMeta`); retry and redirect behaviour; error types (`UnexpectedResponseError`); the event stream decoder; `Canonicalize` of jobs and task groups (defaults applied on the client side); the type aliases of `compat/upstreamapi`.
- **Links:** client end of N8 (checked in A2), client end of N7 (`event_stream.go`), N15 (`api/mtls`, `linkca` for the CLI).
- **Risk focus:** resource lifecycle (response bodies closed on every path, idle connections, streaming readers), timeouts and context cancellation, error paths (partial JSON, non-JSON error bodies), security (tokens in URLs or logs, TLS settings), the JSON field names against the server structs.

#### B05 Build tools and generators

- **Packages:** `tools/cl-entry`, `tools/ec2info`, `tools/logcheck` (+ `cmd/logcheck`), `tools/missing`, `tools/thirdparty`. Also the build files `GNUmakefile`, `Dockerfile`, `Vagrantfile`, `scripts/` (29 files, 1,818 lines, mostly shell), `dev/` (sample HCL configs and test certificates) and `ci/test-core.json`. Also the generator scripts: `norca/structs/generate.sh`, `client/structs` codecgen line, `helper/raftutil/generate_msgtypes.sh`, the `stringer` lines, the protobuf targets in `GNUmakefile`, the `mksyscall` line of `client/fingerprint`.
- **Size:** 3,618 / 268 (0.07). **Sessions:** 2 (weak tests).
- **Depends on:** nothing.
- **Contracts offered:** what each generator reads and writes, the pinned generator versions, the build tags (`codegen_generated`, `release`, `ui`, `!ent`).
- **Links:** none.
- **Risk focus:** reproducibility (locale, sort order, pinned versions), error paths (a failed generator must not leave an empty file; `generate.sh` restores the old file), `logcheck` analyzer correctness (a false negative lets an hclog call break the log convention unseen), `tools/missing` (decides which packages the test groups run).

### Stage 2: data model and spec parsers

#### B06 Spec parsers and controller SDK

- **Packages:** `jobspec`, `jobspec2` (+ `addrs`, `hclutil`), `helper/externalspec`, `helper/resourcespec`, `controller` (+ `envtest`, `examples/secretoperator`, `fake`, `secrets`, `webhook`).
- **Size:** 15,884 / 9,510 (0.60). **Sessions:** 4.
- **Depends on:** B01, B04.
- **Contracts used (B04):** the `api` job, service and resource types and their `Canonicalize`; blocking query semantics for the controller's list and watch; error types. **(B01):** `helper/pointer`, `flags`.
- **Contracts offered:** HCL1 and HCL2 job parsing (variables, functions, defaults, durations, unknown keys rejected), the external service and resource file formats, the controller's informer, work queue and leader lease semantics.
- **Links:** client end of N8 (controller list and watch, checked in A2), N7 (controller watch on events, if used).
- **Risk focus:** input validation (untrusted HCL, file functions and path handling in `jobspec2`), numeric limits (counts, durations), concurrency and leases in `controller` (two leaders, lease expiry during reconcile, work queue retries and backoff), goroutine leaks on watch restart.

#### B07 structs: core model (jobs, nodes, allocations, resources)

- **Files of `norca/structs`:** `structs.go` (13,568), `funcs.go`, `errors.go`, `bitmap.go`, `job.go`, `node.go`, `node_class.go`, `node_pool*.go`, `network.go`, `devices.go`, `alloc*.go`, `batch_future.go`, `encoding.go`, `eval.go`, `messagetype*.go`, `structs_codegen.go`, `structs_oss.go`, `testing.go`, `uuid.go`, and the rest not named in B08 or B09. The generator `generate.sh` and its output `structs.generated.go`.
- **Size:** 17,423 / 13,363 (0.77); [471,204 codec + 230 stringer]. **Sessions:** 5 (generated-code check).
- **Depends on:** B01.
- **Contracts used (B01):** `acl` (token and policy checks used by structs methods), `helper` copy helpers, `cpuset`, `plugins/shared/structs` attribute units, `escapingfs` (task paths), `command/agent/host`.
- **Contracts offered:** `Job.Canonicalize` and `Job.Validate`; `Copy` of `Job`, `TaskGroup`, `Task`, `Allocation`, `Node` and their parts; `Allocation.TerminalStatus` and `ClientTerminalStatus`; resource comparison and `Superset`; network port collision; `MessageType` values (never reused); the request and response bases `QueryOptions`, `WriteRequest`, `QueryMeta`, `RPCInfo`; `MsgpackHandle`; error values and `IsErr*` helpers.
- **Links:** N1 (codec tags, the generated codec, `TestGeneratedCodec_CoversStructTypes`), N4 (the message type table).
- **Risk focus:** `Copy` and `Equal` completeness for every field (new fields added without a copy line), slice and map aliasing in copies, `codec` and `json` tags (renamed or `omitempty` fields that change meaning on the wire), numeric limits (resources, ports, counts, `int` versus `int64`), time and ordering (`ModifyIndex`, `CreateTime`), nil handling (`Allocation.Job` may be nil after stripping).

#### B08 structs: services, CSI, ACL, diff, events

- **Files:** `services.go`, `service_*.go`, `checks.go`, `check_roles.go`, `csi*.go`, `volumes.go`, `diff*.go`, `acl.go`, `discovery.go`, `search.go`, `variables.go`, `keyring.go`, `event*.go`, `operator.go`, `connect.go`, `consul*.go`, `vault.go`, `workload_id.go`, `streaming_rpc.go`, `handlers.go`, `secrets_vaultcompat.go`.
- **Size:** 13,740 / 16,339 (1.19). **Sessions:** 3.
- **Depends on:** B07.
- **Contracts used (B07):** the job and task group model, `Copy` helpers, error values.
- **Contracts offered:** service and check validation; the CSI volume and plugin state machine (claims, `ReadSchedulable`, `WriteFreeClaims`); ACL token, role, policy, auth method and binding rule types and their validation; `JobDiff` (the input of `job plan`); the event and topic types; `JsonHandle`.
- **Links:** N7 (event types and topics), N10 (CSI types), N1.
- **Risk focus:** the CSI claim state machine (edge cases on node loss), ACL object validation (expiry, global tokens, hashing of secrets), diff completeness (a new field missing from the diff hides a change in `job plan`), secrets in `String()` or `GoString()` methods.

#### B09 structs: Norca platform types

- **Files:** `admission.go`, `app_metrics.go`, `autoscaler_usage.go`, `backup.go`, `bus.go`, `cdc.go`, `certificates.go`, `disruption.go`, `gate.go`, `metrics_*.go`, `mtls.go`, `network_policy.go`, `node_resync.go`, `node_scaling.go`, `objects*.go`, `quota.go`, `release*.go`, `restore_reconcile.go`, `rigger_*.go`, `scaling_*.go`, `seal.go`, `secret_engine.go`, `secret_store.go`, `secrets.go`, `secrets_delivery.go`, `server_role.go`, `tenants.go`, `extensions.go`, `rebalance*.go` and `rebalancer_status.go` (added 2026-12-21, about 690 lines, not in the size).
- **Size:** 15,299 / 4,139 (0.27). **Sessions:** 5 (weak tests).
- **Depends on:** B08.
- **Contracts used (B07, B08):** the core model, ACL types, `Copy` helpers.
- **Contracts offered:** validation and `Copy` of every Norca type; quota accounting units; release and gate states; object kinds and owner references; mTLS and certificate types; backup manifest types; the secret types and which fields are secret.
- **Links:** N1 (the generated codec must cover these types; RPC types outside `structs` that embed `WriteRequest` lose fields without own codec methods, see the CI note in `test.yml`), N17 (backup manifest types).
- **Risk focus:** weak tests (0.27): read every `Validate` and `Copy`; secret fields in logs and `String()`; numeric limits in quotas (overflow of sums, negative values); state machines of releases, gates and disruptions.

### Stage 3: shared services on the model

#### B10 Shared config, TLS, RPC pool, telemetry, auth

- **Packages:** `norca/structs/config`, `helper/tlsutil`, `helper/pool`, `helper/telemetry`, `lib/auth`, `lib/auth/jwt`, `lib/auth/oidc`, `lib/delayheap`, `helper/boltdd`.
- **Size:** 11,683 / 9,553 (0.82). **Sessions:** 3.
- **Depends on:** B04 (`lib/auth/oidc` uses `api`), B09.
- **Contracts used:** B07-B09 types (`ACLAuthMethod`, `ACLBindingRule`), B01 `tpmkey` (config keys), `redact`.
- **Contracts offered:** `tlsutil` `RegionWrapper`, incoming and outgoing TLS configs, `VerifyServerHostname`, certificate reload; `pool.ConnPool` `RPC` and `StreamingRPC` (yamux sessions, connection reuse, reaping, errors on a dead server); the merge and default rules of the shared config types (Vault, Consul, TLS, autopilot, audit, telemetry); OIDC and JWT claim mapping and expiry; `delayheap` ordering; `boltdd` change detection.
- **Links:** N2 (transport), N11 (shared config types), N14 (`lib/auth/jwt`).
- **Risk focus:** security boundary (TLS verification, cipher and version settings, OIDC state and nonce, JWT audience and expiry checks), resource lifecycle (pooled connections and streams, yamux session close), concurrency (pool locks, reload during use), telemetry cardinality (labels from user input).

#### B11 Policy engines: admission, object schema, seal, secret engines

- **Packages:** `norca/admission`, `norca/objectschema`, `helper/objectlint`, `norca/secretengine`, `norca/seal`.
- **Size:** 3,783 / 1,432 (0.38). **Sessions:** 2 (weak tests).
- **Depends on:** B03 (`norca/seal` uses the ubix exports), B10.
- **Contracts used:** B03 seal and Shamir facades; B09 admission, object and seal types; B10 config types.
- **Contracts offered:** the admission pipeline order and its fail-closed behaviour, CEL evaluation limits, webhook timeouts; JSON Schema compilation and defaults; seal wrap and unwrap of key material; secret engine backend interface.
- **Links:** N14 (key protection).
- **Risk focus:** fail-open paths in admission (a webhook error or timeout must deny), CEL cost limits, schema defaults that change user input, key material in memory and logs, weak tests.

#### B12 System bus, event stream and metrics store

- **Packages:** `norca/bus`, `norca/stream`, `norca/metricsstore`.
- **Size:** 8,794 / 7,254 (0.82). **Sessions:** 2.
- **Depends on:** B02 (`tstorage`, `consulkv`), B09.
- **Contracts used:** B02 time-series and KV semantics; B01 `acl` for the event broker's ACL delegate; B08 event types.
- **Contracts offered:** `stream.EventBroker` `Publish`, `Subscribe`, `SubscribeWithACLCheck` (buffer size, slow subscriber handling, token expiry closes the subscription); the NATS cluster set-up from Serf members, accounts, JWTs and subject permissions; the metrics store retention and query semantics.
- **Links:** N7 (broker), N13 (bus server side).
- **Risk focus:** concurrency (broker ring buffer, subscriber close), memory growth (slow subscribers, retained JetStream data, time-series retention), security (NATS subject permissions per account, ACL re-check on token change), restart behaviour (JetStream state on disk after a crash).

#### B13 Plugin SDK: base, device, CSI, logmon

- **Packages:** `plugins/base` (+ `proto`), `plugins/device` (+ `proto`, `cmd/example`), `plugins/csi` (+ `fake`, `testing`), `helper/pluginutils/grpcutils`, `helper/pluginutils/hclspecutils`, `client/logmon` (+ `logging`, `proto`), `drivers/docker/docklog` (+ `proto`).
- **Size:** 6,894 / 4,569 (0.66); [2,434 protobuf]. **Sessions:** 3 (two protocol ends).
- **Depends on:** B09.
- **Contracts used:** B01 `hclspec` and shared structs; B08 CSI types.
- **Contracts offered:** the base plugin protocol (`PluginInfo`, `ConfigSchema`, `SetConfig`); the device plugin `Fingerprint`, `Reserve`, `Stats` streams; the CSI client wrapper (timeouts, retries, idempotent calls); logmon and docker logger start, stop and reattach.
- **Links:** N9 (both ends of base, device, logmon and docker logger), N10 (CSI client).
- **Risk focus:** gRPC stream lifecycle (context cancellation ends every stream, no goroutine left), plugin process death and reattach, log rotation (file descriptors, disk growth), CSI error codes mapped to retry or fail.

#### B14 Test fixtures with non-test code

- **Packages:** `testutil`, `norca/mock`.
- **Size:** 4,519 / 120 (0.03). **Sessions:** 1.
- **Depends on:** B10.
- **Contracts offered:** fixtures that produce valid objects (a mock job passes `Validate`).
- **Links:** none.
- **Risk focus:** the release binary links these packages (section 3.2): decide whether that is intended, and whether any production path calls them. Fixtures that build invalid objects hide defects in the tests of later blocks.

### Stage 4: persistence and client base

#### B15 State store: schema, core tables, event publication

- **Files of `norca/state`:** `schema.go`, `state_store.go` (7,640), `events.go`, `state_changes.go`, `autopilot.go`, `testing.go`, `state_store_acl*.go`, `state_store_job_scale.go`, `state_store_node_pools.go`, `state_store_service_registration.go`, `state_store_variables.go`; packages `norca/state/indexer`, `norca/state/paginator`.
- **Size:** 12,980 / 17,777 (1.37). **Sessions:** 4 (link hub).
- **Depends on:** B12 (`stream`), B14.
- **Contracts used:** B07-B09 types and their `Copy`; B12 `EventBroker.Publish`.
- **Contracts offered:** `StateStore.Snapshot`, `SnapshotMinIndex`, `BlockingQuery`, `Abandon`, `Restore`; every `Upsert*` and `Delete*` takes the Raft index and message type and bumps the `index` table; objects read from the store are shared and must not be changed (copy first); the denormalization rules of `UpsertPlanResults` and `UpdateAllocsFromClient`; event publication from changes.
- **Links:** N6 (schema against indexers and the queries of this block), N7 (every write emits its event; `eventsFromChanges` covers every table that has a topic), N5 (the restore side of the core tables), N18 (`scheduler.State` is implemented by the snapshot).
- **Risk focus:** persistence and determinism (the FSM must give the same state on every server: no map order, no time, no randomness in writes), index bookkeeping (a missed `index` table update breaks blocking queries), aliasing (writing a shared object), transaction scope (a read transaction kept too long blocks memory), event completeness.

#### B16 State store: Norca tables

- **Files:** `events_norca.go`, `events_quota.go`, `state_store_admission.go`, `state_store_backup.go`, `state_store_certificates.go`, `state_store_disruption.go`, `state_store_mtls.go`, `state_store_network_policy.go`, `state_store_node_resync.go`, `state_store_object*.go`, `state_store_quota.go`, `state_store_restore*.go`, `state_store_rigger_stack.go`, `state_store_seal.go`, `state_store_secret*.go`.
- **Size:** 5,577 / 3,703 (0.66). **Sessions:** 2.
- **Depends on:** B15.
- **Contracts used (B15):** the registration of schema factories, the `index` table rule, the change tracker, the copy rule.
- **Contracts offered:** the same rules for every Norca table; quota usage accounting; object owner indexes and cascades.
- **Links:** N6, N7 (`tableEventFromChange` and the topic map), N5 (restore of the Norca tables).
- **Risk focus:** the rules of B15 applied to each table (index bump, event, copy), quota counters that drift (double counting on update, missing decrement on delete), restore of tables that hold secrets.

#### B17 Client base: structs, allocdir, cgroups, plugin managers

- **Packages:** `client/structs`, `client/allocdir` (+ `input`), `client/lib/cgutil`, `client/lib/resources`, `client/stats`, `client/dynamicplugins`, `client/pluginmanager`, `client/pluginmanager/csimanager`, `client/servers`, `client/discovery`, `client/dns`, `client/consul`, `client/interfaces`, `client/externalsvc`, `client/allocrunner/state`, `client/allocrunner/taskrunner/interfaces`, `client/allocrunner/netpolicy`, `client/devicemanager/state`, `client/pluginmanager/drivermanager/state`, `client/testutil`.
- **Size:** 11,128 / 7,119 (0.64); [13,253 codec]. **Sessions:** 3.
- **Depends on:** B13, B14.
- **Contracts used:** B07 resources and allocations; B13 CSI client and device plugin types; B01 `escapingfs`, `users`, `cpuset`.
- **Contracts offered:** the alloc directory layout, mounts and their clean-up; cgroup v1 and v2 handling and CPU set partitions; the CSI manager's mount and unmount staging; the server list rotation of `client/servers`; the nftables rule set of `netpolicy`; the client RPC types (`client/structs`).
- **Links:** N10 (CSI plugin client), N3 (the types of the client endpoints), half of N12 (the state types).
- **Risk focus:** platform code (Linux mounts, cgroups, namespaces, nftables; Windows and BSD allocdir variants), resource lifecycle (mounts left after a crash, cgroups not removed), path handling in allocdir (symlinks out of the sandbox), concurrency in the plugin managers.

### Stage 5: server subsystems and the driver interface

#### B18 Scheduler

- **Packages:** `scheduler`.
- **Size:** 13,084 / 36,913 (2.82). **Sessions:** 3.
- **Depends on:** B16.
- **Contracts used:** B15 `scheduler.State` methods on a state snapshot (snapshot isolation, nil results); B07 resources, `Allocation` states, `Job` versions; B01 `cpuset`, `constraints/semver`.
- **Contracts offered:** `Scheduler.Process`; the `Planner` calls it makes (`SubmitPlan`, `UpdateEval`, `CreateEval`, `ReblockEval`) and how it handles a partial plan result and `RefreshIndex`; the reconciler's decisions.
- **Links:** N18 (both interfaces).
- **Risk focus:** logic (reconcile of canaries, reschedule, disconnect and reconnect, system and sysbatch jobs, preemption), off-by-one in counts and indexes, determinism (map iteration in scoring), numeric limits (score math, resource sums), the change of state between plan and apply.

#### B19 Leader-side watchers, backup and secret storage

- **Packages:** `norca/deploymentwatcher`, `norca/drainer`, `norca/volumewatcher`, `norca/objectgc`, `norca/backup` (+ `s3fake`), `secretstore`.
- **Size:** 9,837 / 9,127 (0.93). **Sessions:** 2.
- **Depends on:** B03, B16.
- **Contracts used:** B15 and B16 blocking queries and snapshots; B03 ubix storage and audit facades; B02 `consulkv` export.
- **Contracts offered:** each watcher's start and stop on leadership change, its rate limits and batching; the backup manifest and object layout (N17); the secret store storage adapter on the state store.
- **Links:** N17 (writer end), N5 (backup uses the snapshot), N6 (their queries).
- **Risk focus:** behaviour on leader change (a watcher that keeps running after `revokeLeadership`, double work after a new leader), goroutine leaks, retries and idempotence of updates, backup uploads (partial uploads, retries, credentials in logs), the drainer's deadlines.

#### B20 Driver interface, task env, service registration, Consul glue

- **Packages:** `plugins/drivers` (+ `proto`, `fsisolation`, `testutils`, `utils`), `plugins`, `plugins/shared/cmd/launcher` (+ `command`), `plugins/device/cmd/example/cmd`, `helper/pluginutils/{hclutils, loader, singleton}`, `client/taskenv`, `client/serviceregistration` (+ `checks`, `mock`), `client/appmetrics`, `client/allocrunner/taskrunner/{restarts, state}`, `command/agent/consul`, `drivers/shared/{eventer, hostnames, resolvconf}`, `helper/testtask`.
- **Size:** 14,117 / 13,055 (0.92); [4,803 protobuf]. **Sessions:** 4 (protocol ends).
- **Depends on:** B17.
- **Contracts used:** B17 `client/structs`, `allocdir`; B13 base plugin protocol; B07 task and service types.
- **Contracts offered:** `DriverPlugin` and its optional interfaces (`ExecTaskStreamingDriver`, `DriverNetworkManager`, `InternalCapabilitiesDriver`); the driver gRPC client and server (`TaskHandle`, `WaitTask`, `RecoverTask`, `TaskEvents`); the plugin loader (handshake, reattach, config parse); the task environment variable names and interpolation; the service registration interface and the Consul client.
- **Links:** N9 (driver proto, both ends; loader handshake), N19 (`DriverPlugin`), half of N13 (`client/appmetrics` publishes on the bus).
- **Risk focus:** plugin process lifecycle (reattach after an agent restart, orphaned plugin processes, `pluginutils` kills dropped clients), stream cancellation, interpolation of untrusted values in the task env, secrets in the env dump, restart policy math (`restarts`).

#### B21 Autoscaler

- **Packages:** `norca/autoscaler` and its plugins: `plugins`, `plugins/apm/{nomadapm, prometheus, proto/v1}`, `plugins/base/proto/v1`, `plugins/external` (+ `externaltest`), `plugins/shared/proto/v1`, `plugins/strategy/{backlog, fixedvalue, passthrough, proto/v1, targetvalue, threshold}`, `sdk`.
- **Size:** 14,394 / 13,288 (0.92); [1,832 protobuf]. **Sessions:** 3.
- **Depends on:** B16, B17 (`nomadapm` uses `client/structs`).
- **Contracts used:** B12 metrics store queries; B15 and B16 state reads; B09 scaling and node scaling types.
- **Contracts offered:** the evaluator's decisions and cooldowns; the strategy plugin contract (inputs, outputs, errors); the external plugin protocol.
- **Links:** N9 (external autoscaler plugins), N13 (reads the metrics of the bus through the metrics store).
- **Risk focus:** numeric limits (division by zero, NaN, huge counts, rounding), time (cooldowns, windows, clock jumps), external plugin failure and timeouts, decisions on stale metrics, leader change (one active autoscaler).

#### B25 Rebalancer controller

Added 2026-12-21 (decision D12); numbered after B24 because it came later.

- **Packages:** `norca/rebalancer`.
- **Size:** 3,003 / 5,258 (1.75), counted on the branch of phase 2. **Sessions:** 2 (concurrency and leadership).
- **Depends on:** B16. Test-only: B14, B19 (`norca/drainer`).
- **Contracts used:** B15 and B16 state snapshots; B09 the rebalancer types; B07 nodes, allocations, `DrainStrategy`, `DrainMetadata`.
- **Contracts offered:** `Rebalancer` (`SetLeader`, `SetConfig`, `Move`, `Report`, `Running`); the `Deps` it needs from the server (applier, write timeout, clock); the pass and its acceptance; the skip kinds and their deduplication; the status shape; when the loop runs and when it stops itself.
- **Links:** N21 (writer and reader end), N7 (the events it publishes).
- **Risk focus:** the loop, the manual move and the probe under one pass lock (R7); the supervising mode and its self-stop; a write with an unknown outcome and the hold after it; leader change and reload in the middle of a pass; determinism of the plan (map order, ties); numeric limits of the fragmentation score and the improvement; time (cooldown, drain timeout, intervals, a zero time); copies of state objects (never change an object read from the store).

### Stage 6: client track, part 1

#### B22 Executor and exec-family drivers

- **Packages:** `drivers/shared/executor` (+ `proto`), `drivers/exec`, `drivers/exec2/{pkg/resources, pkg/resources/process, pkg/shim, pkg/task, pkg/util, plugin, version}`, `drivers/java`, `drivers/qemu`, `drivers/rawexec`, `drivers/mock`.
- **Size:** 10,293 / 7,444 (0.72); [1,375 protobuf]. **Sessions:** 3.
- **Depends on:** B20.
- **Contracts used (B20):** `DriverPlugin` and its task handle and recovery contract; B17 cgroups, allocdir, fifo; B01 `capabilities`, `users`.
- **Contracts offered:** executor launch, wait, signal, exec and stats; isolation guarantees per driver.
- **Links:** N9 (executor proto, both ends), N19.
- **Risk focus:** security boundary (namespaces, capabilities, chroot contents, user switching, `raw_exec` exposure), platform code (Linux only parts; Windows rawexec and executor), process lifecycle (zombies, killing process groups, signals on agent restart), file descriptors passed to children.

#### B23 Docker driver, plugin catalog, driver and device managers

- **Packages:** `drivers/docker` (+ `cmd`, `util`), `helper/pluginutils/catalog`, `client/pluginmanager/drivermanager`, `client/devicemanager`.
- **Size:** 8,022 / 7,520 (0.94). **Sessions:** 2.
- **Depends on:** B22.
- **Contracts used:** B20 `DriverPlugin`, loader and singleton; B13 docker logger and device plugin protocol; B17 cgroups.
- **Contracts offered:** the driver manager's fingerprint and dispense semantics, the device manager's reservation and stats.
- **Links:** N9 (host side of drivers and devices), N19.
- **Risk focus:** Docker API errors and retries (image pull, container create, removal on failure), container and image garbage collection, credentials of registries in logs, fingerprint loops after plugin death.

#### B24 Client state DB, checks store, health

- **Packages:** `client/state`, `client/serviceregistration/checks/checkstore`, `client/serviceregistration/nsd`, `client/serviceregistration/wrapper`, `client/allochealth`, `client/allocrunner/interfaces`.
- **Size:** 5,291 / 4,729 (0.89). **Sessions:** 2.
- **Depends on:** B02, B23.
- **Contracts used:** B02 Badger; B10 `boltdd`; B17 and B20 the persisted types.
- **Contracts offered:** `StateDB` (put, get, delete per allocation and task, upgrade, close); the native service discovery provider; the health tracker's rules; the runner hook interfaces (`RunnerHook`, `RunnerPrerunHook`, `ShutdownHook`, `TaskHook`, `TaskPrestartHook`, `TaskPoststartHook`, `TaskStopHook`).
- **Links:** N12 (schema and upgrade), N19 (hook interfaces).
- **Risk focus:** persistence (atomic updates, upgrade of old data, corrupt files), health decisions (deadlines, check flaps), concurrency in the check store.

### Stage 7: server track

The server package `norca/norca` has 105,978 non-test lines and 141,909 test lines. The eight parts below follow the order of section 3.3. Rules in `blocks.py`.

#### S1 Server: core, RPC, Raft, Serf, leader, autopilot

- **Files:** `server.go`, `config.go`, `rpc.go`, `rpc_codec.go`, `rpc_rate_metrics.go`, `raft_rpc.go`, `serf.go`, `autopilot*.go`, `leader*.go`, `server_role.go`, `server_setup_oss.go`, `server_standby.go`, `status_endpoint.go`, `regions_endpoint.go`, `system_endpoint.go`, `stats_fetcher.go`, `util.go`, `tracing.go`, `client_rpc.go`, `node_rpc_region.go`, `norca_features.go`, `merge.go`, `endpoints_oss.go`, `testing*.go`, and the rest not named in S2-S8.
- **Size:** 9,345 / 27,480 (2.94). **Sessions:** 2.
- **Depends on:** B11, B18, B19, B20, B21, B25 (all imports of the package).
- **Contracts used:** B10 `ConnPool`, `tlsutil`; B15 state store set-up; B02 `raftbadger`; B12 bus start; the watchers of B19 started on leadership.
- **Contracts offered:** `raftApply` and `raftApplyFuture` (errors, timeouts, what the caller may assume after an error), `rpcHandler.forward` (leader and region forwarding, loops), `blockingRPC`, `establishLeadership` and `revokeLeadership` (every subsystem started is stopped), `Reload`, `Shutdown`.
- **Links:** N2 (dispatch, forwarding, connection prefixes), N11 (the server `Config` from the agent), Serf tags.
- **Risk focus:** leader change (half-established leadership, subsystems still running after revoke, barrier write), shutdown order and goroutine leaks, rate limits, autopilot decisions (removal of a live server), RPC connection handling (TLS upgrade, prefix byte, streaming handlers).

#### S2 Server: security

- **Files:** `acl.go`, `acl_endpoint*.go`, `audit.go`, `alloc_endpoint_exec_policies.go`, `encrypter*.go`, `keyring_endpoint.go`, `mtls_*.go`, `certificate_*.go`, `seal_*.go`, `operator_endpoint_seal.go`, `secret_store.go`, `secrets_*.go`, `vault.go`, `vault_testing.go`, `consul*.go`.
- **Size:** 20,671 / 17,131 (0.83). **Sessions:** 5.
- **Depends on:** S1.
- **Contracts used:** S1 `raftApply`, forwarding; B01 `acl`; B10 OIDC and JWT; B11 seal; B03 and B19 secret store; B12 NATS accounts.
- **Contracts offered:** `Authenticate`, `ResolveACL`, `ResolveACLForToken` (every endpoint's first step); the keyring (root key rotation, replication to followers, key material on disk); workload identity signing; the CA and certificate issuance; the secret endpoints' ACL rules.
- **Links:** N14, N15, N16 (server ends), N13 (Consul KV and NATS credentials), N4 (writers).
- **Risk focus:** security boundary first: authentication of every RPC, ACL checks per endpoint, token expiry, management-only operations, secrets in logs and errors, key rotation and replication races, Vault token handling, constant-time compares.

#### S3 Server: evaluation pipeline and cluster endpoints

- **Files:** `eval_broker.go`, `blocked_evals*.go`, `plan_*.go`, `worker*.go`, `eval_endpoint.go`, `core_sched.go`, `periodic*.go`, `deployment_*.go`, `drainer_shims.go`, `disruption.go`, `scaled_groups.go`, `objectgc_server.go`, `node_endpoint.go`, `node_pool_endpoint*.go`, `alloc_endpoint.go`, `client_*_endpoint.go`, `heartbeat.go`, `timetable*.go`, and the rebalancer glue `rebalancer_server.go`, `operator_rebalancer_endpoint.go`, `client_alloc_snapshot.go` (added 2026-12-21, about 560 lines, not in the size).
- **Size:** 15,231 / 29,333 (1.93); [61 stringer]. **Sessions:** 4.
- **Depends on:** S2.
- **Contracts used:** B18 `Scheduler.Process`; B15 `UpsertPlanResults`; S1 `raftApply`; S2 `ResolveACL`; B25 the rebalancer's `Deps` (applier, write timeout, leadership calls).
- **Contracts offered:** the broker's at-least-once delivery, nack and redelivery timeouts; the plan applier's checks and partial commits; heartbeat timers and node down handling; the core GC thresholds.
- **Links:** N18 (`Planner` implemented here), N3 (server end of client endpoints), N2, N21 (the drain marks of `Node.UpdateDrain`, the rebalancer's applier), N22 (the snapshot relay).
- **Risk focus:** concurrency (broker locks, plan queue, worker pause and resume), leader change (broker and blocked evals flushed and restored), heartbeats after a leader change (all nodes marked down at once), idempotence of node updates, GC that removes objects still in use; the rebalancer glue: forging of the drain marks (any caller, ACLs on and off, forwarding), the secret cleared only after the loop stopped, the ACL and audit of the operator endpoints.

#### S4 Server: job, service, CSI, variable and search endpoints

- **Files:** `job_endpoint*.go` (the job hooks), `csi_*.go`, `volume_request_*.go`, `resource_claims.go`, `service_registration_*.go`, `service_external*.go`, `service_intention_endpoint.go`, `search_endpoint*.go`, `namespace_endpoint.go`, `scaling_endpoint.go`, `variables_endpoint*.go`, `event_endpoint.go`.
- **Size:** 17,019 / 30,789 (1.81). **Sessions:** 4.
- **Depends on:** S3.
- **Contracts used:** B07 `Job.Canonicalize`, `Validate`; B11 admission pipeline; S2 ACL; S3 eval creation.
- **Contracts offered:** the job register mutators and validators order; the variable encryption and locking; search ACL filtering.
- **Links:** N7 (`Event.Stream`: topic ACL filter), N10 (server end), N4 (writers).
- **Risk focus:** the job hook chain (a mutator after a validator, admission bypass), ACL checks per namespace and per object in list and search results, variable lock races, CSI claim release on errors, pagination tokens.

#### S5 Server: FSM, Raft apply, snapshots

- **Files:** `fsm.go` (3,642) and `fsm_*.go`, `raft_store.go`, `node_resync.go`, `index_check.go`.
- **Size:** 6,078 / 6,447 (1.06). **Sessions:** 3 (link hub).
- **Depends on:** S4.
- **Contracts used:** every `StateStore` write method of B15 and B16; S3 broker and blocked evals hooks.
- **Contracts offered:** each message type is applied deterministically; unknown types with `IgnoreUnknownTypeFlag` are skipped, others stop the server; snapshot persist and restore cover every table.
- **Links:** N4 for every writer in S1-S4 (the request type decoded is the one encoded, the right state method is called), N5 (persist against restore, table by table), N6.
- **Risk focus:** determinism (no time, no randomness, no map order, no network calls in `Apply`), errors in `Apply` (returned, not panicking, and the same on every server), restore of large snapshots (memory), the restore reconcile entries.

#### S6 Server: platform endpoints

- **Files:** `object_*.go`, `operators.go`, `operator_bus_endpoint.go`, `cdc*.go`, `bus_*.go`, `metrics_*.go`, `autoscaler_*.go`, `admission_policy_endpoint.go`, `network_policy_endpoint.go`, `quota_endpoint.go`, `nodescaling_kinds.go`, `tenant_checks.go`, `tenant_kinds.go`, `tenant_operator.go`.
- **Size:** 15,010 / 14,841 (0.99). **Sessions:** 4.
- **Depends on:** S5.
- **Contracts used:** B11 object schemas, admission; B12 bus and metrics store; B16 object and quota tables; S5 FSM.
- **Contracts offered:** object lifecycle (finalizers, owner cascades), CDC stream positions, quota enforcement points.
- **Links:** N4 (own writers against S5), N7 (server-side publishers), N13 (server publishers).
- **Risk focus:** cascade deletes (loops, partial deletes), CDC resume after leader change (lost or doubled changes), quota races between check and apply, tenant isolation (ACL across tenants).

#### S7 Server: backup, restore and snapshot operators

- **Files:** `backup_*.go`, `restore_reconcile.go`, `snapshot_*.go`, `tenant_restore.go`, `keyring_endpoint_restore.go`, `operator_endpoint.go`.
- **Size:** 6,953 / 5,513 (0.79). **Sessions:** 2.
- **Depends on:** S6.
- **Contracts used:** B19 backup manager; S5 snapshot persist and restore; S2 keyring.
- **Contracts offered:** restore order (keyring before data), the approval of a restore, the reconcile of clients after a restore.
- **Links:** N17 (reader end), N5, N4 (own writers).
- **Risk focus:** restore into a running cluster, partial restore, archive validation (paths inside archives, sizes), secrets in backups, operator snapshot streaming (`Operator.SnapshotSave` and `SnapshotRestore`).

#### S8 Server: releases and Rigger

- **Files:** `release_*.go`, `rigger_*.go`.
- **Size:** 15,671 / 10,375 (0.66). **Sessions:** 4.
- **Depends on:** S7.
- **Contracts used:** S4 job register path; S6 objects; the Rigger library (`../rigger`) at the use site.
- **Contracts offered:** release apply, drift and gate states; Rigger operation records.
- **Links:** N4 (own writers), N20 (Rigger records).
- **Risk focus:** long-running operations across leader changes (resume, double apply), child process handling (`rigger_child*.go`), fetches from registries (timeouts, signature checks before use), secrets of registries.

### Stage 8: client track, part 2

#### C1 Client services: config, fingerprint, secrets, compatible APIs, mTLS proxy

- **Packages:** `client/config`, `client/fingerprint`, `client/secrets`, `client/vaultclient`, `client/vaultcompat`, `client/consulcompat`, `client/mtlsproxy`, `client/allocwatcher`, `client/allocrunner/taskrunner/getter`, `client/allocrunner/taskrunner/template`.
- **Size:** 16,260 / 14,832 (0.91); [688 EC2 data]. **Sessions:** 4.
- **Depends on:** B24.
- **Contracts used:** B10 shared config types; B17 `netpolicy`, cgroups; B20 `command/agent/consul`, `taskenv`; B04 `api` (allocwatcher migrates data over HTTP).
- **Contracts offered:** the client `Config` defaults; fingerprint attributes; the secret provider interface and fallback order; the template runner's render and change mode; the artifact getter's sandbox.
- **Links:** N11 (client end), N14, N15, N16 (client ends, checked in K1), N13 (`consulcompat` reads the KV bucket).
- **Risk focus:** security boundary (getter sandbox and path handling, template functions that read files or secrets, the Consul and Vault compatible APIs' authentication), fingerprint loops and cloud metadata timeouts, data migration between allocations (paths, sizes, tar entry names and symlink targets, the relay and the direct mode of link N22).

#### C2 Task runner

- **Packages:** `client/allocrunner/taskrunner`.
- **Size:** 11,861 / 13,391 (1.13). **Sessions:** 3.
- **Depends on:** C1.
- **Contracts used:** B24 hook interfaces and `StateDB`; B20 `DriverPlugin`; B13 logmon; C1 secrets, template, getter.
- **Contracts offered:** the task state machine (pending, running, dead), restart, kill and signal semantics, hook order.
- **Links:** N19 (hooks and drivers), N12 (task state round-trip), N14, N15, N16 (identity, mTLS and secret hooks).
- **Risk focus:** the task state machine across agent restarts (restore, reattach), hook order and failure paths (a failed prestart hook, a hook that blocks shutdown), goroutine leaks per task, secret files on disk (permissions, clean-up).

#### C3 Alloc runner, task lifecycle

- **Packages:** `client/allocrunner`, `client/allocrunner/tasklifecycle`.
- **Size:** 7,684 / 8,237 (1.07). **Sessions:** 2.
- **Depends on:** C2.
- **Contracts used:** C2 task runner; B17 network policy, CSI manager; B24 health tracker.
- **Contracts offered:** allocation lifecycle, network set-up and tear-down, prestart and poststop ordering.
- **Links:** N19, N12, N10 (`csi_hook`).
- **Risk focus:** platform code (bridge and CNI networking, network namespaces), tear-down on failure (namespaces, iptables and nftables rules left behind), lifecycle ordering, behaviour when the node goes down and comes back.

#### C4 Client agent

- **Packages:** `client`.
- **Size:** 11,359 / 14,672 (1.29). **Sessions:** 3.
- **Depends on:** C3.
- **Contracts used:** C1-C3; B17 server list; B24 `StateDB`.
- **Contracts offered:** node registration and heartbeat (`registerAndHeartbeat`, `updateNodeStatus`), allocation sync (`allocSync`, `watchAllocations`), state restore (`restoreState`), GC, drain, resync.
- **Links:** N3 (client endpoints), N12 (restore order), N13 (`client/bus.go`, metrics reports), the client end of N2 (checked in K1), N21 (the shutdown drain and its restore in `drain.go`), N22 (the snapshot sender and the migrate listener).
- **Risk focus:** restart (restore before the first sync), server loss and leader change (retry, backoff, server rotation), heartbeat stop, GC of allocations still referenced, memory growth with many allocations; the migrate listener (authentication of the peer, sizes, a slow or dead peer), the shutdown drain's restore when another caller took the drain over.

### Stage 9: joining the tracks

#### K1 Client-server links

- **Packages:** none of its own. It reads both ends of each link.
- **Size:** no own lines. **Sessions:** 3.
- **Depends on:** S8, C4.
- **What it checks:** for every RPC the client calls (`Node.Register`, `Node.UpdateStatus`, `Node.GetClientAllocs`, `Node.UpdateAlloc`, `Alloc.GetAllocs`, the CSI, secret, identity and mTLS calls), the arguments the client sets and the server reads, the errors the server returns and how the client handles each one, retries and idempotence; for every client endpoint the server calls, the same in the other direction; the streaming RPCs (framing, cancellation, half-close); the bus subjects and payloads the client publishes and the server reads; workload identity claims; certificates and their renewal; behaviour on a leader change and on a node that goes down and comes back.
- **Links:** N2 (client end), N3, N10, N13, N14, N15, N16.
- **Risk focus:** error semantics across the wire (wrapped errors arrive as strings, so `errors.Is` does not work on the other side), timeouts on both sides, the order of calls after a reconnect, calls that are retried after the first try succeeded.

#### K2 The rebalancer across the tracks

- **Packages:** none of its own. It reads the rebalancer as one feature, across the blocks of section 3.4.
- **Size:** no own lines. **Sessions:** 2.
- **Depends on:** S8, C4 (and B25 through S1).
- **What it checks:** the whole cycle of a rebalance drain against the spec: the pass (view, plan, acceptance, R7 limits), the start through the applier and `Node.UpdateDrain`, the checks at apply time, the supervision (drain timeout, protection, blocked evaluations), the completion and the restore, the cooldown and who counts for it; the manual move, the supervising mode with the loop off, the probe and the self-stop; every sequence of a pass, a move, a reload and a leader change (a drain of the rebalancer left without supervision, a node left ineligible, R7 exceeded, a wrong cooldown); a write with an unknown outcome; the migration path from the hint to the restored data, in the relay and the direct mode, with a node that goes down in the middle; the status, the events and the audit entries against what happened.
- **Links:** N21, N22, and the rebalancer's parts of N2, N4, N7 and N8.
- **Risk focus:** leadership and concurrency across the controller and the server, drain ownership that a caller can forge or lose, data lost or doubled in a migration, a status that tells the operator something else than the state.

#### A1 Agent: config, setup and lifecycle

- **Files of `command/agent`:** `agent.go`, `command.go`, `command_otlp.go`, `config*.go`, `keyring.go`, `log_*.go`, `syslog.go`, `retry_join.go`, `plugins.go`, `consul_compat_loop.go`, `testagent*.go`, `bindata_assetfs.go` (generated), `stub_asset.go`, `helpers.go`. Package `helper/raftutil`.
- **Size:** 11,213 / 9,683 (0.86); [944 bindata + 70 msgtypes]. **Sessions:** 4 (link hub).
- **Depends on:** B06, S8, C4.
- **Contracts used:** S1 `norca.Config` and `Reload`; C4 client `Config` and `Reload`; B10 shared config types; B20 plugin loader.
- **Contracts offered:** the agent start and stop order; the config merge rules.
- **Links:** N11 (every field: parsed, merged in `Config.Merge`, defaulted in `DefaultConfig`, converted in `convertServerConfig`, `convertClientConfig`, `convertNorcaServerBlocks`, `convertNorcaClientBlocks`, consumed, reloaded), N4 (`helper/raftutil` reads Raft logs offline; `msgtypes.go` lists every type), N20 (`config_rigger.go`).
- **Risk focus:** config merge completeness (a field lost in `Merge`), duration and size parsing, defaults that differ between file and flags, secrets in config dumps (`agent_endpoint_redact.go` is in A2, check the field list here), shutdown order, log file rotation.

#### A2 Agent: HTTP server and handlers

- **Files:** `http*.go` (`http.go`, `http_ratelimit.go`, `http_too_many_conns.go`, `http_stdlog.go`, `http_tracing.go`) and every `*_endpoint.go` of `command/agent`, plus `service_discovery.go`, `metrics_endpoint.go`; package `internal/testing/apitests`.
- **Size:** 15,095 / 29,941 (1.98). **Sessions:** 5 (link hub).
- **Depends on:** A1.
- **Contracts used:** B04 `api` types; S1 `RPC` dispatch; every server endpoint's request and reply types.
- **Contracts offered:** the HTTP contract for the CLI and the UI: status codes, error bodies, blocking query headers (`X-Nomad-Index` and kin), pagination, the event stream framing.
- **Links:** N8 (every route against the `api` type and the RPC it calls; every converter `Api*ToStructs` field by field), N7 (HTTP event stream), N2 (HTTP to RPC).
- **Risk focus:** security boundary (token from header and query, CORS and UI headers, rate limits, request size limits, path parameters), resource lifecycle (streaming responses, websocket exec), error mapping (RPC errors to HTTP codes), the 301 redirect rule for unclean paths (`godebug httpmuxgo121=1` in `go.mod`).

### Stage 10: consumers of the HTTP API

#### L1 CLI: core and workload commands

- **Files of `command`:** `meta*.go`, `helpers.go`, `helper_devices.go`, `monitor.go`, `status.go`, `fmt.go`, `ui.go`, `data_format.go`, `agent_*.go`, `alloc*.go`, `job*.go`, `deployment*.go`, `eval*.go`, `node*.go`, `check.go`, `scaling*.go`, `plugin*.go`, `volume*.go`, `version.go`, and every other file not named in L2 or L3; packages `command/asset`, `command/ui`.
- **Size:** 21,817 / 15,841 (0.73). **Sessions:** 5.
- **Depends on:** A2.
- **Contracts used:** B04 `api`; B06 `jobspec`, `jobspec2`; A2 HTTP behaviour.
- **Links:** N8 (CLI end).
- **Risk focus:** exit codes, output formats (JSON and templates), error paths (partial output), `alloc exec` terminal handling, `job run` with `-check-index`, `job plan` diff output.

#### L2 CLI: security and resource commands

- **Files:** `acl*.go`, `namespace*.go`, `quota*.go`, `var*.go`, `secret*.go`, `tls*.go`, `mtls*.go`, `certificate*.go`, `login.go`, `network_policy*.go`, `service*.go`, `admission_policy*.go`.
- **Size:** 16,219 / 7,661 (0.47). **Sessions:** 4.
- **Depends on:** L1.
- **Links:** N8, N15 (CLI side of the CA).
- **Risk focus:** secrets on the terminal and in shell history (flags versus stdin), key and certificate files (permissions when written), `login` token storage.

#### L3 CLI: operator and platform commands, command registry, main

- **Files:** `operator*.go`, `object*.go`, `rigger*.go`, `cdc.go`, `server*.go`, `system*.go`, `event.go`, `metrics.go`, `config*.go`, `commands*.go`; the main package (`main.go`).
- **Size:** 14,516 / 4,532 (0.31). **Sessions:** 4 (weak tests).
- **Depends on:** L2.
- **Links:** N8, N17 (`operator backup`), N20 (`rigger`), N4 (`operator raft` tools through `raftutil`), N21 (`operator rebalancer status` and `move`, their exit codes).
- **Risk focus:** `operator debug` (archive contents, secrets in the bundle), snapshot and backup files (paths, sizes, permissions), `operator raft` commands that work on a data directory of a running server, weak tests.

### Stage 11: end to end

#### E1 E2E framework, suites and benchmarks

- **Packages:** `e2e` and its 50 sub-packages (`framework`, `e2eutil`, `v3/*` helpers and the suites), `internal/benchmarks/{clientstate, pluginrpc, raftstore}`, `scheduler/benchmarks`.
- **Size:** 12,339 / 5,512 (0.45). **Sessions:** 3.
- **Depends on:** A2, K1 (the suites drive a running cluster through HTTP); B06, B24 by import.
- **What it checks:** that each suite asserts what its name claims; waits and timeouts (no fixed sleeps that hide races); clean-up; that the framework reports failures; which features have no e2e coverage. The suites run in the lab (`norca-lab`), outside this plan.
- **Risk focus:** test validity, not production defects.

### Deferred: the UI track (on a separate request)

The UI will still change, so its review comes after everything else and starts only when the maintainer asks for it. These blocks are ready for that moment; they are not in the stages of section 5 nor in the estimate of section 11. The UI ends of the links N7 (event stream), N8 (HTTP API) and N17 (backups) are checked in this track, against the stable server ends of A2, K1 and S7. Before the track starts, its block sizes are counted again.

#### U1 UI: data layer and API contract

- **Scope:** `ui/app/{adapters, serializers, models, services, abilities, utils, mixins, machines}`, `ui/mirage`, `ui/tests/unit`.
- **Size:** about 19,900 / 24,500 (unit tests and Mirage). **Sessions:** 4.
- **Depends on:** A2, K1.
- **Links:** N8 (UI end: every adapter URL, every serializer field against the HTTP JSON; Mirage handlers and factories against the real responses), N7 (UI event stream use).
- **Risk focus:** token storage, abilities that only hide buttons (the server must enforce), blocking query loops (memory and request storms), Mirage drift from the real API.

#### U2 UI: router, routes, controllers, templates, helpers, styles

- **Scope:** `ui/app/{router.js, app.js, routes, controllers, templates, helpers, modifiers, initializers, styles}`, `ui/tests/acceptance`, `ui/tests/pages`, `ui/tests/helpers`.
- **Size:** about 17,500 / 25,700. **Sessions:** 4.
- **Depends on:** U1.
- **Risk focus:** XSS (`htmlSafe`, triple curly braces, markdown rendering), route error handling, query parameter handling.

#### U3 UI: workload components

- **Scope:** `ui/app/components` top-level files and `{ui, jobs, job-status, allocations, clients, deployments, scaling, fs, topo-viz, evaluation-sidebar, primary-metric, services, storage, frame, job-editor, exec, servers, topology, rebalancer}`, their integration tests.
- **Size:** about 20,700. **Sessions:** 4.
- **Depends on:** U2. Parallel with U4.
- **Risk focus:** exec terminal (websocket lifecycle), file browser paths, polling and teardown of components.

#### U4 UI: platform components

- **Scope:** `ui/app/components/{packages, backups, metrics, objects, secrets, endpoints, kinds, quotas, network, admission, certificates, variable-form, access, providers}`, their integration tests.
- **Size:** about 18,100. **Sessions:** 4.
- **Depends on:** U2. Parallel with U3.
- **Risk focus:** secret values in the DOM and in the browser history, forms that send partial objects, backup and restore actions.

## 7. The checklist per block

The reviewer goes through the whole list for every block and writes "n/a" where an item does not apply. The risk focus of the block says where to look first.

### 7.1 Logic defects

- State machines: every state and every transition, including the ones from error states; terminal states stay terminal.
- Edge cases: empty, nil, one, many, maximum; duplicates; unknown enum values.
- Off-by-one: index ranges, counts, `<` versus `<=`, pagination tokens, Raft index checks.
- Time and ordering: monotonic versus wall clock, time zones, timer reset, ordering of events and of Raft entries, `ModifyIndex` comparisons.
- Idempotence: an RPC or a Raft entry applied twice; a retry after a timeout whose first try succeeded.
- Retries: backoff with a ceiling, jitter, retry of non-retryable errors, retry loops without a context.

### 7.2 Code defects

- Error handling: errors not ignored; wrapped with `%w` where the caller checks with `errors.Is` or `errors.As`; one handling per error (log or return, not both); error strings without secrets.
- Nil handling: nil maps written, typed nil interfaces, nil pointers in optional fields.
- Slice and map aliasing: `append` on a shared slice, maps shared between copies, objects read from the state store and changed.
- Copies of shared structs: a struct with a mutex or a pointer copied by value.
- `Copy()` and `Equal()` completeness: every field, including new ones; deep copy of nested slices and maps.
- Tags: `codec` and `json` tags present, unique and stable; `omitempty` where a zero value has meaning.
- `defer` in loops (files and locks held until the function returns).
- Integer conversions that truncate (`int64` to `int32`, `uint64` to `int`), float compares.

### 7.3 Runtime defects

- Races: shared state without a lock, map writes from two goroutines, check-then-act.
- Lock order: two locks taken in different orders; a lock held while calling out (RPC, Raft, channel send).
- Goroutine leaks: every goroutine has an owner and an exit (context or channel close); `time.After` in loops.
- Blocking channels: an unbuffered send with no receiver after a shutdown; a full buffer that blocks a hot path.
- Context cancellation: passed down, checked in loops, not replaced by `context.Background()` without a reason.
- File descriptors and other resources: files, response bodies, gRPC streams, yamux streams, mounts, cgroups, network namespaces, child processes; closed on every path.
- Memory growth: caches without bounds, maps keyed by user input, subscribers that never leave, large snapshots held.
- Timeouts: every network call and every external process has one.
- Restart: what the code finds on disk after a crash; what it does on start.
- Leader change: what runs only on the leader, what is stopped on `revokeLeadership`, what a new leader must rebuild.
- Node down: what the server does when a client disappears, and what the client does when it comes back.

### 7.4 Security

- ACL checks on every endpoint (RPC and HTTP): which capability, which namespace, for list endpoints which objects are filtered.
- Authentication before any work; management-only operations; token expiry.
- Path handling: user paths joined to base directories (`escapingfs`), archive entries, symlinks.
- Secrets in logs, errors, `String()` methods, debug bundles, config dumps, events and metrics labels.
- Input size limits and parsers fed with untrusted input.

### 7.5 Link checks

For each earlier block this block uses (the "Contracts used" list) and for each non-import link of the block:

- Does the caller keep the callee's contract: preconditions, the copy rule, the lock rule, the error values it must handle, the context it must pass?
- Does the callee's behaviour fit every caller: the errors it returns, its blocking behaviour, its timeouts, its behaviour on a closed or reloaded dependency?
- Is the contract written down in the earlier block's contract list? If the use relies on behaviour not listed there, the reviewer adds it to that list or writes a finding.

## 8. Findings: format and place

### 8.1 Where findings go

A folder `design/code-review/` (decision D5) with:

- `INDEX.md`: one row per block with its state, reviewer, sessions used and finding counts;
- one file per block, `design/code-review/<block id>.md` (for example `B07.md`).

The index has this table:

| Block | Stage | State | Reviewer | Sessions used | Critical | High | Medium | Low | Open | Last change |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |

The states are: `planned`, `in review`, `reviewed` (findings written), `fixing`, `stable`, `reopened` (a later block found a defect, section 2.4).

### 8.2 The findings file of a block

Each file has four parts:

1. **Header:** block id and name, commit reviewed, reviewer, dates, sessions used.
2. **Tooling baseline:** the commands of section 10 and their results (warnings, failing tests, race reports, coverage).
3. **Findings**, one entry each, in this form:

```
### B07-003 [high] Allocation.Copy does not copy NetworkStatus deeply

- Where: norca/structs/structs.go:10234 (Allocation.Copy)
- Kind: code defect (copy completeness)
- Scenario: the client updates NetworkStatus on its copy; the server's cached
  allocation changes too, and the next diff sees no change.
- Evidence: reasoning; test that shows it: TestAllocation_Copy_NetworkStatus (new)
- Proposed fix: copy NetworkStatus with its own Copy method.
- Links: used by C3 (network hook), S3 (Node.UpdateAlloc)
- Impact: (after the fix, section 2.7) contract change or none; callers
  checked; blocks touched; tests run
- Found during: B07
- State: open | fixed <commit> | parked (decision, date) | rejected (reason)
```

   Severity:
   - **critical:** data loss, a security boundary broken, a cluster-wide outage, a state that differs between servers;
   - **high:** wrong behaviour or a crash on a common path, a leak in a long-running daemon, a race with visible effect;
   - **medium:** wrong behaviour in an edge case, a wrong error, a recoverable failure;
   - **low:** a code defect without a current effect (dead code, a missing check that cannot be reached today);
   - **note:** not a defect: a contract written down, a test gap, a question.

4. **Contracts offered:** the invariants, error semantics and rules that later blocks may rely on, as the reviewer found them. Later blocks check against this list (section 7.5).

### 8.3 Fixes

Fixes are made after the block's review, not during it, so that the reviewer reads one version of the code. They follow the repository's commit rules (DCO sign-off; a fix commit names the failing check, the cause and why the fix is right). One commit per finding, or per group of findings with one cause. The finding's state names the commit. Before the merge, a fix in a block that other blocks depend on gets the impact check of section 2.7.

## 9. Generated code, the UI, the e2e tests and the test helpers

### 9.1 Generated code

Generated code is reviewed through its generator and its inputs. The reviewer does not read the output, but checks that regenerating it gives the committed file.

| Output | Generator | Inputs | Checked in |
| --- | --- | --- | --- |
| `norca/structs/structs.generated.go` (471,204) | `generate.sh` with a patched codecgen of go-msgpack, tag `codegen_generated` | the struct types of `norca/structs` and their tags | B05 (the script), B07 (regenerate and compare; `TestGeneratedCodec_CoversStructTypes`; the `codegen_generated` RPC tests of `test.yml`), B09 (Norca types covered) |
| `client/structs/structs.generated.go` (13,253) | codecgen line in `client/structs/structs.go` | the client RPC types | B17 |
| 14 sets of `*.pb.go` (about 12,000) | protoc and protoc-gen-go, versions pinned in `GNUmakefile` | the `.proto` files | B05 (versions), then the block of each proto (B01, B13, B20, B21, B22) reads the `.proto` |
| `messagetype_string.go`, `worker_string_*.go` | stringer | the constant lists | B07, S3 |
| `helper/raftutil/msgtypes.go` | `generate_msgtypes.sh` | `MessageType` constants | A1 (every message type listed) |
| `secretstore/ubix/export/*/ubix_export.go` | `tools/ubixsync` | the uBixVault subtree | B03 (`ubixsync -check`) |
| `command/agent/bindata_assetfs.go` (944) | go-bindata, from the UI build | the built UI | A1 (build tags `ui` and the stub; the serving code), U1-U4 for the UI itself |
| `client/fingerprint/env_aws_cpu.go` (688) | `tools/ec2info` | EC2 instance data | B05 (tool), C1 (use) |
| `client/fingerprint/zstorage_windows.go` | mksyscall | `storage_windows.go` | C1 |

GitHub's `generated.yml` workflow already compares the regenerated codec file. The reviewer records whether it runs on every change of the inputs.

### 9.2 The UI

The UI is a track of its own (U1-U4), deferred: it is reviewed last, and only on a separate request, because the UI will still change (decision D3). When it runs, it comes after the HTTP API blocks (A2) and the link block (K1), so it reads a stable HTTP contract. The UI tests run in the UI test container (`norca-uitest:chromium`, `build.ps1 UiTest`). `ui/` is excluded from golangci-lint; its lint is `npm run lint` from `ui/package.json` (ember-template-lint and the script linters).

### 9.3 The e2e tests

The e2e suites are reviewed last (E1), for test validity. They need a running cluster, so this plan does not run them. The benchmarks (`internal/benchmarks`, `scheduler/benchmarks`) are read for what they measure; they are not run (bench runs are limited to 5 minutes and need the maintainer's approval for longer).

### 9.4 Test helpers

Test helpers are reviewed where they matter:

- `testutil` and `norca/mock` in B14, because production code imports them;
- `client/testutil` in B17, `plugins/drivers/testutils` in B20, `helper/testtask` in B20, `plugins/csi/fake` and `testing` in B13, `norca/backup/s3fake` in B19, `controller/fake` and `envtest` in B06, `api/internal/testutil` in B04, `helper/tpmkey/tpmtest` and `helper/telemetry/otlptest` in B01, `ci` in B01;
- in every other block only when a test of the block depends on them and the helper looks wrong.

## 10. Tooling per block

The reviewer runs these. They support the reading; they do not replace it.

### 10.1 Static checks

| Tool | Command (from `norca/`, per block package list) | Notes |
| --- | --- | --- |
| go vet | `go vet <pkgs>` for `GOOS=linux`, `windows`, `darwin` | the three platforms pick different files |
| golangci-lint v2.15.0 | `golangci-lint run <pkgs>` with `norca/.golangci.yml` | first run: record the baseline per block |
| staticcheck | `staticcheck <pkgs>` | also part of golangci-lint; run alone for the checks the config turns off |
| logcheck | `go -C tools build -o <bin>/logcheck ./logcheck/cmd/logcheck`, then `go vet -vettool=<bin>/logcheck <pkgs>` for linux and windows | the log convention of the hclog calls (as in `test.yml`) |
| govulncheck | `govulncheck ./...` per module | for B02, B03, B04, B06, B10, B12, B13 (the blocks that wrap third-party libraries) and once for the whole main module in stage 1; record the reachable findings in the block that calls the vulnerable code |
| build tags | `go build -tags "ui codegen_generated release" ./...` and without tags | the release build differs (generated codec, no mock driver) |

### 10.2 Tests

- **Unit tests** of the block's packages, in the Linux test container (`norca-gotest` image). TLS tests run there too, because the Windows host intercepts TLS.
- **Race detector:** `go test -race -count=1 -timeout 5m` per package or per test group. The large packages (`norca`, `client`, `command/agent`, `scheduler`, `norca/state`, `norca/structs`) are run in groups with `-run` patterns that match the block's test files, so that each run stays within 5 minutes.
- **Coverage:** `go test -coverprofile` per package; the reviewer records the coverage of the block's files and lists the functions with no coverage among the risky ones.
- **Generated codec:** `-tags codegen_generated` for the RPC and FSM tests of B07, B09, S1-S8 (as in `test.yml`).
- **Platform:** the Windows-specific files are built with `GOOS=windows go vet`; their tests run on the host where they need Windows.

### 10.3 Limits

- A single test run lasts at most 5 minutes (`-timeout 5m`). A package whose tests take longer is split into runs by `-run` pattern.
- Lab VMs and test containers together use at most 24 vCPU. A test container gets a CPU limit (for example `--cpus 8`), and at most three run at once when no lab VM is up.
- A test that fails on `main` before any change still needs its cause: it is a finding of the block (or of the block where the cause is).
- The test suite of the main module is not in CI for most packages (section 3.2). The first run of each block is its baseline.

## 11. Estimate

| What | Count |
| --- | --- |
| Stages | 11 |
| Blocks | 46: 44 code blocks (B01-B25, S1-S8, C1-C4, A1, A2, L1-L3, E1) and 2 link blocks (K1, K2) |
| Review sessions (base) | 142: 137 for the Go code blocks, 3 for K1, 2 for K2; the extra sessions of section 2.6 are included |
| Reserve for re-checks (section 2.4) and fixes of found defects | about 14 sessions (10 %) |
| Stage 1 baseline runs (lint, vet, vulncheck, test baseline of the whole module) | 2 sessions |
| Total | about 158 sessions |
| Longest chain with unlimited reviewers | 79 sessions |
| With two reviewers (server track and client track) | about 80 to 85 sessions of calendar time |
| Deferred UI track (U1-U4, on a separate request) | 16 sessions, plus its reserve; counted again before it starts |

The fixes themselves are not in the estimate. Their size depends on the findings.

The 137 sessions of the Go code blocks are 124 sessions at 5,000 lines each, plus 13 extra sessions (section 2.6): 5 for link hubs (B15, B20, S5, A1, A2), 2 for generated-code and protocol checks (B07, B13), 1 for cryptography (B03), 1 for the concurrency of the rebalancer controller (B25), 5 for weak tests (B05, B09, B11, B14, L3), less 1 for the small fixture block (B14). The rebalancer files in B09, S3 and the client blocks (section 3.4) are not in these sizes yet; the recount of section 13 adds them.

## 12. Decisions

The maintainer's decisions of 2026-12-20 on the open questions of the first draft:

- **D1. The submodules stay in the plan.** `api`, `jobspec2`, `helper/externalspec`, `helper/resourcespec` and `compat/upstreamapi` (imported by the main module), and `controller` and `tools` (not imported), are reviewed in B04, B05 and B06.
- **D2. Rigger gets a plan of its own, later.** Until then this plan treats `../rigger` and `../rigger/cli` as a third-party dependency, whose contract is checked where Norca calls it (link N20; blocks S8, A1, L3).
- **D3. The UI comes last, on a separate request.** The UI will still change, so its track (U1-U4) is deferred: it is not in the stages or the estimate, and starts only when the maintainer asks for it (section 6, "Deferred: the UI track").
- **D4. The uBixVault subtree is fixed here.** A finding in `secretstore/ubix` is fixed in the subtree, and `tools/ubixsync` is adapted so that the next sync keeps the fix.
- **D5. Findings go to `design/code-review/`:** an `INDEX.md` and one file per block (section 8). The maintainer commits them with the `design/` folder.
- **D6. A session is about 5,000 non-test lines,** with the tests and the links. The size is checked again after stage 1, against what the reviewers managed.
- **D7. The server track (stage 7) and the client track (stages 6 and 8) run in parallel,** with two reviewers. K1 joins them.
- **D8. The test helpers in the release binary are a finding to investigate.** The release build links `norca/mock`, `testutil`, `ci` and `helper/testlog`; this is probably not intended. B14 traces which non-test files pull them in, and proposes how to keep them out.
- **D9. Fixes come after each block,** as section 2.3 says, so that the next block rests on stable code.
- **D10. The review runs on Opus 5.6 at medium effort.** Every review session is an agent run on Opus 5.6 (`claude-opus-5-6`) with medium effort (section 2.6). Changed from Fable on 2026-12-22.
- **D11. Every fix in a low-level block gets an impact check.** Before it is merged, the fix is checked for what it changes in the blocks above it: the changed contract, its callers, the links, the tests of the dependent packages (section 2.7).
- **D12. The rebalancer is in the plan (maintainer, 2026-12-21).** Its package is block B25 in stage 5, its other files are read in the blocks of their packages (section 3.4), and link block K2 reads the feature as one after both tracks. Links N21 (drain ownership) and N22 (allocation data migration) are added. The code under review is the merged state at the time the block starts, so the phases built until then are in it.

## 13. How the numbers were made

All numbers come from read-only runs on d100d4dcf. The scripts are in [code-review-tools/](code-review-tools/):

| Script | What it does |
| --- | --- |
| `graph.py` | Reads `go list -e -json ./...` of the main module (for `GOOS=linux`, `windows`, `darwin`) and of each submodule, keeps the imports between Norca packages, counts the lines of every `.go` file per package, marks generated files ("Code generated ... DO NOT EDIT.", `*.pb.go`, bindata), computes the import levels and writes `pkgs.json`. |
| `blocks.py` | Assigns packages, and the files of the split packages, to blocks; computes sizes, block dependencies, the order check, the sessions and the critical path; writes the CSV. |
| `xref.go` | A name-based cross reference of one package directory: which file uses the top-level names of which other file. Run with `go run xref.go <dir>`. |
| `partmatrix.py`, `bestorder.py` | The reference matrix between the parts of a split package and the order with the fewest forward references. |
| `files.py` | The files of one package with their line counts and matching test lines. |

To redo the numbers after the code changes:

1. In `norca/`: `GOOS=<os> go list -e -json ./... > <dir>/list_main_<os>.json` for linux, windows and darwin; in each submodule: `GOOS=linux go list -e -json ./... > <dir>/list_<module>.json`.
2. `python graph.py <dir> <norca dir>`.
3. `python blocks.py <dir>/pkgs.json <norca dir> code-review-blocks.csv`. It prints the order violations; the list must be empty.
4. For a split package: `go run xref.go <package dir> > xref.txt`, then `python bestorder.py <package> xref.txt`.

The CSV columns: `id`, `stage`, `name`, `nontest_lines`, `test_lines`, `generated_lines`, `test_ratio`, `depends_on_direct`, `depends_on_all`, `test_only_deps`, `sessions`, `packages`, `state` (section 8.1; the state is kept by hand in `STATE` of `blocks.py`). The UI and K1 rows have estimated sizes and their scope in `packages`.
