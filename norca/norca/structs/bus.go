// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"strings"
	"time"
)

// BusTelemetryMaxMsgSize is the largest message of the telemetry stream.
const BusTelemetryMaxMsgSize = 64 << 10

// BusTelemetrySubject is the subject a client node publishes its task group
// usage reports on, the only subject a node may publish on the system bus.
func BusTelemetrySubject(region, nodeID string) string {
	return "norca.telemetry." + BusSubjectToken(region) + "." + BusSubjectToken(nodeID)
}

// BusReportedSubject is the subject a server publishes the values an operator
// reported on (ReportedMetrics). It has one token more than the subject of a
// node, so that no node ID, "reported" included, reaches it; only the servers
// publish on it.
func BusReportedSubject(region, serverID string) string {
	return BusReportedSubjectPrefix(region) + BusSubjectToken(serverID)
}

// BusReportedSubjectPrefix starts the subjects of BusReportedSubject in a
// region: a subject of the telemetry stream that starts with it carries
// reported values, any other the usage report of a node.
func BusReportedSubjectPrefix(region string) string {
	return "norca.telemetry." + BusSubjectToken(region) + ".reported."
}

// BusSubjectToken replaces the characters a subject token can't contain.
func BusSubjectToken(s string) string {
	if s == "" {
		return "_"
	}
	return strings.Map(func(r rune) rune {
		switch r {
		case '.', '*', '>', ' ', '\t', '\r', '\n':
			return '_'
		}
		return r
	}, s)
}

// BusAssetToken maps a name to one that stream and bucket names accept:
// letters, digits, dashes and underscores are kept, every other character
// becomes an underscore.
func BusAssetToken(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
			return r
		default:
			return '_'
		}
	}, s)
}

// BusStatusRequest asks a server for the status of its system bus. The
// server that receives the request answers (AllowStale); ServerID asks
// another server of the region instead.
type BusStatusRequest struct {
	ServerID string
	QueryOptions
}

// BusStatusResponse is the status of the system bus seen by one server.
type BusStatusResponse struct {
	Status *BusStatus
	QueryMeta
}

// The states of the system bus of a server (BusStatus.State).
const (
	BusStateStarting = "starting"
	BusStateRunning  = "running"
	BusStateDegraded = "degraded"
	BusStateFailed   = "failed"
)

// BusStatus is the status of the embedded NATS server of one Norca server.
type BusStatus struct {
	// Enabled is false when the server runs without a bus; the other fields
	// are empty then.
	Enabled bool

	// State is what the bus does: BusStateStarting while it opens its store,
	// which may take minutes after a crash, BusStateRunning, BusStateDegraded
	// while a part of it is stopped because a write to the disk failed, or
	// BusStateFailed while its start fails and is tried again. Error says
	// what is wrong.
	State string
	Error string

	// Server is the name of the server in the bus, Cluster the name of the
	// NATS cluster (the region).
	Server  string
	Cluster string

	// ClientURL is where nodes and consumers connect, ClusterPort the port
	// of the routes, LeafNodePort the port of the leaf nodes (0: off).
	ClientURL    string
	ClusterPort  int
	LeafNodePort int
	TLS          bool

	// Clustered is false while the region has a single server and the bus
	// runs a standalone JetStream.
	Clustered bool

	Started time.Time

	Routes      []*BusRoute
	JetStream   *BusJetStream
	Connections *BusConnections
}

// BusRoute is a route to another server of the region.
type BusRoute struct {
	Server   string
	Address  string
	Outgoing bool
	RTT      string
}

// BusJetStream is the JetStream state of the server.
type BusJetStream struct {
	// MetaLeader is the server leading the JetStream meta group; empty
	// while there is none. ClusterSize is the size of the meta group.
	MetaLeader  string
	ClusterSize int

	// Memory and Storage are the bytes used, MaxMemory and MaxStorage the
	// limits of this server.
	Memory     uint64
	Storage    uint64
	MaxMemory  int64
	MaxStorage int64

	Streams   int
	Consumers int
	Messages  uint64
	Bytes     uint64

	// StreamDetails are the streams this server stores a replica of.
	StreamDetails []*BusStream
}

// BusStream is a JetStream stream as stored on one server.
type BusStream struct {
	Name     string
	Subjects []string

	// Leader is the server leading the stream's replicas; Replicas the
	// configured number of replicas.
	Leader   string
	Replicas int

	Storage     string
	Compression string
	MaxAge      time.Duration
	MaxBytes    int64

	Messages  uint64
	Bytes     uint64
	FirstSeq  uint64
	LastSeq   uint64
	Consumers int
}

// BusConnections counts the client connections of the server by kind.
type BusConnections struct {
	Total    int
	Internal int
	Nodes    int
	Tokens   int
	// Workloads are the connections of tasks with their workload identity.
	Workloads int
	// Leaves are the leaf nodes attached for change data capture.
	Leaves   int
	InMsgs   int64
	OutMsgs  int64
	InBytes  int64
	OutBytes int64
}

// ConsulKVRestoreRequest replaces the Consul KV bucket of the system bus with
// the keys of a backup: operator backup restore-bootstrap, which reads the
// backup on the machine of the administrator.
type ConsulKVRestoreRequest struct {
	Entries []*ConsulKVRestoreEntry
	WriteRequest
}

// ConsulKVRestoreEntry is a key of the Consul KV to restore.
type ConsulKVRestoreEntry struct {
	Namespace string
	Path      string
	Key       string
	Value     []byte

	// BusKey is the key as the bucket has it, for one that is not UTF-8 and
	// that JSON would change (consulkv.BusKey). The namespace, the path and
	// the key are read from it then.
	BusKey string
}

// ConsulKVRestoreResponse is the result of a restore of the Consul KV.
type ConsulKVRestoreResponse struct {
	Restored int
	WriteMeta
}

// ConsulKVMigrateRequest copies the keys of the Consul KV kept in Variables
// (the variables backend of consul_compat) into the bucket of the system
// bus. The keys are the Variables below Path in the namespace of the
// request; existing keys of the bucket are not overwritten and the
// Variables are left in place.
type ConsulKVMigrateRequest struct {
	// Path is the Variables path of the kv block, consul/kv by default.
	Path string

	// DryRun reports what would be copied without writing.
	DryRun bool

	WriteRequest
}

// ConsulKVMigrateResponse is the result of a migration of the Consul KV.
type ConsulKVMigrateResponse struct {
	Result *ConsulKVMigrateResult
	WriteMeta
}

// ConsulKVMigrateResult lists the keys of a migration by outcome.
type ConsulKVMigrateResult struct {
	// Copied keys were created in the bucket (with DryRun: would be).
	Copied []string

	// Unchanged keys were already in the bucket with the same value.
	Unchanged []string

	// Conflicts were already in the bucket with another value: left as is.
	Conflicts []string

	// Skipped keys could not be copied.
	Skipped []*ConsulKVMigrateSkip
}

// ConsulKVMigrateSkip is a key a migration did not copy, with the reason.
type ConsulKVMigrateSkip struct {
	Key    string
	Reason string
}

const (
	// ConsulKVGetRPCMethod reads a key, or the keys with a prefix, of the
	// Consul KV bucket of the system bus.
	//
	// Args: ConsulKVGetRequest
	// Reply: ConsulKVGetResponse
	ConsulKVGetRPCMethod = "ConsulKV.Get"

	// ConsulKVPutRPCMethod writes a key of the Consul KV bucket of the
	// system bus.
	//
	// Args: ConsulKVPutRequest
	// Reply: ConsulKVWriteResponse
	ConsulKVPutRPCMethod = "ConsulKV.Put"

	// ConsulKVDeleteRPCMethod deletes a key, or the keys with a prefix, of
	// the Consul KV bucket of the system bus.
	//
	// Args: ConsulKVDeleteRequest
	// Reply: ConsulKVWriteResponse
	ConsulKVDeleteRPCMethod = "ConsulKV.Delete"

	// ConsulKVListRPCMethod reads the keys with a prefix of the built-in
	// Consul KV from either backend, with their values, flags and modify
	// indexes (GET /v1/consul-kv).
	//
	// Args: ConsulKVListRequest
	// Reply: ConsulKVListResponse
	ConsulKVListRPCMethod = "ConsulKV.List"
)

// ConsulKVListRequest reads the keys starting with Prefix of the built-in
// Consul KV in the namespace of the request: the keys under the Variables
// path Path (consul/kv by default) in the backend Backend: "bus" (the bucket
// of the system bus), "variables" (Variables), or "auto" (or empty) resolved
// as the clients resolve it: bus when the servers run a system bus,
// variables otherwise. It needs the Variables list capability on the prefix;
// the keys the token may not read are left out.
type ConsulKVListRequest struct {
	Path    string
	Prefix  string
	Backend string
	QueryOptions
}

// ConsulKVListResponse holds the keys of a ConsulKVListRequest sorted by
// key, the backend they were read from and the Variables path of the keys.
type ConsulKVListResponse struct {
	Backend string
	Path    string
	Entries []*ConsulKVListEntry
	QueryMeta
}

// ConsulKVListEntry is a key of the built-in Consul KV: its value, its flags
// (always 0 on the bus backend) and its modify index, an opaque token per
// key: the revision of the key on the bus backend, the modify index of its
// Variable on the variables backend.
type ConsulKVListEntry struct {
	Key         string
	Value       []byte
	Flags       uint64
	ModifyIndex uint64
}

// ConsulKVEntry is a key of the Consul KV bucket of the system bus: the
// Consul key, its value and its revision (its ModifyIndex).
type ConsulKVEntry struct {
	Key      string
	Value    []byte
	Revision uint64
}

// ConsulKVGetRequest reads the key Key, or with Prefix the keys starting
// with Key. Path is the Variables path whose rules apply to the keys
// (consul/kv by default), in the namespace of the request. MinQueryIndex
// and MaxQueryTime make it a blocking query on the blocking index of the
// result.
type ConsulKVGetRequest struct {
	Key    string
	Prefix bool
	Path   string
	QueryOptions
}

// ConsulKVGetResponse holds the live keys the token may read; Index is the
// blocking index of the result.
type ConsulKVGetResponse struct {
	Entries []*ConsulKVEntry
	QueryMeta
}

// ConsulKVPutRequest writes Value to Key. With CAS set it only writes when
// the revision of the key is *CAS (0: the key must not exist).
type ConsulKVPutRequest struct {
	Key   string
	Value []byte
	CAS   *uint64
	Path  string
	WriteRequest
}

// ConsulKVDeleteRequest deletes Key, or with Recurse the keys starting with
// Key. With CAS set it only deletes when the revision of the key is *CAS.
type ConsulKVDeleteRequest struct {
	Key     string
	Recurse bool
	CAS     *uint64
	Path    string
	WriteRequest
}

// ConsulKVWriteResponse reports whether a write or a delete was applied:
// false on a failed check-and-set.
type ConsulKVWriteResponse struct {
	Ok bool
	WriteMeta
}
