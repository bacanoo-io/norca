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

	// OperatorConfigEventKey is the key of the events of the scheduler and
	// of the autopilot configuration: each exists once in a region, and a
	// release names it so as well.
	OperatorConfigEventKey = ReleaseOperatorConfigName
)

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
