<!--
SPDX-FileCopyrightText: 2026 Norca contributors
SPDX-License-Identifier: MPL-2.0
-->

# Clients that survive a restore-bootstrap resync themselves

**Status: built 2026-12-09 and 10** (from `4b3746aa29` to `c8b788b863`): the client setting is `client.auto_resync`, on by
default only when the RPC of the client uses TLS. The text below is the design of 2026-12-05, as it was written
before that; "today" in it means the state before. Direction decided by the maintainer on 2026-12-05 (variant a): the
**leader** refuses a client whose state comes from another cluster history and tells it to resync; the client
then runs the manual procedure of today by itself. A first attempt with a "restore generation" was reverted
(section 7). The questions of [section 14](#14-decisions) were decided by the maintainer on 2026-12-05: the
proposals were accepted, with two changes (7: no automatic resync without TLS unless enabled explicitly; 12: a
runner that does not stop holds the node in `initializing`). Section 15 describes the operation and what can
go wrong from the operator's side.

Paths are relative to the repository root (`norca/client/...`, `norca/norca/...`); line numbers are of main at
8fc43face.

## 1. In one paragraph

Every state history of a region gets a **lineage**, a random ID kept in the cluster metadata. A
restore-bootstrap gives the new cluster a new lineage; a restore inside the same cluster keeps it. A client
remembers the lineage it got from the leader and reports it, with the highest Raft index it has seen, in
every registration and heartbeat. Both RPCs are writes, so they always reach the leader. When the leader is
settled (consistent reads ready, no restore pending) and the client's lineage differs, or its index is above
the leader's applied index, the leader commits a **resync mark** on the node: the node goes to
`initializing`, its allocations are marked lost and its node evaluations are created, all in one Raft entry.
Only then does it answer "resync required". The client confirms the mark, stops every allocation cleanly
(tasks, mounts, CSI, networks), removes its allocation state but keeps its node ID, secret, dynamic node
metadata and plugin state, and registers again with the new lineage and index 0. The scheduler places the
work again. A crash on either side resumes the procedure, because both halves are persisted.

## 2. What happens today

### 2.1 How a client follows the servers

- **Registration:** `Client.registerNode` (`norca/client/client.go:2058`) sends `Node.Register`.
  `Node.Register` (`norca/norca/node_endpoint.go:100`) forwards to the leader (`:110`), checks the secret
  against the stored node (`:198-202`) and commits `NodeRegisterRequestType`. A node that is in the restored
  state with the same secret is accepted, so a surviving node registers fine.
- **Heartbeat:** `Client.updateNodeStatus` (`norca/client/client.go:2110`) sends `Node.UpdateStatus`, which
  is forwarded to the leader too (`norca/norca/node_endpoint.go:561`, forward at `:568`). The status is
  committed only when it changes; otherwise only the heartbeat timer is reset. The heartbeat carries nothing
  about the client's history, so a surviving node stays `ready`.
- **Allocations:** `Client.watchAllocations` (`norca/client/client.go:2337`) runs a blocking
  `Node.GetClientAllocs` (`norca/norca/node_endpoint.go:1244`). The first query is consistent; the later ones
  allow stale reads (`client.go:2538`) and keep `MinQueryIndex` at the last answer's index (`:2540-2542`).
- **The stale-index guard:** an answer whose index is not above `MinQueryIndex` is dropped and the query is
  repeated (`client.go:2420-2424`, upstream issue 18267). Allocations are pulled only when their
  `AllocModifyIndex` is above the runner's (`client.go:2447`), and `diffAllocs` updates a runner only when the
  pulled index is higher (`norca/client/util.go:47`).
- **Restart:** `Client.restoreState` (`client.go:1222`) rebuilds every runner from the client state DB and
  runs it, reattaching to the tasks. Node ID and secret are the files `client-id` and `secret-id` in the state
  dir (`client.go:1458`, `:1465`); the dynamic node metadata is in the state DB (`client.go:1596-1630`).

### 2.2 What a restore-bootstrap does to it

`norca operator backup restore-bootstrap` (`norca/command/operator_backup_restore_bootstrap.go`) writes the
backup's keys and restores its Raft snapshot into a new single server through `Operator.SnapshotRestore`.
The restore marks itself (`RestorePendingRequest`, `norca/norca/fsm_restore_reconcile.go:43`), and the leader
then commits a restore reconcile (`norca/norca/restore_reconcile.go:119`, called from
`leader.go:405` before `setConsistentReadReady` at `:420`). In a new cluster the state moves *forward* with
the restore, so no state of before is kept (`fsm_restore_reconcile.go:80-120`): the reconcile only touches
every allocation at its own index, which is about the backup's index.

The cluster metadata comes from the backup, so the new cluster has the **old cluster ID**
(`ClusterMetadataSnapshot`, `norca/norca/fsm.go:1943`; `sameClusterHistory` at
`restore_reconcile.go:450` and the comment of `restoreReconciled` at `fsm_restore_reconcile.go:124-129` say
so). The cluster ID cannot tell the histories apart.

A client of the old cluster saw indexes up to the old cluster's last one, above the new cluster's:

- **Left running:** its `MinQueryIndex` is above every answer, so the guard drops them all. It gets nothing,
  not even new work, while its heartbeats keep the node `ready`.
- **Restarted with its state:** its runners hold `AllocModifyIndex` values above the new cluster's, so
  updates to the allocations it runs (a stop, a job update, a drain) are filtered out or ignored until the new
  cluster's index passes them.

The workaround is a manual procedure in the help text (`operator_backup_restore_bootstrap.go:74-85`), the
CHANGELOG and norca-doc `content/docs/operations/backup-restore.md`: save the dynamic node metadata, stop the
agent, restart the host (or stop the tasks and unmount the alloc-dir mounts), remove the client state but keep
`client-id` and `secret-id`, remove the alloc dir, point the agent at the new servers, start it and reapply
the metadata. `TestClient_RestoreBootstrapClientStateReset` (`norca/client/restore_reconcile_test.go:224`)
proves the procedure works.

## 3. Goals and non-goals

**Goals**

- A client of another history (restore-bootstrap, or a client moved from another cluster) converges without
  an operator touching the host: it ends up clean, under its own node ID, with its dynamic metadata, and its
  work is placed again.
- **Only the leader decides,** after it has applied everything committed, and the decision is a committed
  state change, visible as events.
- **No false positive** for a client of the same history: not after a normal full restore or snapshot
  restore, not through a server that is behind, not across a leader change.
- The client never acts on another server's view of allocations because of this feature. The stale-index
  guard stays as it is.
- A crash of the client or a leader change in the middle resumes or repeats the procedure; it is idempotent.

**Non-goals**

- Making the surviving client reach and trust the new servers. Addresses, TLS certificates and the CA are
  the operator's (or the deployer's) concern as today.
- Keeping running tasks alive across the resync. The work is stopped and placed again; data in
  `ephemeral_disk` (sticky or migrating) is lost, exactly as with the manual procedure.
- Repairing a client of the *same* history whose restore was not reconciled for a reason other than a lost
  mark (section 5.7).
- An operator command to resync a node on demand (decision 11).

## 4. Design

### 4.1 Lineage: which history a state belongs to

`structs.ClusterMetadata` (`norca/norca/structs/structs.go:1389`) gets a field `Lineage string`, a UUID.

- **Creation:** `generateClusterID` (`norca/norca/leader.go:2847`) writes a lineage together with the
  cluster ID. A state with a cluster ID but no lineage (dev clusters from before this change) gets one from
  the leader once at `establishLeadership`; `ClusterSetMetadata` learns to fill an empty lineage without
  touching the other fields.
- **Restore:** the restore reconcile decides the lineage of the restored state and carries it in its entry
  (`RestoreReconcileRequest.Lineage`), so every server applies the same value:
  - The mark keeps the cluster ID and lineage of the state *before* the restore. `notePendingRestore` records
    them from `old` in every case, also when the state moves forward (today it keeps `pre` only when the
    state goes back).
  - **Same cluster ID before and after:** the lineage of before is kept. That is a restore inside the same
    history (full restore, snapshot restore, or a backup older than an earlier restore-bootstrap of the same
    cluster): its clients saw that lineage, and the reconcile writes above their indexes.
  - **Different or missing cluster ID before:** a new UUID, chosen by the leader before `raftApply`. That is
    a restore-bootstrap (the new server made its own cluster ID before the restore) or a `-force` restore of
    another cluster's backup.
  - The apply writes it with `RestoreID` into `cluster_meta`
    (`norca/norca/state/state_store_restore_reconcile.go:174-186`).
- **Only these two writes** change a lineage. It is never derived from an index or a clock.

### 4.2 What the client reports

`NodeRegisterRequest` (`structs.go:693`) and `NodeUpdateStatusRequest` (`structs.go:743`) get:

```go
// StateOrigin is the history the client's local state comes from.
type StateOrigin struct {
	Lineage    string // the lineage the client adopted; empty before it has one
	Index      uint64 // the highest Raft index the client has seen
	AutoResync bool   // the client resyncs by itself (client.auto_resync)
}
```

- **Lineage** is persisted in the client state DB (a new key next to the node registration,
  `client/state/interface.go:131`) and survives restarts.
- **Index** is computed, not persisted: the maximum of the watcher's `MinQueryIndex` and the
  `AllocModifyIndex` of every runner. After a restart the runners restored from disk carry the old indexes,
  so the value is right without a write per watch round. A client without allocations that restarted reports
  0, and has nothing to repair.
- **Why registration and heartbeat, not `GetClientAllocs`:** both are writes and are forwarded to the leader
  by every server (`node_endpoint.go:110`, `:568`). They are authenticated by the node secret, run every few
  seconds, and are not blocking. `GetClientAllocs` is a blocking, stale-allowed read served by any server,
  which is exactly where C1 went wrong.

### 4.3 Where and how the leader decides

The check runs in `Node.Register` and `Node.UpdateStatus` after the forward, so only on the leader. A
follower forwards as today and never looks at `StateOrigin`. It decides only when **all** of these hold:

1. This server is the leader and `isReadyForConsistentReads()` is true (`norca/norca/server.go:2184`): it
   has applied everything committed before its term, and the restore reconcile, which runs before that flag
   is set (`leader.go:405`, `:420`), is done.
2. No restore mark is pending (`s.fsm.pendingRestoreMark() == nil`) and `restoreInProgress == 0`.
3. The cluster metadata has a lineage.
4. The caller is the node itself (`clientIdentity(args) == NodeID`, as in `node_endpoint.go:597-600`).
   `StateOrigin` from an ACL-token caller is ignored.

The client must resync when either is true:

- **Lineage:** `origin.Lineage != ""` and differs from the cluster's lineage.
- **Index:** `origin.Index > s.raft.AppliedIndex()`. In one history a client can only have seen indexes of
  committed, applied entries, and a settled leader has applied all of them. A higher index can only come
  from another history, or from a restore of this history that was never reconciled (a lost mark; 5.7).

An empty lineage with an index at or below the applied index is a new client or one of this history: no
resync. **No wall clock** takes part in the decision. Timestamps are only recorded for display.

### 4.4 The resync mark (a committed entry)

The decision is a new Raft message, `NodeResyncRequestType = 120`, with `IgnoreUnknownTypeFlag` like the other
restore messages (`structs.go:209-210`):

```go
type NodeResyncRequest struct {
	NodeID       string
	Reason       string      // "lineage" or "index"
	Reported     StateOrigin // what the client sent
	Lineage      string      // the cluster's lineage the client must adopt
	AppliedIndex uint64      // the leader's applied index at the decision
	Lost         []string    // the node's non-terminal allocations, marked lost
	Evals        []*Evaluation
	NodeEvent    *NodeEvent
	UpdatedAt    int64
	WriteRequest
}
```

The leader builds it from its state; the FSM applies it from the entry and the state only:

- **Node:** status `initializing`, so the scheduler places nothing there while the client cleans up; a new
  field `Node.Resync` (`{Lineage, RequestedIndex, RequestedAt, Reason}`) holds the open mark.
- **Allocations** in `Lost`: client status `lost`, client description "the client resynced with this cluster
  (state of another history)" (a new constant next to those of `norca/norca/structs/restore_reconcile.go`),
  and desired status `stop` with the same text as desired description, with the bookkeeping of a client
  update (deployment, job summary, quota, CSI claims). This is the end state the scheduler writes for the
  allocations of a node that went down; the mark's node is `initializing`, not tainted, so the scheduler does
  not write it itself, and a batch allocation with desired status `run` that is not failed would count as
  running and never be replaced. The scheduler replaces lost allocations whatever their reschedule policy,
  as for a node that went down. As for a node that went down, a lost `sysbatch` allocation is not run again
  while the job is unchanged.
- **Evaluations:** the node evaluations of `createNodeEvals`, so the replacements are placed.
- **Service registrations** of the node are deleted, as for a node that goes down.
- **Node event:** see section 8.

If a mark is already open on the node (`Node.Resync != nil`), the leader does not commit again. It answers
"resync required" from the open mark after `s.raft.VerifyLeader()`, so a deposed leader cannot answer from an
old state. A new mark is committed only when the client reports something that the open mark does not cover
(it adopted the lineage and still reports a higher index, for example).

### 4.5 The reply

`NodeUpdateResponse` (`structs.go:1683`) gets:

```go
type NodeResyncReply struct {
	NodeID      string      // the node the decision is for
	Reported    StateOrigin // echo of the request, so the reply binds to it
	Lineage     string      // the lineage to adopt
	MarkIndex   uint64      // the index of the committed resync mark
}
// NodeUpdateResponse.Resync *NodeResyncReply  (nil: no resync)
// NodeUpdateResponse.Lineage string           (set only by a settled leader that found no mismatch)
```

- **No resync:** the reply carries the cluster's lineage only when the leader was settled (4.3 points 1-3).
  The client adopts it when it has none, and only then. If it has a different one and the reply has no
  `Resync`, it does not adopt it and logs a warning. This cannot happen with a correct leader.
- **Resync:** `Resync` is set only after the mark is committed in this term, or confirmed by `VerifyLeader`
  (4.4). The Register or UpdateStatus call otherwise succeeds (the heartbeat TTL is reset), so the node is
  not marked down while it cleans up.

### 4.6 What the client does, step by step

A new client setting `client.auto_resync` gates it (decisions 2 and 7). Its default is `true` when the
client's RPC uses TLS (`tls.rpc = true`) and `false` without TLS, where a server answer is not authenticated
and a forged "resync required" could stop the client's work. An explicit `true` without TLS is honoured with
a Warn at start-up. With `false`, the client
reports `AutoResync=false`. The leader then commits only a node event ("this client must be resynced by
hand"), once per mark, and marks nothing lost. The client logs the manual procedure at Error level and keeps
today's behaviour.

With `true`, on a reply with `Resync`:

1. **Check the reply.** `NodeID` is its own, and `Reported` equals what it sent in that request. Otherwise it
   ignores the reply and logs it.
2. **Confirm.** A consistent read (`AllowStale=false`, so it is answered by the leader) of its own node with
   its secret. `Node.Resync` must be open and its `RequestedIndex` must equal the reply's. If not, it does not
   start, and asks again at the next heartbeat.
3. **Persist the intent.** It writes `ResyncPending{Lineage, MarkIndex, StartedAt}` into the state DB. From
   here a crash resumes at step 4 on the next start (5.2).
4. **Stop following the servers.** It stops the allocation watcher (a per-resync stop channel; the blocking
   call in flight is discarded when it returns) and drops the pending allocation updates
   (`c.pendingUpdates`, `client.go:2239`, `allocSync` at `:2249`). From this point no runner sends updates:
   the server already marked them lost, and a late "complete" must not overwrite "lost" (a completed batch
   allocation would not be replaced). As a second guard, `Node.UpdateAlloc` (`node_endpoint.go:1402`) always
   drops updates for allocations a mark made lost, also after the mark is closed: the client pulls them again
   after the resync and builds runners that do not run them but report "complete", and no client ran them
   after the mark, so no update of one is true.
   Heartbeats go on.
5. **Stop the work in order.** It destroys the runners (`allocRunner.Destroy`,
   `norca/client/allocrunner/alloc_runner.go:1146`) and waits for each `DestroyCh`. The ordinary hooks do the
   cleanup the manual procedure did by hand:
   - tasks are killed with their `kill_timeout`;
   - the alloc dir mounts (shared alloc bind mount, secrets tmpfs) are unmounted and the dirs removed;
   - CNI networks are torn down;
   - CSI volumes are unpublished and unstaged on the node, and the claim release goes to the new cluster;
   - Consul and Vault tokens and workload identities are dropped, and services are deregistered.

   First the allocations that do not provide a CSI plugin, then the plugin allocations, so the node plugins
   are still up for the unpublish. **A runner that does not finish** within its kill timeouts plus 30 s
   (decision 12) blocks the procedure: the client logs it at Error, sends a node event ("resync blocked:
   allocation A, task T does not stop"), keeps its state and alloc dir, and retries the destroy every 30 s.
   The node stays `initializing`, so nothing new is placed on it while a stray process may still hold ports,
   mounts or devices. The procedure goes on from this step once the runner stops (or the operator kills the
   process or restarts the host: `ResyncPending` resumes it at start, 5.2). The server already counts the
   allocation lost, so its replacement runs elsewhere meanwhile.
6. **Remove the allocation state.** All allocation buckets (allocations, task runner state, acknowledged
   states, volumes, network and deployment status), the check results, and the dynamic plugin registry
   entries of plugins that ran as allocations. Then the alloc dir is emptied.
7. **Reset in memory:** the runner map, the invalid-allocation map, the GC queue and `MinQueryIndex = 0`. The
   watcher's first query is consistent again, as at a fresh start (`client.go:2349-2352`).
8. **Adopt and register.** It stores `Lineage` and sends `Node.Register` with
   `StateOrigin{Lineage: new, Index: 0}`. The leader sees no mismatch, clears `Node.Resync` in the
   registration entry and records the "resync complete" event. The next heartbeat moves the node from
   `initializing` to `ready`; its allocations are now terminal, so `node_endpoint.go:645-656` does not hold
   it.
9. **Clear the intent** (`ResyncPending`) and start the watcher. Placements, also the replacements of its own
   lost allocations, come in as for a new node.

### 4.7 What the client keeps and removes

| Kept | Removed |
| :--- | :--- |
| `client-id`, `secret-id` (node identity in the restored state) | allocations and their runner, task, volume, network, deployment and acknowledged state |
| dynamic node metadata (`GetNodeMeta`/`PutNodeMeta`): no save and reapply needed | the alloc dir contents |
| driver plugin state (`PutDriverPluginState`: external plugins stay reattached) | check results |
| device plugin state (`PutDevicePluginState`) and the fingerprints | dynamic plugin registry entries of plugins that ran as allocations |
| node registration flag, static configuration, host volumes | the watcher's `MinQueryIndex`, the pending allocation updates |
| | the stored lineage (replaced by the new one) |

## 5. Failure modes

1. **Leader change in the middle.**
   - The mark was committed but the reply was lost: the next heartbeat reaches the new leader, which sees the
     open mark and answers it (after `VerifyLeader`).
   - The mark was not committed: there is no state change and no reply; the new leader decides afresh once it
     is settled.
   - The client is already cleaning up: it keeps going; repeated replies with the same mark are no-ops.
2. **Client crash in the middle.** At start, before running restored runners, the client reads
   `ResyncPending`. It suspends its allocation updates and does not start the allocation watcher. It restores
   and runs the runners (to reattach to tasks still running; a restored runner that never ran cannot be
   destroyed), then runs the whole procedure again from step 4, which destroys them. Its first registration
   still reports the old origin, so the leader answers from the open mark, which matches
   `ResyncPending.MarkIndex`; the client ignores that reply because the resumed procedure owns the mark.
3. **A node that never belonged to the old cluster.**
   - A fresh client: empty lineage and index 0, so no resync.
   - A client moved from an unrelated cluster: a different lineage. Its node is not in the state, so
     `Node.UpdateStatus` fails with "node not found" and it registers (`client.go:1800`). `Node.Register`
     runs the same check and commits a mark with no allocations, and the client cleans up what the new
     cluster does not know. Today such a client blocks or loses its work in an uncontrolled way.
4. **A server that is behind.** It forwards Register and UpdateStatus and decides nothing. A leader that is
   elected has the newest log (Raft's election rule) and decides only after its barrier. A restarted follower
   serving an older snapshot (C1, scenario 1) is never asked.
5. **A client of the same cluster after a normal full restore or snapshot restore.**
   - Until the reconcile, the mark is pending: no decision.
   - The reconcile writes at an index above everything the cluster had applied before, so above every
     client's index, and keeps the lineage (same cluster ID).
   - Both rules stay false: no resync. This is tested explicitly (section 13).
6. **The backup is older than an earlier restore-bootstrap of the same cluster.** Same cluster ID, so the
   lineage of before is kept (4.1), and the clients of the current history are reconciled normally.
7. **A restore of the same history whose mark was lost** (the new leader never applied it; see the warning at
   `restore_reconcile.go:81`). There is no reconcile, and clients report indexes above the applied index:
   resync, reason "index". Today these clients are blind, so this is convergence, not a regression. The same
   holds after an outage recovery that lost committed entries.
8. **The reconcile failed** (the mark stays pending). No decisions are made, and the clients stay blocked as
   today. The leader logs the failure and the gauge in section 9 shows it.
9. **Index comparison.** The rule is strictly greater than: a client at exactly the applied index is in
   step. The client index includes runner indexes, which the client never raises by itself.
10. **The cluster's index passes the client's** before the client reports (a client that was away for a
    long time). The lineage rule still fires. This is why the index alone is not enough.

## 6. Clock and index sources

- **Lineage:** the cluster metadata only (4.1), written by the leader's cluster ID creation or by the
  restore reconcile entry. The cluster ID alone is not used, because a restore-bootstrap keeps it.
- **Index:** the leader's `raft.AppliedIndex()` against the client's computed maximum. No timestamps are
  compared, on the server or on the client.

## 7. Why this does not repeat C1

The reverted attempt (re-review C1) had three faults, and each is closed here:

| C1 | Here |
| :--- | :--- |
| Any server, including a stale follower, answered a generation mismatch with `MinQueryIndex = 0` from its own state | Only a settled leader decides, with no pending restore, from Register/UpdateStatus, which followers forward. `GetClientAllocs` is unchanged |
| The client skipped the stale-index guard and applied that state, destroying running allocations | The client applies no server allocation state as part of the decision. It stops its own work only after a committed, confirmed mark that also marks the same allocations lost on the server. The guard is unchanged; the clean client starts at index 0 with a consistent first read |
| Alternating servers caused a resync loop | The lineage changes only through a committed restore reconcile, so all servers agree. The decision is a node mark; a client that adopted the lineage and reports index 0 matches both rules and is never asked again |

The I1-new problem (updates to existing allocations ignored) cannot arise either: after the resync the client
has no runner with an old index.

## 8. Events

Every change is an event-stream event (project rule):

- **The mark** (`NodeResyncRequestType`):
  - Topic `Node`, type `NodeResyncRequired`, with the node and a node event (subsystem `Cluster`):
    "the client's state is of another history (reason, reported lineage and index; cluster lineage and
    applied index); it resyncs: N allocations marked lost";
  - `AllocationUpdated` for each lost allocation;
  - `EvaluationUpdated` for the node evaluations;
  - `ServiceDeregistration` for the deleted registrations.
- **Completion** (the registration that clears the mark): topic `Node`, type `NodeResyncCompleted`, with a
  node event. The usual `NodeRegistration` event and, at the next heartbeat, the status event follow.
- **`auto_resync = false`:** only the node event "must be resynced by hand", type `NodeResyncRequired` with
  `AutoResync=false`.

The event generation of the state store (`norca/norca/state/events.go`) gets the new message type; the tests
check the events with a subscription.

## 9. Observability

- **Leader:**
  - logs at Info "client must resync" with node, reason, reported lineage and index, cluster lineage and
    applied index;
  - logs at Debug the skipped decisions (not settled, restore pending);
  - counter of resync marks by reason;
  - gauge of nodes with an open mark;
  - gauge "a restore mark is pending", for 5.8. Names follow the OTel naming of `opentelemetry-plan.md`.
- **Client:**
  - logs at Warn when it starts, with the mark, the reason and the number of allocations;
  - logs at Info for each step;
  - logs at Info when done, with the duration;
  - a counter of resyncs and a histogram of their duration;
  - with `auto_resync = false`, an Error line with the manual procedure.

## 10. The operator's view

- **`norca node status <id>`:** the node shows as `initializing` while it resyncs, and the two node events
  tell the story. `-verbose` shows the open mark (`Resync`: reason, requested at, lineage). The API returns
  `Node.Resync`.
- **`norca alloc status`:** the lost allocations show the new client description.
- **`norca operator backup restore-bootstrap`:** the help text drops the manual procedure. Instead it says
  that surviving clients resync by themselves once they reach the new servers and trust their CA (or follow
  the manual procedure with `auto_resync = false`), and that `norca node status` shows the progress. The
  command's closing output says the same in one line.
- **Docs:** norca-doc `operations/backup-restore.md` and the CHANGELOG are changed the same way. The client
  configuration page gets `auto_resync`.
- **UI:** the node page shows the open mark as a badge and the events in its event list. Per the
  ui-design-review rule, `design/ui-design-review.md` gets the new node field.

## 11. Compatibility

There are no released versions, so there is no upgrade path, feature gate or old-client handling. A
cluster metadata without a lineage is filled once (4.1).

## 12. Code changes (overview)

- **structs:** `ClusterMetadata.Lineage`, `StateOrigin`, `NodeResyncRequest` and its message type 120,
  `NodeResyncReply`, `NodeUpdateResponse.Resync` and `.Lineage`, `Node.Resync`,
  `RestoreReconcileRequest.Lineage`, the alloc description constant, event types; codec regeneration.
- **norca:**
  - the decision in `Node.Register` and `Node.UpdateStatus`;
  - the FSM apply and state store write of the mark, and the clearing in the register apply;
  - the `UpdateAlloc` guard;
  - the lineage in `generateClusterID`, `establishLeadership`, the mark (`pendingRestore`) and
    `buildRestoreReconcile`;
  - events and metrics.
- **client:**
  - `StateOrigin` in register and heartbeat;
  - lineage in the state DB, `ResyncPending`;
  - the resync procedure (a new file `client/resync.go`), the startup resume in `restoreState`;
  - the config `auto_resync`.
- **command, api, ui, docs:** as in section 10.

## 13. Test plan

**Unit, server (`norca/norca`):**

- the decision table:
  - lineage equal, different or empty;
  - index below, equal or above the applied index;
  - not settled, mark pending or restore in progress, so no decision;
  - a non-node caller's origin is ignored;
  - `auto_resync` false.
- a follower forwards and never decides: a 3-server test with the client heartbeat through a follower whose
  FSM is held back.
- the FSM apply of the mark: node `initializing`, `Node.Resync` set, the allocations lost with the
  description, evaluations, service registrations deleted. The events are checked with an event-stream
  subscription.
- an open mark: no second commit; the answer only after `VerifyLeader`.
- the registration that clears the mark, and the completion event.
- the `UpdateAlloc` guard drops a late "complete" for an allocation the mark made lost.
- the lineage rule of the reconcile: same cluster ID keeps the lineage of before; a different or missing one
  gives a new UUID; two FSMs that apply the same entry agree.
- C1 regressions: a restarted follower with an older snapshot plus a client that heartbeats through it gives
  no resync; alternating servers give no second mark.

**Unit, client (`norca/client`):**

- the procedure with the mock driver:
  - the runners are destroyed, plugin allocations last;
  - no allocation update is sent after step 4;
  - the state DB is empty of allocations and keeps the node meta, driver and device state;
  - the identity files are unchanged;
  - `MinQueryIndex` is 0.
- reply checks: a wrong node ID or a wrong echo is ignored; a failed confirmation read does not start.
- a crash after step 3 and after step 6 (a new client over the same state dir) resumes and finishes.
- lineage adoption only from a settled reply; a different lineage without `Resync` is not adopted.
- `TestClient_RestoreBootstrapClientStateReset` becomes the automatic version. A client left running across a
  restore-bootstrap is resynced, a job stop in the new cluster then reaches its replacement, and the node ID
  and dynamic metadata are unchanged.

**Multi-server (in-process):**

- **Cluster A** with three servers and a client running a service job, a batch job and a job with a CSI
  volume (mock plugin). Snapshot A, then more changes.
- **Cluster B** with one server, restored from the snapshot; point the client at it:
  - the resync happens once;
  - the allocations are replaced;
  - new work and later updates reach the client.
- a leader kill between the mark and the client's registration;
- **must not trigger:** a full restore inside cluster A with the same client;
- the lost-mark case (5.7) gives reason "index".

**Lab, case `gate`, step `bootstrap`:**

- Today the step resets all three VMs, which are servers and clients. Add a client-only VM to the case (open
  question 8), `nt-r2-dc1`. It is kept apart: its own datacenter and the node pool `survivor`, so the
  case's other jobs and the GitOps operator never land on it (decided by the maintainer on 2026-12-10). It
  runs two jobs of its own: the service `gate-survivor` (lb-echo, two allocations) and a batch job that is
  still running at the backup, so the lab shows a lost batch allocation replaced too.
- In `bootstrap`, reset only the three server VMs. Keep the client VM running across the restore-bootstrap,
  and point it at the new server with `norca node config -update-servers`.
- labctl `verifyGateBootstrap` then checks:
  - the node keeps its ID;
  - a `NodeResyncRequired` and a `NodeResyncCompleted` event arrive (`norca operator api /v1/event/stream`
    with topic `Node`);
  - its old allocations are lost and replaced, and every running allocation answers (lb-echo); the old
    batch allocation is lost with desired status `stop`, and a new one runs on the node;
  - its dynamic metadata (set before the loss with `norca node meta apply`) is still there;
  - a job stop and a job update in the new cluster reach the allocations on it;
  - its alloc dir holds no mounts of the old allocations (`findmnt`).
- `observed:` lines record how long the resync took.

## 14. Decisions

Decided by the maintainer on 2026-12-05 ("javaslatok elfogadva", with 7 and 12 changed as below).

1. **Lost and replaced.** The allocations of the node are marked lost and the scheduler replaces them; they
   are not started again under the same IDs. The server's view then matches what the client did,
   deployments and summaries stay right, and system jobs come back through the node evaluation.
2. **`client.auto_resync` exists.** With `false`, nothing is marked lost and a node event asks for the
   manual procedure, for operators who want to inspect a surviving host first. Its default is decision 7.
3. **A lineage mismatch always resyncs,** also when the client's index is not above the cluster's: its local
   state belongs to another history, and one uniform rule is easier to reason about.
4. **The index rule alone resyncs** (a lost restore mark, 5.7). The node event names the reason.
5. **Repeated resyncs:** the client refuses a second resync into the lineage it already adopted within 10
   minutes, and logs it at Error. Another lineage is always accepted.
6. **The confirmation read stays,** through the normal RPC path (answered by the leader); no second server
   is required. It protects against a single faulty answer.
7. **TLS:** `auto_resync` defaults to `true` only when the client's RPC uses TLS. Without TLS it defaults to
   `false` (the node event asks for the manual procedure); an explicit `true` without TLS works, with a Warn
   at start-up that server answers are not authenticated.
8. **Lab:** a client-only VM is added to the case `gate`; it stays running across the restore-bootstrap.
9. **Naming:** `Lineage` in code, "cluster history" in user-facing text.
10. **The lab's CA:** the `gate-bootstrap` render reuses the case's CA and agent certificates. The docs state
    that a surviving client must reach and trust the new servers, which is outside this feature.
11. **No `norca node resync <id>` now.** The mark could carry reason `operator` later, behind node write.
12. **A runner that does not stop holds the node in `initializing`** (4.6 step 5): Error log, node event,
    retry every 30 s, state and alloc dir kept until it stops or the operator kills it or restarts the host.
    Removing its state while the process runs would leave a stray process holding ports, mounts or devices
    on a node that receives new work.

## 15. Operation and failure modes (the operator's side)

This is the text the user docs (`operations/backup-restore.md`, the client configuration page, the
`restore-bootstrap` help) are written from when the feature is built.

### 15.1 How it works

1. **The servers are lost; the clients keep running.** Their tasks go on, but nothing reaches them.
2. **The operator runs `norca operator backup restore-bootstrap`** on new servers and makes the surviving
   clients reach them (addresses, and a CA the clients trust). Nothing is done on the client hosts.
3. **Each surviving client reports its cluster history** at its next heartbeat. The leader sees another
   history, marks the node `initializing` and its allocations lost, and creates the evaluations: the
   replacements are placed on other nodes at once.
4. **The client cleans up by itself:** it stops its allocations in order (tasks, mounts, networks, CSI
   volumes, plugin allocations last), removes their state and alloc dirs, keeps its node ID, secret, dynamic
   node metadata and plugin state, and registers again.
5. **The node becomes `ready`** and receives work again, as a new node would. `norca node status <id>` shows
   the two events (`NodeResyncRequired`, `NodeResyncCompleted`) with the reason and the number of
   allocations; the event stream carries them too.

What the operator sees as a cost: every task on a surviving client is restarted (as a replacement), data in
`ephemeral_disk` is lost, and for the time of the resync the node takes no work.

### 15.2 What can go wrong, how it shows, what to do

| Situation | How it shows | What happens / what to do |
| :--- | :--- | :--- |
| The client cannot reach or does not trust the new servers | The node stays `down` in the new cluster; client log: RPC or TLS errors | Outside this feature: fix the addresses or the CA. The resync starts at the first heartbeat that gets through |
| `auto_resync` is `false` (also the default without TLS) | Node event "must be resynced by hand"; client Error log with the procedure | Run the manual procedure (section 2.2), or set `auto_resync = true` and restart the agent |
| A task does not stop | Node stays `initializing`; node event "resync blocked: allocation A, task T does not stop"; client Error log every 30 s | Kill the process or restart the host; the resync goes on by itself (also after a host restart). The replacement already runs elsewhere |
| The client crashes or the host reboots during the resync | Node `initializing` with an open mark | Nothing: at start the client finds `ResyncPending` and finishes |
| The leader changes during the resync | Nothing visible beyond a delay | The new leader answers from the open mark; the client finishes |
| The restore reconcile of the new cluster failed (restore mark pending) | No resync starts; gauge "restore mark pending"; leader log | The leader retries at each leadership; until then clients stay as today (blind). Check the leader log of the restore |
| A client was moved here from an unrelated cluster | Resync with reason "lineage" and no allocations lost on this side | Intended: its old work is stopped, it joins clean |
| A restore of the same cluster whose mark was lost (rare, 5.7) | Resync with reason "index" on every client that saw newer indexes | Intended: those clients converge instead of staying blind; their work is replaced |
| A second resync into the same history within 10 minutes | Client Error log "refusing a repeated resync" | Points at a server-side fault (for example a cluster history that changes); check the leader log and the events before restarting the client |
| A normal full or snapshot restore of the same cluster | No resync | Intended: the restore reconcile already brings those clients up to date |

### 15.3 What it does not do

- It does not keep tasks running across the resync, and it does not move data.
- It does not make the client trust the new servers.
- It does not resync a healthy node on request (decision 11).
