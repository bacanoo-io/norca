<!--
SPDX-FileCopyrightText: 2026 Norca contributors
SPDX-License-Identifier: MPL-2.0
-->

# Raft Consensus, Serf Gossip, and Cross-Region Communication Architecture

## 1. Executive Summary & Fundamental Principles

This document describes how Norca scales consensus, state replication, and communication across multi-datacenter and multi-region topologies. It details the architectural boundaries and exact mechanisms implemented in the codebase.

The foundational design principle is:
> **Raft consensus is strictly intra-region. Raft logs, heartbeats, and leader elections never cross regional boundaries.**

Instead of stretching a single Raft quorum across high-latency, unreliable wide-area networks (WANs), the architecture decouples consistency and scaling across three hierarchical tiers:

1. **Intra-Region / Intra-Datacenter (LAN)**: Maximum throughput, sub-millisecond latency. Raft peers replicate the state machine (`MemDB`) via Badger-backed log entries.
2. **Intra-Region / Cross-Datacenter (Metro / Low-Latency WAN)**: Servers within the *same* Region can be distributed across multiple Datacenters (Availability Zones) to form a fault-tolerant Raft quorum (e.g., across 3 AZs with $<10\text{ ms}$ round-trip time).
3. **Inter-Region (Global WAN)**: Regions are fully autonomous consensus islands. Each region maintains its own independent Raft cluster and state store. Cross-region coordination is provided by a unified **Serf Gossip mesh** (discovery and failure detection) and **Cross-Region RPC Forwarding** over connection-pooled TCP/mTLS.

```
+---------------------------------------------------------------------------------------+
|                                    SERF GOSSIP MESH                                   |
|             (Port 4648 UDP/TCP, Memberlist WAN timing, Server Discovery)              |
+-------------------------------------------+-------------------------------------------+
                                            |
                   +------------------------+------------------------+
                   |                                                 |
+------------------v------------------+           +------------------v------------------+
|          REGION: europe-west        |           |           REGION: us-east           |
|                                     |           |                                     |
|  +-------------------------------+  |           |  +-------------------------------+  |
|  |       RAFT CLUSTER (Raft v3)  |  |           |  |       RAFT CLUSTER (Raft v3)  |  |
|  |     Port 4647 (RpcRaft 0x02)  |  |           |  |     Port 4647 (RpcRaft 0x02)  |  |
|  |  mTLS: server.europe-west.norca |  |           |  |    mTLS: server.us-east.norca   |  |
|  +---------------+---------------+  |           |  +---------------+---------------+  |
|                  |                  |           |                  |                  |
|       +----------+----------+       |           |       +----------+----------+       |
|       |                     |       |           |       |                     |       |
|  +----v----+           +----v----+  |   Cross-  |  +----v----+           +----v----+  |
|  | Server  |           | Server  |  |   Region  |  | Server  |           | Server  |  |
|  |  DC: a  |           |  DC: b  |  |    RPC    |  |  DC: 1  |           |  DC: 2  |  |
|  +----+----+           +----+----+  |<--------->|  +----+----+           +----+----+  |
|       |                     |       | (Port 4647|       |                     |       |
|  +----v----+           +----v----+  |  RpcNomad)|  +----v----+           +----v----+  |
|  | Client  |           | Client  |  |           |  | Client  |           | Client  |  |
|  | Nodes   |           | Nodes   |  |           |  | Nodes   |           | Nodes   |  |
|  +---------+           +---------+  |           |  +---------+           +---------+  |
+-------------------------------------+           +-------------------------------------+
```

---

## 2. Network Protocols and Port Multiplexing

Norca uses two primary network ports on servers for control plane operations:
- **Port 4647 (TCP)**: The unified RPC listener.
- **Port 4648 (TCP & UDP)**: The Serf gossip listener.

A server with the embedded bus enabled listens on further ports for the NATS bus (client port 4649, cluster routes 4650, leaf nodes 4652; `norca/norca/bus/config.go:16-25`). The bus carries no Raft traffic and no RPC forwarding.

### 2.1 The Unified Port 4647 Multiplexer

To avoid opening multiple ports for Raft, client RPCs, server RPCs, and streaming, Norca uses a single TCP listener on port 4647. The first byte transmitted after establishing the connection dictates how the stream is routed (`handleConn`, `norca/norca/rpc.go:264`; the switch on the byte is at `rpc.go:298`).

| Byte Identifier | Constant (`norca/helper/pool/conn.go`) | Purpose | Handled By |
| :--- | :--- | :--- | :--- |
| `0x01` | `RpcNomad` | Standard request/response RPC (API, CLI, Server-to-Server, Client-to-Server) | `r.handleNomadConn` |
| `0x02` | `RpcRaft` | Raw Raft consensus protocol stream | `r.srv.raftLayer.Handoff` |
| `0x03` | `RpcMultiplex` | Yamux stream multiplexer (v1) | `r.handleMultiplex` |
| `0x04` | `RpcTLS` | TLS handshake initiation | In-place TLS upgrade -> recurse `handleConn` |
| `0x05` | `RpcStreaming` | High-throughput streaming (logs, events, file streaming) | Streaming RPC handler |
| `0x06` | `RpcMultiplexV2` | Yamux multiplexer allowing per-channel mode switching | Yamux channel router |

```
Client / Server Connection to :4647
                  |
                  v
         Peek / Read First Byte
                  |
       +----------+----------+----------+
       |                     |          |
   Byte == 0x04          Byte == 0x02  Byte == 0x01
   (RpcTLS)              (RpcRaft)     (RpcNomad)
       |                     |          |
       v                     |          v
 Perform TLS Handshake       |     net/rpc Dispatcher
       |                     |     (API, Queries, Writes)
       v                     v
 Re-read Byte  ------> validateRaftTLS()
                             |
                   +---------+---------+
                   |                   |
               SAN matches?        SAN mismatch / remote region?
                   |                   |
                   v                   v
           Handoff to Raft        TCP Connection Closed
             StreamLayer          (Unauthorized Error)
```

### 2.2 Cryptographic Isolation of Raft: `validateRaftTLS`

A critical security safeguard guarantees that Raft never accepts connections across regions. When TLS is enabled, any connection demanding Raft handoff (`RpcRaft`, `0x02`) is inspected by `validateRaftTLS` (`norca/norca/rpc.go:976`, called at `rpc.go:312`):

```go
func (r *rpcHandler) validateRaftTLS(rpcCtx *RPCContext) error {
    tlsConf := r.srv.getTLSConfig()
    if !tlsConf.EnableRPC || !tlsConf.VerifyServerHostname || tlsConf.RPCUpgradeMode {
        return nil
    }

    // Check that `server.<region>.norca` is present in cert SAN
    expected := "server." + r.srv.Region() + ".norca"
    err := rpcCtx.ValidateCertificateForName(expected)
    if err != nil {
        // (the error also names the DNS names of the presented certificate)
        return fmt.Errorf("unauthorized raft connection from %s: %v", rpcCtx.Conn.RemoteAddr(), err)
    }
    return nil
}
```

When TLS is not enforced (`enable_rpc` off, `verify_server_hostname` off, or the RPC upgrade mode), the check passes and the region isolation of Raft rests on the network and on Serf membership only.

If a server in region `us-east` attempts to initiate a Raft transport connection to a server in `europe-west`, the certificate's SAN (`server.us-east.norca`) fails validation against `server.europe-west.norca`. The connection is immediately closed.

---

## 3. Intra-Region Raft Consensus & Datacenter Topology

### 3.1 Raft Engine Specifications

Within a single region, Norca runs HashiCorp Raft Protocol Version 3 (`setupRaft`, `norca/norca/server.go:1559`; the default is set at `norca/norca/config.go:781`, and any other version is rejected at `server.go:1600`):
- **Log and Stable Storage**: Badger by default, in `<data_dir>/raft/badger/` (`norca/norca/raft_store.go:25`, `openRaftStore`; the store is `norca/helper/raftbadger`: log entries under `l/<index>`, stable values under `s/<key>`, MessagePack encoded, synchronous writes). The setting `server { raft_store = "boltdb" }` selects the older BoltDB store at `<data_dir>/raft/raft.db` instead. There is no migration between the two: a server whose raft directory holds only the other store refuses to start with an error (`raft_store.go:82` and `:106`) and must either be set to that store or have its raft directory removed and rejoin the cluster. The store is wrapped by an in-memory `LogCache` (`raftLogCacheSize = 512`, `server.go:87`, used at `server.go:1633`). In dev mode the log is in memory only.
- **Snapshot Storage**: Disk-based snapshot store at `<data_dir>/raft/snapshots/` (`raft.NewFileSnapshotStore`, `server.go:1641`; `snapshotsRetained = 2`, `server.go:77`).
- **Server Identity**: Protocol v3 uses permanent GUID-based `ServerID` (matching `s.config.NodeID`, `server.go:1603`), preventing cluster corruption when server IP addresses change.
- **State Machine (FSM)**: Applies committed log entries directly to the in-memory `MemDB` state store (`norca/norca/fsm.go`), dispatching events to the evaluation broker and periodic scheduler.

### 3.2 Spanning Datacenters within a Region

In Norca's topology, **1 Datacenter = 1 Availability Zone (AZ)**.
Raft servers may—and should—be distributed across datacenters in the same region:

- **Quorum Sizing**: A cluster of $N$ voting servers requires a majority quorum of $\lfloor N/2 \rfloor + 1$ voters to commit any write.
  - **3 Servers (across 3 Datacenters)**: Quorum is 2. The cluster can tolerate the complete failure of 1 datacenter without interruption.
  - **5 Servers (across 3 or 5 Datacenters)**: Quorum is 3. The cluster can tolerate the loss of 2 datacenters.
- **Latency Requirement**: Because Raft requires confirmation from a majority before an entry is committed, write latency is dictated by the round-trip time (RTT) between datacenters. Inter-datacenter RTT within the same region should ideally be $< 10\text{ ms}$. If RTT exceeds Raft election timeouts (`HeartbeatTimeout`, $1000\text{ ms}$ by default, scaled by the agent setting `raft_multiplier` of 1 to 10), spurious leader elections occur.

### 3.3 Serf-Driven Raft Peer Reconciliation

Servers automatically manage the Raft configuration using Serf events. The leader reconciles Serf membership with the Raft configuration (`reconcile`, `norca/norca/leader.go:1661`, every `ReconcileInterval` = 60 s by default, `config.go:682`, and on each membership event). The per-member step is (`norca/norca/leader.go:1673`):

```go
func (s *Server) reconcileMember(member serf.Member) error {
    valid, parts := isNomadServer(member)
    // Strictly filter out members that do NOT belong to this region!
    if !valid || parts.Region != s.config.Region {
        return nil
    }

    var err error
    switch member.Status {
    case serf.StatusAlive:
        err = s.addRaftPeer(member, parts)
    case serf.StatusLeft, StatusReap:
        err = s.removeRaftPeer(member, parts)
    }
    // (logs and returns err)
}
```

`isNomadServer` (`norca/norca/util.go:89`) accepts a member only if its `role` tag is `"nomad"` (the tag value is an internal marker for "server", not a product reference).

Notice:
1. `parts.Region != s.config.Region`: Any Serf member from a different region is ignored by Raft reconciliation.
2. `parts.Datacenter`: The datacenter tag is **not** used to exclude members. Servers from `dc-a`, `dc-b`, and `dc-c` within `s.config.Region` are happily added to the same regional Raft voter set.

---

## 4. Serf Gossip Mesh (Inter-Region and Inter-Datacenter)

### 4.1 Single Gossip Pool Architecture

Norca uses a **single Serf gossip mesh** connecting all servers across all regions and datacenters (not separate LAN and WAN pools).

The Serf configuration is tuned for WAN conditions (`norca/norca/config.go:769-775`):
```go
// Increase our reap interval to 3 days instead of 24h.
c.SerfConfig.ReconnectTimeout = 3 * 24 * time.Hour

// Serf should use the WAN timing, since we are using it
// to communicate between DC's
c.SerfConfig.MemberlistConfig = memberlist.DefaultWANConfig()
c.SerfConfig.MemberlistConfig.BindPort = DefaultSerfPort // 4648
```

### 4.2 Member Metadata Tags

Every server registers tags in Serf (`setupSerf`, `norca/norca/server.go:1725`):
- `role`: `"nomad"` (marks a member as a server)
- `region`: e.g. `"europe-west"`, `"us-east"`
- `dc`: e.g. `"eu-west-1a"`, `"us-east-1a"`
- `build`, `revision`, `vsn`: build version, source revision and an API major version kept for compatibility
- `rpc_addr`: IP for RPC communication
- `port`: Server RPC port (4647)
- `id`: Unique node ID (UUID)
- `raft_vsn`: Raft protocol version (`"3"`)
- `norca_vsn`: Product version (the `version.NorcaVersion` of the build, `norca/version/version.go:37`)
- `bootstrap`: `"1"` if single-server bootstrap
- `expect`: Bootstrap expectation count (e.g., `"3"`)
- `raft_role`: `voter` (default), `standby` or `observer` (`norca/norca/server_role.go:32`); it replaces the old `nonvoter` tag, which no longer exists. Autopilot sets the Raft suffrage from it.
- `bus`, `bus_cluster`: the bus client and cluster ports, only when the bus is enabled (`norca/norca/bus_server.go:32`)
- `ap_zone`, `ap_version`: the autopilot redundancy zone and upgrade version, only when configured (`norca/norca/autopilot.go:20-24`)

### 4.3 Routing Tables: `s.peers` vs `s.localPeers`

When Serf receives a join event (`nodeJoin` in `norca/norca/serf.go:61`), the server segments peers:
- `s.peers[region] []*serverParts`: Contains all known servers grouped by region. Used for cross-region RPC routing.
- `s.localPeers[raft.ServerAddress] *serverParts`: Strictly contains servers where `parts.Region == s.config.Region`. Used for local Raft operations and leader lookups.

---

## 5. Cross-Region Communication (What Replaces Raft)

Because Raft does not operate across regions, all inter-region interactions rely on **Cross-Region RPC Forwarding** (`forwardRegion`). The cross-region data flows over RPC are: the replication of ACL, namespace, node pool and quota data from the authoritative region, which a non-authoritative leader pulls through the same forwarder (`norca/norca/leader.go:528-540`); the federation of the workload mTLS roots (`norca/norca/mtls_ca.go`, `federate`); and the job checks of a namespace or node pool delete, which ask every region for jobs (`namespace_endpoint.go`, `node_pool_endpoint.go`). The replication is planned for removal and the delete checks become local ([final-regional-deployment.md](final-regional-deployment.md) sections 5.4 and 8); the mTLS roots stay.

```
Client / User Request
   (e.g., norca job run -region=us-east my-job.norca.hcl)
         |
         v
[ Region: europe-west Server (Follower or Leader) ]
         |
         | 1. RequestRegion() == "us-east" != s.config.Region
         | 2. r.findRegionServer("us-east") -> selects random server in us-east
         v
[ Cross-Region RPC: forwardRegion() ]
   (TCP/mTLS to us-east Server Port 4647, pool.RpcNomad 0x01)
         |
         v
[ Region: us-east Remote Server ]
         |
         | 3. Remote server receives RPC.
         |    If it is a Follower and RPC is a write:
         |    r.forwardLeader() forwards to local Raft leader.
         v
[ Region: us-east Raft Leader ]
         |
         | 4. Leader applies write to us-east Raft log
         v
[ us-east Raft Quorum Replicates & Commits Entry ]
         |
         v
[ Response propagates back across regions to client ]
```

### 5.1 The `forward()` Dispatcher

Every RPC invocation passes through `r.forward()` (`norca/norca/rpc.go:596`):

```go
func (r *rpcHandler) forward(method string, info structs.RPCInfo, args interface{}, reply interface{}) (bool, error) {
    region := info.RequestRegion()
    if region == "" {
        return true, fmt.Errorf("missing region for target RPC")
    }

    // 1. Cross-Region Forwarding:
    if region != r.srv.config.Region {
        info.SetForwarded()
        err := r.forwardRegion(region, method, args, reply)
        return true, err
    }

    // 2. Local Stale Read: Answer immediately without contacting leader
    if info.IsRead() && info.AllowStaleRead() {
        return false, nil
    }

    // 3. Local Leader Forwarding: If not leader, forward to regional leader
    remoteServer, err := r.getLeaderForRPC()
    if err != nil {
        return true, err
    }
    if remoteServer == nil {
        // We are the leader. A read that asks for a consistent read first
        // confirms the leadership with a quorum (verifyLeaderForRead).
        return false, nil
    }

    info.SetForwarded()
    return true, r.forwardLeader(remoteServer, method, args, reply)
}
```

`getLeaderForRPC` (`rpc.go:663`) holds a request while no leader is known, for up to `RPCHoldTimeout` (5 s by default, `config.go:720`), and then fails with `ErrNoLeader`.

### 5.2 Server Connection Pooling (`ConnPool`)

Cross-region RPC connections are pooled and multiplexed via `norca/helper/pool/pool.go` (`NewPool`, `pool.go:216`; the server keeps at most one connection per address, for an idle time of `serverRPCCache` = 2 minutes and 64 idle streams, `norca/norca/server.go:80-83`, `:493`):
- **Yamux Multiplexing**: Multiple concurrent RPC calls between two regions share a single underlying TCP/mTLS connection (the dial timeout is 10 s, `pool.go:377`).
- **Msgpack Encoding**: Structured arguments and replies use MessagePack serialization (`structs.MsgpackHandle`).
- **Server Selection**: `findRegionServer` (`rpc.go:750`) picks a random server from `s.peers[region]`; it does not check health. If it is not the leader, that remote server forwards internally to its local leader. With no known server the call fails with `ErrNoRegionPath`.

---

## 6. Multi-Region Deployments & Coordination

Jobs are single-region: the `multiregion` block, the peer registration and the multi-region deployment
watcher were removed on 2026-12-05 ([single-region-jobs-approval-gate.md](single-region-jobs-approval-gate.md)).
An application in several regions is one job per region, submitted by its owner.

Several regions share their platform configuration (ACL, namespaces, node pools, quotas, tenants) through
the configuration packages of [final-regional-deployment.md](final-regional-deployment.md), mirrored over a
leaf node tree of the bus account `FEDERATION`; every region is its own authority, and the replication from
an authoritative region is removed in its phase F6.

---

## 7. Topology Comparison Matrix

| Property | Intra-Datacenter (Same DC) | Inter-Datacenter (Same Region) | Inter-Region (Cross-Region) |
| :--- | :--- | :--- | :--- |
| **Consensus Protocol** | Raft Protocol v3 | Raft Protocol v3 | **None** (Serf + RPC Forwarding) |
| **State Consistency** | Strong (Linearizable Raft) | Strong (Linearizable Raft) | Autonomous per region |
| **Data Replication** | Synchronous Raft log commit | Synchronous Raft log commit | None; configuration packages mirrored over the bus |
| **Network Latency** | $< 1\text{ ms}$ | Typically $< 10\text{ ms}$ | $50\text{ ms} - 250\text{ ms}+$ |
| **Transport Port** | Port 4647 (`RpcRaft` `0x02`) | Port 4647 (`RpcRaft` `0x02`) | Port 4647 (`RpcNomad` `0x01`) |
| **mTLS Requirement** | `server.<region>.norca` | `server.<region>.norca` | `server.<remote-region>.norca` |
| **Failure Domain** | Single Host / Rack | Single Availability Zone | Entire Cloud Provider / Geographic Region |
| **Failure Tolerance** | $N/2$ node loss | Minority AZ loss ($< N/2$ nodes) | Complete regional isolation; surviving regions continue unaffected |

---

## 8. Failure Scenarios and Edge Cases

### 8.1 Complete WAN Partition Between Regions
- **Behavior**: Region A and Region B cannot communicate over Serf or RPC.
- **Raft Impact**: **Zero impact on Raft.** Both regions retain their local Raft leaders and continue serving scheduling requests, evaluations, and allocations for their local nodes.
- **RPC Impact**: Requests sent to Region A with target `-region=RegionB` fail with `structs.ErrNoRegionPath` ("No path to region").
- **Recovery**: When the WAN reconnects, Serf re-gossips server health, and cross-region RPC resumes automatically.

### 8.2 Inter-Datacenter Partition within a Single Region
- **Behavior**: Datacenter 1 is cut off from Datacenters 2 and 3 in the same region.
- **Raft Impact**:
  - Datacenters 2 and 3 maintain a majority quorum (e.g., 2 out of 3 servers or 3 out of 5 servers). They elect/maintain a leader and continue operating normally.
  - Datacenter 1 holds only a minority of servers. It cannot form a quorum, and write RPCs will block until `RPCHoldTimeout` and fail with `ErrNoLeader`. Read RPCs with `AllowStale=true` continue to succeed against local memory.

### 8.3 Autopilot Dead Server Cleanup
If a server in a datacenter is terminated or permanently partitioned:
- Serf marks the node failed, then reaped (after `ReconnectTimeout`, 3 days).
- `norca/norca/autopilot.go` monitors health metrics (`LastContactThreshold` 200 ms, `ServerStabilizationTime` 10 s, `MaxTrailingLogs` 250 by default, `norca/norca/config.go:729-736`).
- `CleanupDeadServers` is on by default. Autopilot then calls `RemoveFailedServer` (`autopilot.go:90`), which makes Serf remove the failed node (`RemoveFailedNode`, `server.go:2134`). The leader's `reconcileMember` sees the member as left and calls `raft.RemoveServer` through `removeRaftPeer` (`leader.go:1764`, `:1779`), which shrinks the voter set so dead nodes do not hold back the quorum.

---

## 9. Summary for Operators and Architects

1. **Never attempt to stretch a single Norca Raft cluster across wide-area geographic regions.** Raft is designed for low-latency, high-reliability boundaries.
2. **Distribute Raft servers across 3 Datacenters (AZs) within the same Region.** This provides automatic high availability against datacenter outages without sacrificing Raft consensus speed.
3. **Use Serf and Cross-Region RPC for global operations.** Norca handles multi-cloud and multi-region routing natively via its unified Serf mesh and Yamux-multiplexed RPC forwarder.
4. **Run a workload in several regions as one job per region.** Each region schedules and maintains it in its own Raft store; the platform configuration reaches every region through the federation bundles.
