// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

// The event stream topics of the scheduler and the autopilot configuration
// of the region and of the namespaces (Norca). The configurations have a
// topic each, like every other kind of object: a subscriber picks a kind by
// its topic and decodes one payload per topic.

const (
	// TopicSchedulerConfig is the event stream topic of the scheduler
	// configuration of the region.
	TopicSchedulerConfig Topic = "SchedulerConfig"

	// TopicAutopilotConfig is the event stream topic of the autopilot
	// configuration of the region.
	TopicAutopilotConfig Topic = "AutopilotConfig"

	// TopicNamespace is the event stream topic of the namespaces. The event
	// of a namespace is in that namespace.
	TopicNamespace Topic = "Namespace"

	// TopicFederation is the event stream topic of the federation of regions.
	// The event is not in a namespace; its payload is a FederationEvent.
	TopicFederation Topic = "Federation"

	// TypeFederationPointerChanged: the pointer of the federation is written
	// (a publish, or a promotion).
	TypeFederationPointerChanged = "FederationPointerChanged"

	// TypeFederationOriginPromoted: the origin of the federation moves to the
	// region of the event.
	TypeFederationOriginPromoted = "FederationOriginPromoted"

	// TypeSchedulerConfigUpdated: the scheduler configuration is written
	// (Operator.SchedulerSetConfiguration, also with a check-and-set that
	// passes, and the default configuration of a new cluster).
	TypeSchedulerConfigUpdated = "SchedulerConfigUpdated"

	// TypeAutopilotConfigUpdated: the autopilot configuration is written
	// (Operator.AutopilotSetConfiguration, as the scheduler configuration).
	TypeAutopilotConfigUpdated = "AutopilotConfigUpdated"

	// TypeNamespaceUpserted: a namespace is created or updated.
	TypeNamespaceUpserted = "NamespaceUpserted"

	// TypeNamespaceDeleted: a namespace is deleted.
	TypeNamespaceDeleted = "NamespaceDeleted"

	// TypeJobStabilityUpdated: Job.Stable marks the current version of a job
	// stable or unstable. The event is on the Job topic and its payload is
	// the job.
	TypeJobStabilityUpdated = "JobStabilityUpdated"

	// TypeJobVersionUpdated: an entry of the version history of a job that is
	// not the current version changes, while the job does not: Job.Stable of
	// an older version, or the success of a deployment of one. The event is
	// on the Job topic and its payload is that version, never the job; a
	// consumer that keeps the job from the Job events skips it, or reads the
	// version from Job.Version.
	TypeJobVersionUpdated = "JobVersionUpdated"

	// OperatorConfigEventKey is the key of the events of the scheduler and
	// of the autopilot configuration: each exists once in a region, and a
	// release names it so as well.
	OperatorConfigEventKey = ReleaseOperatorConfigName
)

// FederationEvent is the payload of the events of the Federation topic: the
// region that wrote, the epoch, and the pointer as it is written.
type FederationEvent struct {
	Region  string
	Epoch   uint64
	Pointer *FederationPointer
}

// SchedulerConfigEvent is the payload of a SchedulerConfigUpdated event: the
// configuration as it is written.
type SchedulerConfigEvent struct {
	SchedulerConfig *SchedulerConfiguration
}

// AutopilotConfigEvent is the payload of an AutopilotConfigUpdated event:
// the configuration as it is written.
type AutopilotConfigEvent struct {
	AutopilotConfig *AutopilotConfig
}

// NamespaceEvent is the payload of the NamespaceUpserted and
// NamespaceDeleted events: the namespace as it is stored (deleted: as it
// was).
type NamespaceEvent struct {
	Namespace *Namespace
}

// The event stream topic of the Consul KV kept in the bucket of the system
// bus (the KV backend "bus" of the Consul-compatible API). Its writes are no
// Raft writes: the server that writes the bucket, the leader, publishes the
// events in its event broker, and a subscription to the topic is served by
// the leader. The keys kept in Variables (the backend "variables") publish
// Variables events. The topic and the types are those of the notice that
// the system bus stores for every change (bus.ConsulKVNotice), so a reader
// of both sees the same names.
const (
	// TopicConsulKV is the event stream topic of the Consul KV of the bus.
	// The key of an event is the key of the KV, its namespace the namespace
	// of the key and its filter key the Variables path of the kv block
	// (consul/kv by default).
	TopicConsulKV Topic = "ConsulKV"

	// TypeConsulKVKeySet: a key is written (the Consul-compatible API of
	// the clients, a release, a restore or a migration).
	TypeConsulKVKeySet = "KeySet"

	// TypeConsulKVKeyDeleted: a key is deleted.
	TypeConsulKVKeyDeleted = "KeyDeleted"
)

// ConsulKVEvent is the payload of the events of the ConsulKV topic. It never
// carries the value of the key.
type ConsulKVEvent struct {
	ConsulKV *ConsulKVChange
}

// ConsulKVChange is a change of a key of the Consul KV of the bus: the
// namespace and the Variables path of the key space, the key, and the
// revision of the value written, or for a deletion the revision the key had
// when it was deleted.
type ConsulKVChange struct {
	Namespace string
	Path      string
	Key       string
	Revision  uint64
}
