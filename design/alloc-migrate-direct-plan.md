<!--
SPDX-FileCopyrightText: 2026 Norca contributors
SPDX-License-Identifier: MPL-2.0
-->

# Direct alloc data migration inside a datacenter: implementation plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** add a second path for `ephemeral_disk { migrate = true }` data: a direct client-to-client copy inside a datacenter, chosen by `client { alloc_migrate { mode = "auto" | "direct" | "relay" } }`. Between datacenters the data always takes the server relay.

**Architecture:** every client with TLS on opens a small TLS listener (port 4651). It serves only the snapshot of an allocation, and it accepts only the region's client certificate, a valid migrate token and a valid *direct token*. The servers hand out the direct token, with the old node's listener address, in `Node.GetClientAllocs`, and only for a replacement in the old node's datacenter. The new client's alloc watcher chooses the path by mode and datacenter. Both paths reuse the snapshot writer of `client/alloc_snapshot.go` and the receiver of `client/allocwatcher` (`snapshotReader`, `streamAllocDir` with `os.Root`).

**Tech Stack:** Go 1.27, go-msgpack codec (codecgen through `norca/scripts/codecgen.sh`), `crypto/tls`, `golang.org/x/crypto/blake2b`. Deployer: Go and the plan YAML. Docs: Hugo. Lab: labctl.

**Spec:** `E:\orchestrate\norca\design\rebalancer.md`, sections 6.4 and 6.5 and "Phase 5: the direct path inside a datacenter" (approved by the user 2026-12-20).

## Global Constraints

- **Branches and base.** Branch `feat/alloc-migrate-direct` in the norca, norca-doc, norca-lab and norca-deployer worktrees under `E:\orchestrate\wt\allocdirect\`.
  - norca, doc and lab are based on `feat/alloc-data-relay` (norca PR #43, doc #47, lab #5). If those are merged when the work starts, base on origin/main instead.
  - norca-deployer is based on its origin/main.
- **Modes and defaults** are exactly `auto` (default), `direct`, `relay`. The port defaults to `4651`.
- **Path table (spec 6.5):**

  | Mode | Old node in the same datacenter | Old node in another datacenter |
  | --- | --- | --- |
  | `auto` | Direct. If the connection cannot be made, the relay for this attempt and the rest of the migration. | The relay at once. |
  | `direct` | Direct only. A failure is retried like a relay failure. | No migration. |
  | `relay` | The relay. | The relay. |

  In `auto`, "cannot be made" means: the connection is refused, it is not made within the connect timeout of 5s, or no direct address is published.
- **Retries.** A cut stream (a failure after the first byte) is retried on the same path. Only a failure to connect switches `auto` to the relay. The attempts, waits and idle timeout are the existing `migrateAttempts`, `migrateRetryWait`, `migrateRetryMaxWait` and `migrateIdleTimeout`.
- **No direct path between datacenters,** whatever the network allows. The servers give the direct token only to a same-datacenter replacement. The old client checks the token against its own datacenter.
- **The listener** serves the snapshot only: no exec, no fs, no proxied API.
  - It requires a client certificate named `client.<region>.norca`.
  - It is not opened when the agent's `tls.rpc` is off.
- **Same snapshot bytes** as the relay: `AllocSnapshotFrame` frames of at most `AllocSnapshotFrameSize` (64 KiB), with the `End` frame.
- **Metrics:** `norca.client.allocs.migrate.{bytes,duration,failed}` get the label `path` (`direct`, `relay`). The task event `Previous Data Not Migrated` names the path of the last attempt.
- **Codecs.**
  - A new wire type in `client/` goes in `client/structs/structs.go`.
  - A changed type in `norca/structs` is regenerated with `bash generate.sh` in `norca/norca/structs`; the client one with `go generate ./client/structs/`.
  - The guard tests `TestGeneratedCodec_CoversStructTypes` in both packages must pass, with and without `-tags codegen_generated`.
- **Source rules.** Norca code from v1.6.5 only, no newer Nomad code, no web research on Nomad.
  - Commit trailers: `Source-Rule: independent-development` (new feature) or `independent-fix`.
  - `git commit -s` with `Co-Authored-By: Claude Opus 5.5 <noreply@anthropic.com>`.
  - Stage files by name, never `git add -A`. Never skip hooks.
- **Text rules.** Code, commits and docs are in English.
  - Public docs never link `norca/design`.
  - No "clean room", no Nomad migration wording, no Nomad API compatibility claim.
- **Tests** run in the Linux container: `DT_BUILD=0 bash "$TEMP/dt.sh" <worktree> go test ...`.
  - At most 5 min per run.
  - At most 24 vCPU for lab VMs plus test containers (`DT_CPUS=8` while a lab runs).
- **Go work** loads cc-skills-golang (golang-how-to first).
- **CHANGELOG.** The norca CHANGELOG gets one entry under the unreleased section (feature).
- **Not changed:** the HTTP snapshot endpoint stays removed, and the node scaler is not touched.

## Review Focus

1. **A client of another datacenter holds a direct token for the same allocation.** It can only have got it from a server bug or a replay. Expected: the old client refuses it (403), because the token binds the old node's datacenter. Test: Task 1, `TestDirectMigrateToken_BindsDatacenter`; Task 3, `TestAllocMigrateListener_RefusesOtherDatacenterToken`.
2. **A peer with a valid server certificate, or the client certificate of another region, connects to 4651.** Expected: the handshake fails. Test: Task 3, `TestAllocMigrateListener_RequiresRegionClientCert`, with the `server.<region>.norca` and `client.other.norca` cases.
3. **`auto` with the port firewalled (packets dropped, not refused).** Expected: after 5s the same attempt goes to the relay and the migration succeeds. Test: Task 4, `TestRemotePrevAlloc_AutoFallsBackOnConnectTimeout`, with a listener that accepts TCP and never answers TLS.
4. **The direct stream is cut after some bytes.** Expected: a retry on the direct path (not the relay), from a fresh temporary dir, with no leftover files. Test: Task 4, `TestRemotePrevAlloc_DirectCutRetriesDirect`.
5. **More than 4 replacements pull from one old node at once.** Expected: the fifth is answered with a retryable "busy" (code 503), and it succeeds on a later attempt. Test: Task 3, `TestAllocMigrateListener_BoundsConcurrentTransfers`.

---

### Task 1: The direct token and the servers' answer

**Files:**
- Modify: `norca/norca/structs/funcs.go`, next to `GenerateMigrateToken` / `CompareMigrateToken`.
- Modify: `norca/norca/structs/structs.go`:
  - `NodeClientAllocsResponse` gains `DirectMigrates map[string]*DirectMigrate`;
  - the new type `DirectMigrate`;
  - the const `NodeAttrAllocMigrateAddress = "norca.alloc_migrate.address"`.
- Modify: `norca/norca/node_endpoint.go`, in the `GetClientAllocs` loop around line 1424.
- Regenerate: `norca/norca/structs/structs.generated.go`.
- Test: `norca/norca/structs/funcs_test.go`, `norca/norca/node_endpoint_test.go`.

**Interfaces:**
- Produces:
  - `func GenerateDirectMigrateToken(allocID, datacenter, nodeSecretID string) (string, error)`
  - `func CompareDirectMigrateToken(allocID, datacenter, nodeSecretID, token string) bool`
  - `type DirectMigrate struct { Datacenter string; Address string; Token string }`
  - `NodeClientAllocsResponse.DirectMigrates`, keyed by the **new** allocation's ID like `MigrateTokens`.

- [ ] **Step 1: Write the failing tests.**
  - `TestDirectMigrateToken_BindsDatacenter`: a token made for `("a1", "dc1", secret)` compares true for the same values, and false when one of these changes: the alloc, the datacenter (`"dc2"`), or the secret. It also compares false for the migrate token `GenerateMigrateToken("a1", secret)`, and for `"x"`.
  - `TestClientEndpoint_GetClientAllocs_DirectMigrates` checks three cases:
    - the previous node is in the same datacenter and has the attribute `norca.alloc_migrate.address = "10.0.0.5:4651"`: the entry is `{Datacenter: "dc1", Address: "10.0.0.5:4651"}`, with a Token that `CompareDirectMigrateToken(prevID, "dc1", prevNode.SecretID, tok)` accepts;
    - the previous node is in `dc2`: the entry is `{Datacenter: "dc2"}`, with no address and no token;
    - the previous node is in the same datacenter without the attribute: the entry is `{Datacenter: "dc1"}`, with no address and no token.

    In all three cases `MigrateTokens` is unchanged.
- [ ] **Step 2: Run them and see them fail** (undefined names).
  `DT_BUILD=0 bash "$TEMP/dt.sh" E:/orchestrate/wt/allocdirect/norca go test ./norca/structs/ -run TestDirectMigrateToken && ... go test ./norca/ -run TestClientEndpoint_GetClientAllocs_DirectMigrates`
- [ ] **Step 3: Implement the token.** It is blake2b-512, keyed with the node secret, over `"norca-alloc-migrate-direct\x00" + allocID + "\x00" + datacenter`, in URL-safe base64. The compare is constant-time, like `CompareMigrateToken`.
- [ ] **Step 4: Fill `DirectMigrates` in `GetClientAllocs`.** Do it where the migrate token is made, from `allocNode.Datacenter` and `allocNode.Attributes[NodeAttrAllocMigrateAddress]`. Compare against the datacenter of the requesting node (`args.NodeID` looked up once before the loop).
- [ ] **Step 5: Regenerate the codec** (`bash generate.sh` in `norca/norca/structs`). Run the Step 2 tests and `TestGeneratedCodec` with and without `-tags codegen_generated`: all pass.
- [ ] **Step 6: Commit:** "norca: give a same-datacenter replacement the direct token of its previous allocation".

### Task 2: The `alloc_migrate` agent setting

**Files:**
- Create: `norca/norca/structs/config/alloc_migrate.go`, with `AllocMigrateConfig { Mode *string \`hcl:"mode"\`; Port *int \`hcl:"port"\`; ExtraKeysHCL }` plus `Copy`, `Merge` and `Validate`.
- Create: `norca/client/config/alloc_migrate.go`. The internal copy is `AllocMigrateConfig { Mode string; Port int }`, with constants `AllocMigrateAuto = "auto"`, `AllocMigrateDirect = "direct"`, `AllocMigrateRelay = "relay"` and `DefaultAllocMigratePort = 4651`, and the function `AllocMigrateConfigFromAgent(*config.AllocMigrateConfig) *AllocMigrateConfig`.
- Modify: `norca/command/agent/config.go`. `ClientConfig` gets `AllocMigrate *config.AllocMigrateConfig \`hcl:"alloc_migrate"\``, beside `Drain`, plus the Merge and the default config.
- Modify: `norca/command/agent/agent.go`, which converts the setting into `client/config.Config.AllocMigrate`.
- Modify: `norca/client/config/config.go`, which gets the field `AllocMigrate *AllocMigrateConfig`.
- Test: `norca/norca/structs/config/alloc_migrate_test.go`, `norca/command/agent/config_parse_test.go` (and its fixture), `norca/command/agent/config_test.go`.

**Interfaces:**
- Produces: `client/config.Config.AllocMigrate` (never nil after the agent's conversion) with `Mode` and `Port`.

- [ ] **Step 1: Write the failing tests.**
  - Parsing `client { alloc_migrate { mode = "direct" port = 4700 } }` gives `Mode "direct"` and `Port 4700`.
  - Merge: the later file wins field by field.
  - `Validate` refuses:
    - `mode = "fast"`, with an error naming the three modes;
    - `port = 0` and `port = 70000`;
    - a port equal to any of the agent's `ports.http`, `rpc`, `serf`, `bus`, `bus_cluster` or `bus_leafnode`, with an error naming the clashing key.
  - No block at all gives `auto` and `4651` in the client config.
- [ ] **Step 2: Run the tests and see them fail.**
- [ ] **Step 3: Implement the setting** in the files above. The port check lives in the agent's config validation, which knows the ports.
- [ ] **Step 4: Run the tests** (`./norca/structs/config/`, `./command/agent/ -run "AllocMigrate|ParseConfig"`): they pass.
- [ ] **Step 5: Commit:** "command/agent: the client setting alloc_migrate".

### Task 3: The snapshot listener on the old client

**Files:**
- Modify: `norca/client/structs/structs.go`, adding `type AllocDirectSnapshotRequest struct { AllocID string; MigrateToken string; DirectToken string }` (no embedded `QueryOptions`). Regenerate with `go generate ./client/structs/`.
- Modify: `norca/client/alloc_snapshot.go`. Split out `func (a *Allocations) sendSnapshot(encoder *codec.Encoder, allocID string) (*int64, error)`: everything after the token check. The RPC handler and the listener both call it.
- Create: `norca/client/alloc_migrate_listener.go`, with:
  - `type allocMigrateListener struct`;
  - `func (c *Client) startAllocMigrateListener() error`, called from client start after the TLS setup;
  - `func (c *Client) allocMigrateAddress() string`;
  - close on shutdown;
  - re-create on `reloadTLSConnections`.
- Modify: `norca/client/fingerprint/nomad.go`, or the client's node setup, if the address is only known there. It sets the attribute `norca.alloc_migrate.address` while the listener runs, and removes it when the listener is off.
- Test: `norca/client/alloc_migrate_listener_test.go`.

**Interfaces:**
- Consumes: Task 1's `CompareDirectMigrateToken` and `NodeAttrAllocMigrateAddress`, and Task 2's `Config.AllocMigrate.Port`.
- Produces:
  - **Wire format.** A TLS connection with ALPN `norca-alloc-migrate/1`. The new client sends one msgpack `AllocDirectSnapshotRequest`. The old client answers with `AllocSnapshotFrame`s, the same as the relay: payload frames, then `End`; or an `Error` frame (`*RpcError` with a code).
  - **Address.** The host of the node's advertised HTTP address, joined with `alloc_migrate.port`.
  - **Bind.** The client's HTTP bind address.

- [ ] **Step 1: Write the failing tests** (TLS from the testdata CA of `helper/tlsutil`).
  - `TestAllocMigrateListener_SendsSnapshot`: a valid request for a running alloc gives a tar with its `alloc/data` file and an `End` frame.
  - `TestAllocMigrateListener_RequiresRegionClientCert`: the handshake fails for a `server.global.norca` certificate, a `client.other.norca` certificate and no certificate.
  - `TestAllocMigrateListener_RefusesOtherDatacenterToken`: a direct token for `dc2` (the node is in `dc1`) gets code 403. So do a bad migrate token, and a token for another alloc.
  - `TestAllocMigrateListener_NoListenerWithoutTLS`: with `tls.rpc` off, no listener and no attribute.
  - `TestAllocMigrateListener_BoundsConcurrentTransfers`: with 4 transfers held open, the fifth gets code 503. After one ends, a new one succeeds.
  - `TestAllocMigrateListener_RefusesOtherALPN`: the protocol `h2` fails the handshake.
- [ ] **Step 2: Run the tests and see them fail.**
- [ ] **Step 3: Implement.** The TLS config comes from `tlsutil.NewTLSConfiguration(cfg.TLSConfig, true, true)` → `IncomingTLSConfig()`, plus `NextProtos` and a `VerifyPeerCertificate` that accepts only `client.<region>.norca`, the same name rule as `validateRPCRegionPeer` in `norca/server.go`. A semaphore of 4 bounds the transfers. Each connection gets a read deadline of `migrateIdleTimeout` for the request.
- [ ] **Step 4: Run** `go test -race ./client/ -run "AllocMigrateListener|Snapshot"` and `go test ./client/structs/ -run TestGeneratedCodec` (with and without the tag): they pass.
- [ ] **Step 5: Commit:** "client: a TLS listener that sends the snapshot of an allocation to a replacement in its datacenter".

### Task 4: The choice of path on the new client

**Files:**
- Modify: `norca/client/client.go`. `allocUpdates` carries `directMigrates` next to `migrateTokens`, and `addAlloc` passes the entry into `allocwatcher.Config`.
- Modify: `norca/client/allocwatcher/alloc_watcher.go`:
  - `Config` gets `DirectMigrate *structs.DirectMigrate`;
  - `remotePrevAlloc` gets `direct *structs.DirectMigrate`, `mode string` and `relayOnly bool`;
  - `fetchSnapshot` becomes `fetchRelay`, and there is a new `fetchDirect(ctx context.Context, dest string) (int64, error)`;
  - `migrateAllocDir` picks the path per attempt;
  - the metrics get the label `path`.
- Modify: `norca/client/allocrunner/migrate_hook.go`, so the task event message ends with `" (path: direct)"` or `" (path: relay)"`.
- Test: `norca/client/allocwatcher/alloc_watcher_test.go`, `norca/client/allocrunner/migrate_hook_test.go`.

**Interfaces:**
- Consumes: Task 1's `DirectMigrate`, Task 2's `Config.AllocMigrate.Mode`, and Task 3's wire format, ALPN and address.
- Produces:
  - `var errMigrateDirectUnreachable` (a failure to connect: refused, the 5s dial timeout, or no address);
  - `const migrateDirectDialTimeout = 5 * time.Second`;
  - `func (p *remotePrevAlloc) lastPath() string` for the hook's message.

- [ ] **Step 1: Write the failing tests** (a fake old client: the Task 3 listener on a test node, and the existing relay fake).
  - `TestRemotePrevAlloc_PathTable`: a table over mode × {same dc with address, same dc without address, other dc}. It checks which fake received the request, and `lastPath()`, against the Global Constraints table.
  - `direct` with the other datacenter fails at once (no attempts), with the error text `direct mode, the previous allocation is in datacenter dc2`. `direct` with the same datacenter and no address fails with `direct mode, the previous node has no direct listener`.
  - `TestRemotePrevAlloc_AutoFallsBackOnConnectTimeout`: the address points to a listener that accepts TCP and never speaks TLS. In `auto` the relay fake gets the request after about 5s (the test sets the dial timeout lower through a field, like `retryWait`), and the data arrives.
  - `TestRemotePrevAlloc_AutoFallsBackOnRefused`: a closed port goes to the relay without waiting for the timeout.
  - `TestRemotePrevAlloc_DirectCutRetriesDirect`: the direct fake cuts the stream after 10 KiB on the first attempt. The second attempt is direct again, the relay fake gets nothing, and the temporary dir of the first attempt is gone.
  - `TestRemotePrevAlloc_MetricsPathLabel`: with an in-memory sink, `bytes` and `duration` carry `path=direct` after a direct migration.
  - `TestMigrateHook_EventNamesPath`: the event message ends with `(path: relay)` after a failed relay migration.
- [ ] **Step 2: Run the tests and see them fail.**
- [ ] **Step 3: Implement.** The dial is `tls.DialWithDialer` with the client's outgoing TLS config (its agent certificate), `ServerName` `client.<region>.norca` and ALPN `norca-alloc-migrate/1`. The receiver after the request is the existing `snapshotReader` + `streamAllocDir`. `migrateErrRetryable` treats a code 503 from the listener as retryable on the same path.
- [ ] **Step 4: Run.**
  - `go test -race ./client/allocwatcher/ ./client/allocrunner/ -run "Migrat|RemotePrevAlloc"`, plus `go test -race ./client/ -run "Snapshot|Relay|AllocMigrate"`: they pass.
  - The same tests with `-tags codegen_generated`: they pass.
- [ ] **Step 5: Commit:** "client: move the data of a migrating allocation directly inside its datacenter".

### Task 5: Norca docs and CHANGELOG

**Files:**
- Modify (norca-doc):
  - `content/docs/job-specification/ephemeral_disk.md`: the two paths, the modes, "inside a datacenter only", and the old node must still be up;
  - `content/docs/configuration/client.md`: the `alloc_migrate` block, with its parameters, defaults and an example;
  - `content/docs/install/production/requirements.md`, or wherever the port table is: port 4651 TCP, client to client inside a datacenter, TLS required;
  - `content/docs/operations/metrics-reference.md`: the `path` label.
- Modify (norca): `CHANGELOG.md`, one feature entry.

- [ ] **Step 1: Write the pages.** Use the formatting by hand of the existing pages (doc formatting style), no link into `norca/design`, and only the terms of the spec.
- [ ] **Step 2: Run the Hugo 0.167.0 build and the link check** (`ghcr.io/gohugoio/hugo:v0.167.0`, as in the norca-doc CI): no errors.
- [ ] **Step 3: Commit** the doc ("docs: the direct path of ephemeral_disk migrate inside a datacenter") and the norca CHANGELOG, with the Task 4 commit or a commit of its own.

### Task 6: The deployer opens the port inside a datacenter

**Files:**
- Modify: `norca-deployer/pkg/plan/types.go`:
  - `PortsConfig` gets `AllocMigrate int \`yaml:"alloc_migrate,omitempty"\``, with default 4651 through `func (p PortsConfig) AllocMigratePort() int`;
  - `FirewallConfig` gets `MigrateCIDRs map[string][]string \`yaml:"migrate_cidrs,omitempty"\``, keyed by datacenter;
  - `ClientSettings` gets `AllocMigrate *AllocMigrateSettings \`yaml:"alloc_migrate,omitempty"\`` with `Mode string`.
- Modify: `norca-deployer/pkg/plan/validate.go`. The port must be 1-65535 and must not overlap the other Norca ports, with the same error form as `libvirt_test.go:168`. The mode must be one of the three. A `migrate_cidrs` key that names no datacenter of the plan is an error.
- Modify: `norca-deployer/internal/engine/generator.go`. It writes `client { alloc_migrate { mode = ... port = ... } }`: mode only when set, port only when not 4651.
- Modify: `norca-deployer/internal/engine/firewall.go`. On a node that runs a client, it adds `firewall.Extra{Port: <port>, Proto: "tcp", Sources: ...}`. The sources are `MigrateCIDRs[<the node's datacenter>]`, or, if unset, the `/32` (or `/128`) of `ClusterAddress` of every client-running node of the plan in the same datacenter (`plan.NodeDatacenter`), itself included.
- Modify: `norca-deployer/doc/networking-and-tuning.md`, then sync the deployer section into norca-doc the usual way.
- Test: `pkg/plan/validate_test.go`, `internal/engine/firewall_test.go`, `internal/engine/generator_test.go`.

**Interfaces:**
- Consumes: Norca's `client { alloc_migrate { mode, port } }` (Task 2) and default port 4651.

- [ ] **Step 1: Write the failing tests.**
  - With two client nodes in `dc1` and one in `dc2`: the `dc1` node's spec has the rule for 4651 from exactly the two `dc1` addresses, and the `dc2` node only from its own.
  - `migrate_cidrs: {dc1: ["10.1.0.0/24"]}` replaces the `dc1` sources.
  - A server-only node gets no rule.
  - Validate refuses `ports.alloc_migrate: 4649` with "overlaps the Norca port 4649 (network.ports.bus)", `mode: fast`, and `migrate_cidrs: {nodc: [...]}`.
  - The generator writes no `alloc_migrate` block for defaults, and `mode = "relay"` when set.
- [ ] **Step 2: Run the tests and see them fail.**
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** `go test ./pkg/plan/ ./internal/engine/ -run "Firewall|AllocMigrate|Validate|Generator"`, plus golangci-lint v2.15.0 as the deployer CI does: they pass.
- [ ] **Step 5: Commit:** "plan, engine: open the direct migration port to the clients of the same datacenter".

### Task 7: Lab

**Files:**
- Modify: `norca-lab/cases/multidc/plan.yaml.tmpl`. Add `nt-r2-dc1` as a client-only node with `datacenter: r1-dc1`, using the client-only pattern of `cases/gate/plan.yaml.tmpl`.
- Modify: `norca-lab/labctl/multidc_migrate.go`, and the existing node checks of `verifyMultiDC` where a node count is assumed.
- Modify: `norca-lab/runs/README.md` and the run records.

**Interfaces:**
- Consumes: everything above. The lab binary is built from the norca worktree (`build.ps1 Binary -NorcaDir`), and the deployer from its worktree. Pass every `-XxxDir` and `-BinDir E:\orchestrate\norca-lab\bin`.

- [ ] **Step 1: Extend `multidc-migrate`.**
  - (a) The job is pinned to `r1-dc1` and drained from one of its two nodes. The replacement in `r1-dc1` holds the first ID, and the client log of the new node says the path was direct (the attribute of the old node is set; the log line "migrated previous alloc" with `path=direct`).
  - (b) The existing cross-datacenter step still uses the relay (`path=relay` in the log).
  - (c) On the old `r1-dc1` node, nftables drops 4651. In `auto`, the same-datacenter migration falls back to the relay and holds the data.
  - (d) With `client_settings.alloc_migrate.mode: direct` on the receiving node (a plan variant or a client config reload), a cross-datacenter replacement gets the task event `... direct mode, the previous allocation is in datacenter ...`.
- [ ] **Step 2: Run the case.** Expected: PASS. Then a contrast run with the binary of the base branch: the direct-path checks (a, c) fail, and the rest pass.
- [ ] **Step 3: Commit** the lab changes and the run records.
